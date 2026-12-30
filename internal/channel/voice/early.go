package voice

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/channel/phone"
	"github.com/cyqlelabs/factor/internal/speakers"
)

// Early transcription: the transcript is read during the pause that ends an
// utterance, not after it.
//
// An utterance closes on silence_ms of quiet — two seconds by default, so a
// thinking pause mid-sentence is not handed to the agent as half a thought —
// and only then was it sent to the transcriber. The whole of transcription
// sat behind that pause: a second or more on a CPU, every turn, on top of the
// two seconds already waited. But nothing new is said during the pause. Once
// earlyQuietMs of it has passed, what has been recorded is what the closed
// utterance will hold, give or take the quiet at its end, so it is read then,
// while the rest of the pause runs out. If the user speaks again the read is
// thrown away — what it heard is no longer the whole of it — and another
// starts at the next pause. When the utterance closes, its transcript is
// usually already in hand, and so is whose voices it holds, which is read next.
//
// It costs a transcription the user resumed speaking after. That is free on
// a speech server running on this machine and billed per request on a cloud
// one, so `early_transcription: auto` (the default) does it only on the
// first.
const earlyQuietMs = 300

// Early transcription modes.
const (
	earlyAuto = "auto"
	earlyOn   = "on"
	earlyOff  = "off"
)

// earlyRead is one transcription started before its utterance closed.
type earlyRead struct {
	cancel context.CancelFunc
	done   chan struct{}
	text   string
	err    error
	// heard closes once the voices have been read as well.
	heard     chan struct{}
	voices    []speakers.Reading
	model     string
	voicesErr error
	// bytes is how much of the segment it read, for the log.
	bytes int
}

var errEarlyNotStarted = errors.New("the early read could not start")

// earlyTranscription reports whether utterances are read during their
// closing pause.
func (v *Voice) earlyTranscription() bool {
	if v.cfg.SilenceMs < 2*earlyQuietMs {
		// The pause is too short to read anything in.
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v.cfg.EarlyTranscription)) {
	case earlyOn:
		return true
	case earlyOff:
		return false
	}
	client := v.speechClient()
	return client != nil && client.cfg.STT.Provider == providerLocalOpenAI
}

// readEarly starts transcribing pcm, a copy of the segment so far, and then
// reads whose voices are in it.
func (v *Voice) readEarly(ctx context.Context, pcm []byte, voices bool) *earlyRead {
	ctx, cancel := context.WithCancel(ctx)
	e := &earlyRead{cancel: cancel, done: make(chan struct{}), heard: make(chan struct{}),
		voicesErr: errEarlyNotStarted, bytes: len(pcm)}
	client := v.speechClient()
	if client == nil || !v.spawn(func() {
		defer close(e.heard)
		e.text, e.err = client.transcribe(ctx, pcm)
		close(e.done)
		if voices && v.speakers != nil && e.err == nil && strings.TrimSpace(e.text) != "" && !phone.NoiseOnly(e.text) {
			e.voices, e.model, e.voicesErr = client.voices(ctx, pcm)
		}
	}) {
		cancel()
		e.err = errEarlyNotStarted
		close(e.done)
		close(e.heard)
	}
	return e
}

// drop abandons a read whose utterance went on, or never became one.
func (e *earlyRead) drop() {
	if e != nil {
		e.cancel()
	}
}

// transcribeUtterance is the utterance's transcript: the early read's, where
// one was made and held, and a read of the whole recording otherwise. It
// reports which, and how long the transcript kept the utterance waiting
// after it closed.
func (v *Voice) transcribeUtterance(ctx context.Context, u capturedUtterance) (text string, early bool, waited time.Duration, err error) {
	defer func() {
		if !u.closed.IsZero() {
			waited = time.Since(u.closed)
		}
	}()
	if e := u.early; e != nil {
		select {
		case <-e.done:
		case <-ctx.Done():
			e.drop()
			return "", false, 0, ctx.Err()
		}
		if e.err == nil {
			return e.text, true, 0, nil
		}
		// A read that failed is not a verdict on the utterance: the whole of
		// it is read the ordinary way.
	}
	text, err = v.speechClient().transcribe(ctx, u.pcm)
	return text, false, 0, err
}

// voicesOf is whose voices an utterance holds: the early read's, where it got
// that far, and a read of the whole recording otherwise.
func (v *Voice) voicesOf(ctx context.Context, u capturedUtterance) ([]speakers.Reading, string, error) {
	if e := u.early; e != nil {
		select {
		case <-e.heard:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
		if e.voicesErr == nil {
			return e.voices, e.model, nil
		}
	}
	return v.speechClient().voices(ctx, u.pcm)
}

// earlyTracker follows one open segment's early read. It belongs to the
// capture goroutine and nothing else touches it.
type earlyTracker struct {
	read *earlyRead
	// last is the segment's quiet as of the previous frame. A quiet that
	// shrinks is a run of it broken by something the segmenter did not count
	// as quiet, which is new sound in the recording the read did not hear.
	last int
}

// step is called after every frame of an open segment, and reads it once the
// segment has ended on earlyQuietMs of quiet: silence, or the steady noise
// the segmenter counts as silence.
func (t *earlyTracker) step(ctx context.Context, v *Voice, seg *segmenter, enabled, voices bool) {
	quiet := seg.quiet
	broken := quiet == 0 || quiet < t.last
	t.last = quiet
	switch {
	case broken:
		// Speech again: what was read is no longer the whole of it.
		t.read.drop()
		t.read = nil
	case enabled && t.read == nil && quiet*frameMs >= earlyQuietMs && seg.speechFrames*frameMs >= minUtteranceMs:
		t.read = v.readEarly(ctx, append([]byte(nil), seg.buf...), voices)
	}
}

// take hands the read over with the utterance it belongs to.
func (t *earlyTracker) take() *earlyRead {
	read := t.read
	t.read, t.last = nil, 0
	return read
}

// drop abandons the read of a segment that did not become an utterance.
func (t *earlyTracker) drop() { t.take().drop() }
