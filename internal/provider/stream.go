package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Replies are streamed. The adapters ask for server-sent events and read the
// reply as the model writes it, for two reasons that have little to do with
// each other.
//
// The first is speed where a person is listening: a voice channel can start
// speaking the first sentence while the rest is still being written, instead
// of holding the whole answer until the last token. Request.Stream is how a
// caller asks for the text as it comes.
//
// The second is knowing when a call has died. A response read whole is one
// long wait with nothing to measure it by — still generating and silently
// gone look the same until the ceiling ends it. A stream that was producing
// tokens and then stops is a fact the adapter can see, so a reply that
// stalls mid-sentence is abandoned after stallAfter and failed over like any
// other network error, and a stream that ends before the reply says it is
// finished is a truncation rather than a short answer.

// TextDelta is a piece of a reply's text as the model wrote it.
type TextDelta struct {
	Text string
	// Attempt numbers the provider calls of one Chat: the chain stamps it,
	// starting at 0, so a reader can tell the reply it was following from a
	// fresh one written by the next candidate after a failure. A reader that
	// has already passed text on cannot take it back, and has to know when
	// the words stop belonging to the same reply.
	Attempt int
}

// attempt returns the request for one provider call of a Chat, with its
// stream stamped with the call's number. A request nobody streams is returned
// as is.
func (r *Request) attempt(n int) *Request {
	if r == nil || r.Stream == nil {
		return r
	}
	inner := r.Stream
	cp := *r
	cp.Stream = func(d TextDelta) {
		d.Attempt = n
		inner(d)
	}
	return &cp
}

// emit hands text to the caller's stream, if it asked for one.
func (r *Request) emit(text string) {
	if r != nil && r.Stream != nil && text != "" {
		r.Stream(TextDelta{Text: text})
	}
}

// Stall bounds. A stream that has started producing and then goes quiet for
// this long is taken as dead. They are measured from the last token, never
// from the request: a reasoning model may think in silence for minutes before
// its first word, and that silence is the model working. Once words are
// flowing a minute and a half with none is not a pause, it is a server that
// stopped. Local servers get longer, because a CPU-bound one can starve
// itself — and there is no network between here and there to have dropped.
var (
	stallAfter      = 90 * time.Second
	stallAfterLocal = 5 * time.Minute
)

// errStalled is the cause a stalled stream's request is cancelled with.
var errStalled = errors.New("the reply stopped arriving mid-stream")

// errTruncated is a stream that ended before the reply said it was done.
var errTruncated = errors.New("the stream ended before the reply was complete")

// stallWatch cancels a request whose stream has gone quiet. It is armed by
// the first token, not by the request, and every later token pushes the
// deadline back.
type stallWatch struct {
	after  time.Duration
	cancel context.CancelCauseFunc

	mu    sync.Mutex
	timer *time.Timer
	done  bool
}

// watchStall derives the context a streamed request runs under.
func watchStall(ctx context.Context, after time.Duration) (context.Context, *stallWatch) {
	ctx, cancel := context.WithCancelCause(ctx)
	return ctx, &stallWatch{after: after, cancel: cancel}
}

// touch records a token.
func (w *stallWatch) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(w.after, func() { w.cancel(errStalled) })
		return
	}
	w.timer.Reset(w.after)
}

// stop ends the watch and releases the request's context.
func (w *stallWatch) stop() {
	w.mu.Lock()
	w.done = true
	if w.timer != nil {
		w.timer.Stop()
	}
	w.mu.Unlock()
	w.cancel(nil)
}

// streamError turns a failed read into the classified error the chain acts
// on. A stall is a timeout, so the next candidate gets the request; anything
// else is the transport's own failure.
func streamError(name string, ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errStalled) {
		return &APIError{Provider: name, Reason: ReasonTimeout, Err: errStalled}
	}
	return ClassifyTransport(name, err)
}

// isEventStream reports whether a response is server-sent events. A server
// that ignores the stream flag answers with the whole reply as JSON, and the
// adapters read that the old way rather than failing a turn over it.
func isEventStream(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

// maxEventBytes bounds one event. A tool call that writes a file can carry a
// long argument, but it arrives in small deltas; a single event this large is
// a broken stream, and reading it whole is how a broken stream becomes an
// out-of-memory on a small machine.
const maxEventBytes = 8 << 20

// readSSE reads a server-sent event stream and hands each event's name and
// data to fn, which may stop the read by returning errStopStream (a clean
// end) or any other error (a failure).
func readSSE(body io.Reader, fn func(event, data string) error) error {
	r := bufio.NewReaderSize(body, 64<<10)
	var event string
	var data bytes.Buffer
	dispatch := func() error {
		if data.Len() == 0 {
			event = ""
			return nil
		}
		d := strings.TrimSuffix(data.String(), "\n")
		e := event
		event = ""
		data.Reset()
		return fn(e, d)
	}
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if derr := dispatch(); derr != nil {
					return derr
				}
			case strings.HasPrefix(line, ":"):
				// A comment: OpenRouter's keep-alive, among others.
			case strings.HasPrefix(line, "data:"):
				if data.Len()+len(line) > maxEventBytes {
					return fmt.Errorf("an event in the stream passed %d bytes", maxEventBytes)
				}
				data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
				data.WriteByte('\n')
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// A last event the server did not close with a blank line
				// is still an event.
				return dispatch()
			}
			return err
		}
	}
}

// errStopStream is how an event handler says the reply is complete.
var errStopStream = errors.New("end of stream")

// thinkFilter holds back the head of a streamed reply that reasons inside
// <think> tags, the same span stripReasoning removes from a reply read whole.
// Only the head is examined, for the reason given there: a tag further in is
// the model writing about tags. Until the head is decided nothing passes, so a
// listener never hears "<thi" before the filter knows what it is.
type thinkFilter struct {
	state   int // thinkUndecided, thinkInside, thinkAfter or thinkThrough
	pending strings.Builder
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

const (
	thinkUndecided = iota
	thinkInside
	// thinkAfter drops the whitespace between a closed block and the answer,
	// which can arrive in a chunk of its own after the closing tag.
	thinkAfter
	thinkThrough
)

const blank = " \t\r\n"

// feed takes the next piece of content and returns what may be passed on.
func (f *thinkFilter) feed(s string) string {
	switch f.state {
	case thinkThrough:
		return s
	case thinkAfter:
		s = strings.TrimLeft(s, blank)
		if s != "" {
			f.state = thinkThrough
		}
		return s
	case thinkInside:
		f.pending.WriteString(s)
		_, after, closed := strings.Cut(f.pending.String(), thinkClose)
		if !closed {
			return ""
		}
		f.pending.Reset()
		f.state = thinkAfter
		return f.feed(after)
	}
	f.pending.WriteString(s)
	head := strings.TrimLeft(f.pending.String(), blank)
	switch {
	case head == "":
		return ""
	case strings.HasPrefix(head, thinkOpen):
		f.state = thinkInside
		f.pending.Reset()
		return f.feed(strings.TrimPrefix(head, thinkOpen))
	case strings.HasPrefix(head, thinkClose):
		f.state = thinkAfter
		f.pending.Reset()
		return f.feed(strings.TrimPrefix(head, thinkClose))
	case strings.HasPrefix(thinkOpen, head) || strings.HasPrefix(thinkClose, head):
		// Could still become either tag.
		return ""
	}
	f.state = thinkThrough
	out := f.pending.String()
	f.pending.Reset()
	return out
}
