package voice

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel/phone"
)

// earlyQuietFrames is the closing pause, in frames, after which a segment is
// read early, with one more for the frame the read starts on.
const earlyQuietFrames = earlyQuietMs/frameMs + 1

func (h *voiceHarness) transcriptions() []int {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return append([]int(nil), h.api.transcribed...)
}

// The transcript is in hand before the pause that closes the utterance has
// run out, and the utterance is not read a second time once it closes.
func TestVoiceReadsTheUtteranceDuringItsClosingPause(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	h.setTranscript("what's the weather")

	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 60)...)
	h.mic.feed(repeat(silenceFrame(), earlyQuietFrames)...)
	waitUntil(t, func() bool { return len(h.transcriptions()) == 1 })
	// The segment is still open: the user has paused, not finished.
	h.noTurn(200 * time.Millisecond)

	h.mic.feed(repeat(silenceFrame(), silenceEndFrames-earlyQuietFrames)...)
	if call := h.turn(10 * time.Second); call.content != "what's the weather" {
		t.Fatalf("turn = %q", call.content)
	}
	if got := h.transcriptions(); len(got) != 1 {
		t.Errorf("the utterance was transcribed %d times, want once", len(got))
	}
}

// A pause the user talks on through is not the end of what they said: the
// read made during it is thrown away, and the utterance that finally closes
// is read whole.
func TestVoiceDiscardsAnEarlyReadTheUserTalksOver(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	h.setTranscript("what's the")

	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 30)...)
	h.mic.feed(repeat(silenceFrame(), earlyQuietFrames)...)
	waitUntil(t, func() bool { return len(h.transcriptions()) == 1 })

	h.setTranscript("what's the weather tomorrow")
	h.mic.feed(repeat(toneFrame(8000), 30)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	if call := h.turn(10 * time.Second); call.content != "what's the weather tomorrow" {
		t.Fatalf("turn = %q, want the whole sentence", call.content)
	}
	got := h.transcriptions()
	if len(got) != 2 {
		t.Fatalf("transcriptions = %v, want the early read and the whole one", got)
	}
	if got[1] <= got[0] {
		t.Errorf("the second read (%d bytes) did not hold more than the first (%d)", got[1], got[0])
	}
}

// With early transcription off, the utterance is read once, after it closes.
func TestVoiceEarlyTranscriptionOff(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.EarlyTranscription = "off" })
	h.start()
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 60)...)
	h.mic.feed(repeat(silenceFrame(), earlyQuietFrames+5)...)
	time.Sleep(200 * time.Millisecond)
	if got := h.transcriptions(); len(got) != 0 {
		t.Fatalf("read %d times before the utterance closed", len(got))
	}
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	h.turn(10 * time.Second)
	if got := h.transcriptions(); len(got) != 1 {
		t.Errorf("transcriptions = %v, want one", got)
	}
}

// An early read that failed is no verdict on the utterance: it is read again
// the ordinary way.
func TestVoiceReadsAgainWhenTheEarlyReadFailed(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	ctx := context.Background()
	failed := &earlyRead{done: make(chan struct{}), err: errors.New("boom"), cancel: func() {}}
	close(failed.done)
	text, early, _, err := h.v.transcribeUtterance(ctx, capturedUtterance{pcm: make([]byte, 3200), early: failed})
	if err != nil || early || text != "hello there" {
		t.Fatalf("got %q early=%v err=%v", text, early, err)
	}

	// An early read still running when the turn is abandoned does not hold
	// the worker.
	stuck := &earlyRead{done: make(chan struct{})}
	cancelled := false
	stuck.cancel = func() { cancelled = true }
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := h.v.transcribeUtterance(gone, capturedUtterance{early: stuck}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	if !cancelled {
		t.Error("the abandoned early read was not cancelled")
	}

	// A held read is used as it is, and the wait is measured from the close.
	held := &earlyRead{done: make(chan struct{}), text: "from the pause", cancel: func() {}}
	close(held.done)
	text, early, waited, err := h.v.transcribeUtterance(ctx, capturedUtterance{early: held,
		closed: time.Now().Add(-50 * time.Millisecond)})
	if err != nil || !early || text != "from the pause" || waited < 50*time.Millisecond {
		t.Errorf("got %q early=%v waited=%v err=%v", text, early, waited, err)
	}
}

// Whose voices it was is read in the same pause, behind the transcript, so the
// answer does not wait for that either.
func TestVoiceReadsWhoIsTalkingDuringTheClosingPause(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()
	h.setEmbedding([]float64{1, 0, 0})

	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 180)...)
	h.mic.feed(repeat(silenceFrame(), earlyQuietFrames)...)
	waitUntil(t, func() bool { return len(h.embedded()) == 1 })
	h.noTurn(200 * time.Millisecond)
	if h.v.speakers.HasProfiles() {
		t.Error("a sentence that was not over yet was already learned from")
	}

	h.mic.feed(repeat(silenceFrame(), silenceEndFrames-earlyQuietFrames)...)
	h.turn(10 * time.Second)
	if got := h.embedded(); len(got) != 1 {
		t.Errorf("the voices were read %d times, want once", len(got))
	}
	if !h.v.speakers.IsPrimary("speaker-1") {
		t.Errorf("what was read was not used: %+v", h.v.speakers.List())
	}

	// A read that did not get that far leaves the voices to be read whole, and
	// an abandoned turn does not wait for one.
	ctx, cancel := context.WithCancel(context.Background())
	early := &earlyRead{heard: make(chan struct{}), voicesErr: errEarlyNotStarted}
	close(early.heard)
	if voices, _, err := h.v.voicesOf(ctx, capturedUtterance{pcm: make([]byte, 3200), early: early}); err != nil || len(voices) != 1 {
		t.Errorf("voices = %v, %v", voices, err)
	}
	cancel()
	if _, _, err := h.v.voicesOf(ctx, capturedUtterance{early: &earlyRead{heard: make(chan struct{})}}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
}

