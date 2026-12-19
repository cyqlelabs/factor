package voice

import (
	"context"
	"strings"
	"sync"

	"github.com/cyqlelabs/factor/internal/channel"
)

// liveSpeech is the channel.Speech a spoken turn streams into: the model's
// words are gathered into sentences as they arrive and spoken while the rest
// is still being written. Before it, nothing was synthesised until the whole
// reply was in, so a reply that took six seconds to write was six seconds of
// silence in front of a first sentence that had been ready after one.
//
// What it hands the speakers is the same as a whole reply would be — the
// same markdown seatbelt, the same short first piece and growing pieces after
// it, one render ahead — only started sooner. It holds the speakers for one
// stretch at a time (one model call), so the turn's tools run with the floor
// free, the way a note before a tool call always left it.
type liveSpeech struct {
	v    *Voice
	ctx  context.Context
	held *holder

	mu        sync.Mutex
	buf       string // the stretch's text not yet cut into a piece
	queue     []livePiece
	wake      chan struct{}
	started   bool
	closed    bool
	delivered bool
	done      chan struct{}
	// prev is the length of the last piece the stretch took, which the next
	// is allowed to outgrow by chunkGrowth. See speechChunks.
	prev int
	// ended says the stretch being played has had its end taken off the
	// queue, so a stretch cut short has nothing left of it to skip.
	ended bool
}

// livePiece is a sentence or more ready to be spoken, or the end of a
// stretch.
type livePiece struct {
	text  string
	pause bool
}

// Below clauseChars of text with no sentence end yet, a stream waits for one;
// past it, a clause boundary is good enough, so a long sentence of commas is
// not held whole while the speakers sit idle.
const clauseChars = 160

func (v *Voice) newLiveSpeech(ctx context.Context, held *holder) *liveSpeech {
	return &liveSpeech{v: v, ctx: ctx, held: held, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

var _ channel.Speech = (*liveSpeech)(nil)

// Say implements channel.Speech.
func (s *liveSpeech) Say(text string) {
	if s.held != nil {
		s.held.mark()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.buf += text
	cut := readyCut(s.buf)
	if cut == 0 || len(strings.TrimSpace(s.buf[:cut])) < firstChunkChars {
		return
	}
	s.pushLocked(s.buf[:cut])
	s.buf = s.buf[cut:]
	s.signalLocked()
}

// Pause implements channel.Speech: the stretch's unfinished sentence is
// finished, and the stretch ends.
func (s *liveSpeech) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.pushLocked(s.buf)
	s.buf = ""
	if n := len(s.queue); n > 0 && !s.queue[n-1].pause {
		s.queue = append(s.queue, livePiece{pause: true})
	}
	s.signalLocked()
}

// Delivered implements channel.Speech.
func (s *liveSpeech) Delivered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = true
}

// finish ends the turn's stream and waits until what it holds has been
// heard out, or cut off. A turn that failed or was cancelled drops the
// sentence it was halfway through rather than saying half of it. It reports
// whether the turn's reply was among what was said, so the caller does not
// say it twice. A turn that ended well has the end of what it wrote said even
// if nothing closed the stretch: the stream is the answer, and an answer whose
// last sentence went unsaid because nobody paused after it is half of one.
func (s *liveSpeech) finish(ok bool) bool {
	s.mu.Lock()
	if ok && !s.closed {
		s.pushLocked(s.buf)
	}
	s.closed = true
	s.buf = ""
	started := s.started
	delivered := s.delivered && ok
	s.signalLocked()
	s.mu.Unlock()
	if started {
		<-s.done
	}
	return delivered
}

func (s *liveSpeech) pushLocked(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	for _, piece := range channel.SplitMessage(text, ttsChunkChars) {
		s.queue = append(s.queue, livePiece{text: piece})
	}
	if !s.started && s.v.spawn(s.run) {
		s.started = true
	}
}

func (s *liveSpeech) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// run speaks the stream a stretch at a time until the turn ends.
func (s *liveSpeech) run() {
	defer close(s.done)
	for {
		if !s.awaitStretch() {
			return
		}
		err := s.v.onFloor(s.ctx, func(client *speechClient) error {
			s.mu.Lock()
			s.prev, s.ended = 0, false
			s.mu.Unlock()
			return s.v.playStream(s.ctx, client, s.next)
		})
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			// Nothing more of a stretch the voice could not say: what follows
			// a missing sentence is not worth more than the silence.
			s.skipStretch()
		}
	}
}

// awaitStretch waits for a stretch to have something to say, dropping the
// ends of stretches that had nothing, and reports false once the turn is
// over with nothing left.
func (s *liveSpeech) awaitStretch() bool {
	for {
		s.mu.Lock()
		for len(s.queue) > 0 && s.queue[0].pause {
			s.queue = s.queue[1:]
		}
		ready, over := len(s.queue) > 0, s.closed
		s.mu.Unlock()
		if ready {
			return true
		}
		if over {
			return false
		}
		select {
		case <-s.wake:
		case <-s.ctx.Done():
			return false
		}
	}
}

// next is playStream's source: the queued pieces, joined up to what the
// piece before allows, until the stretch's end.
func (s *liveSpeech) next(ctx context.Context) (string, bool) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			if s.queue[0].pause {
				s.queue = s.queue[1:]
				s.ended = true
				s.mu.Unlock()
				return "", false
			}
			text := s.takeLocked()
			s.mu.Unlock()
			if spoken := spokenText(text, s.v.cfg.Language); spoken != "" {
				return spoken, true
			}
			continue
		}
		over := s.closed
		s.mu.Unlock()
		if over {
			return "", false
		}
		select {
		case <-s.wake:
		case <-ctx.Done():
			return "", false
		}
	}
}

// takeLocked takes the head piece and as many after it as fit: the first
// piece of a stretch alone, so the speakers start on it, and each later one
// up to chunkGrowth times the one before.
func (s *liveSpeech) takeLocked() string {
	text := s.queue[0].text
	s.queue = s.queue[1:]
	if s.prev > 0 {
		limit := min(ttsChunkChars, chunkGrowth*s.prev)
		for len(s.queue) > 0 && !s.queue[0].pause && len(text)+1+len(s.queue[0].text) <= limit {
			text += " " + s.queue[0].text
			s.queue = s.queue[1:]
		}
	}
	s.prev = len(text)
	return text
}

func (s *liveSpeech) skipStretch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.ended && len(s.queue) > 0 {
		s.ended = s.queue[0].pause
		s.queue = s.queue[1:]
	}
}

// readyCut is how much of a stream's text can be spoken now: up to the last
// sentence end or line break, or, for a long run with neither, the last
// clause boundary — and never into a code block that has not closed, since a
// fence cut in half is read out as code.
func readyCut(text string) int {
	cut := 0
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		cut = i + 1
	}
	if ms := sentenceEnd.FindAllStringIndex(text, -1); len(ms) > 0 && ms[len(ms)-1][1] > cut {
		cut = ms[len(ms)-1][1]
	}
	if cut == 0 && len(text) > clauseChars {
		for _, sep := range []string{", ", "; ", ": ", " — ", " – "} {
			if i := strings.LastIndex(text, sep); i >= 0 && i+len(sep) > cut {
				cut = i + len(sep)
			}
		}
		if cut == 0 && len(text) > ttsChunkChars {
			cut = strings.LastIndexByte(text, ' ') + 1
		}
	}
	if strings.Count(text[:cut], "```")%2 == 1 {
		return readyCut(text[:strings.LastIndex(text[:cut], "```")])
	}
	return cut
}