func TestEarlyTranscriptionModes(t *testing.T) {
	local := phone.AudioEndpoint{Provider: providerLocalOpenAI, BaseURL: "http://127.0.0.1:1"}
	cloud := phone.AudioEndpoint{Provider: providerDeepgram}
	for _, tc := range []struct {
		name    string
		mode    string
		stt     phone.AudioEndpoint
		silence int
		want    bool
	}{
		{"auto on a local server", "", local, defaultSilenceMs, true},
		{"auto on a cloud one", "auto", cloud, defaultSilenceMs, false},
		{"on asks for it anywhere", "on", cloud, defaultSilenceMs, true},
		{"off", "Off", local, defaultSilenceMs, false},
		{"a pause too short to read in", "on", local, earlyQuietMs, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{STT: tc.stt, EarlyTranscription: tc.mode, SilenceMs: tc.silence}
			v := &Voice{cfg: cfg, client: newSpeechClient(cfg, "")}
			if got := v.earlyTranscription(); got != tc.want {
				t.Errorf("earlyTranscription() = %v, want %v", got, tc.want)
			}
		})
	}
	// No client yet: nothing to read with.
	if (&Voice{cfg: Config{SilenceMs: defaultSilenceMs}}).earlyTranscription() {
		t.Error("read early with no speech client")
	}
}

func TestEarlyTranscriptionIsValidated(t *testing.T) {
	cfg := validConfig()
	cfg.applyDefaults()
	cfg.EarlyTranscription = "sometimes"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "early_transcription") {
		t.Errorf("validate() = %v, want early_transcription refused", err)
	}
	cfg.EarlyTranscription = "ON"
	if err := cfg.validate(); err != nil {
		t.Errorf("validate() = %v, want ON accepted", err)
	}
}

// The tracker reads once the segment has paused long enough, throws the read
// away when the pause is broken, and starts nothing when it is off or when
// the segment holds too little speech to keep.
func TestEarlyTrackerFollowsThePause(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	ctx := context.Background()
	seg := &segmenter{inSpeech: true, buf: make([]byte, 3200)}
	var tr earlyTracker

	seg.speechFrames, seg.quiet = 20, earlyQuietMs/frameMs-1
	tr.step(ctx, h.v, seg, true, true)
	if tr.read != nil {
		t.Fatal("read before the pause was long enough")
	}
	seg.quiet++
	tr.step(ctx, h.v, seg, false, true)
	if tr.read != nil {
		t.Fatal("read with early transcription off")
	}
	seg.speechFrames = minUtteranceMs/frameMs - 1
	tr.step(ctx, h.v, seg, true, true)
	if tr.read != nil {
		t.Fatal("read a segment too short to keep")
	}
	seg.speechFrames = 20
	tr.step(ctx, h.v, seg, true, true)
	first := tr.read
	if first == nil {
		t.Fatal("no read once the pause was long enough")
	}
	seg.quiet++
	tr.step(ctx, h.v, seg, true, true)
	if tr.read != first {
		t.Fatal("a pause that went on started a second read")
	}
	// Steady noise that stops counting as quiet breaks the pause as surely as
	// speech does.
	seg.quiet -= 3
	tr.step(ctx, h.v, seg, true, true)
	if tr.read != nil {
		t.Fatal("a broken pause kept its read")
	}
	<-first.done
	seg.quiet = 0
	tr.step(ctx, h.v, seg, true, true)
	if tr.take() != nil || tr.last != 0 {
		t.Error("take after speech handed over a read")
	}
	tr.drop() // nothing held: a no-op
}

// A read the channel can no longer start (it is stopping) is a failed read,
// not a hang.
func TestEarlyReadOnAStoppedChannel(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	_ = h.v.Stop()
	e := h.v.readEarly(context.Background(), []byte{0, 0}, true)
	select {
	case <-e.done:
	case <-time.After(time.Second):
		t.Fatal("the read never finished")
	}
	if !errors.Is(e.err, errEarlyNotStarted) {
		t.Errorf("err = %v", e.err)
	}
}
