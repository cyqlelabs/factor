package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/channel/phone"
	"github.com/cyqlelabs/factor/internal/speakers"
	"github.com/cyqlelabs/factor/internal/tools"
)

func freePort(t testing.TB) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// fakeMic scripts the microphone: frames the test feeds cross a channel into
// whatever capture stream is currently open. A nil frame kills the "helper",
// exercising the reopen path; the next Capture call reads on.
type fakeMic struct {
	frames chan []byte
	opens  atomic.Int32
}

func newFakeMic() *fakeMic { return &fakeMic{frames: make(chan []byte, 4096)} }

func (m *fakeMic) capture(ctx context.Context, _ []string) (io.ReadCloser, error) {
	m.opens.Add(1)
	return &micReader{mic: m, ctx: ctx, closed: make(chan struct{})}, nil
}

func (m *fakeMic) feed(frames ...[]byte) {
	for _, frame := range frames {
		m.frames <- frame
	}
}

// die makes the current capture stream fail, like a helper crashing.
func (m *fakeMic) die() { m.frames <- nil }

type micReader struct {
	mic    *fakeMic
	ctx    context.Context
	closed chan struct{}
	once   sync.Once
	buf    []byte
}

func (r *micReader) Read(b []byte) (int, error) {
	if len(r.buf) == 0 {
		select {
		case frame := <-r.mic.frames:
			if frame == nil {
				return 0, errors.New("the capture helper died")
			}
			r.buf = frame
		case <-r.ctx.Done():
			return 0, io.EOF
		case <-r.closed:
			return 0, io.EOF
		}
	}
	n := copy(b, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *micReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

type turnCall struct {
	ctx      context.Context
	content  string
	session  string
	speaker  string
	audience string
}

// voiceHarness wires a Voice to a scripted machine: a fake microphone, a
// recording speaker, a fake speech API, and a scripted agent loop.
type voiceHarness struct {
	t       testing.TB
	v       *Voice
	bus     *bus.MessageBus
	api     *fakeSpeechAPI
	mic     *fakeMic
	speaker *fakeSpeaker
	turns   chan turnCall

	mu     sync.Mutex
	reply  string
	err    error
	block  bool   // the runner waits for cancellation instead of answering
	notice string // said on the way to the answer, as before a tool call
}

func newVoiceHarness(t testing.TB, mutate func(*Config)) *voiceHarness {
	t.Helper()
	t.Setenv("FACTOR_HOME", t.TempDir())
	h := &voiceHarness{
		t:       t,
		bus:     bus.New(),
		api:     newFakeSpeechAPI(t),
		mic:     newFakeMic(),
		speaker: &fakeSpeaker{},
		turns:   make(chan turnCall, 8),
		reply:   "as you wish",
	}

	cfg := Config{
		STT:         phone.AudioEndpoint{Provider: providerLocalOpenAI, BaseURL: h.api.URL},
		TTS:         phone.AudioEndpoint{Provider: providerLocalOpenAI, BaseURL: h.api.URL},
		ControlPort: freePort(t),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	v, err := New(cfg, h.bus)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	v.env = Env{
		GOOS:    "linux",
		Has:     func(string) bool { return true },
		Getenv:  func(string) string { return "" },
		Glob:    func(string) ([]string, error) { return nil, nil },
		Capture: h.mic.capture,
		Play:    h.speaker.play,
	}
	v.BindTurnRunner(func(ctx context.Context, content, session, speaker, audience string, notice func(string)) (string, error) {
		h.mu.Lock()
		reply, err, block, note := h.reply, h.err, h.block, h.notice
		h.mu.Unlock()
		h.turns <- turnCall{ctx: ctx, content: content, session: session, speaker: speaker,
			audience: audience}
		if note != "" {
			notice(note)
			// The whole point of a filler line is that it is heard while the
			// turn works, so this turn does not answer until it has been.
			deadline := time.Now().Add(10 * time.Second)
			for !h.spoke(note) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
		}
		if block {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return reply, err
	})
	h.v = v
	return h
}

func (h *voiceHarness) start() {
	h.t.Helper()
	if err := h.v.Start(context.Background()); err != nil {
		h.t.Fatalf("Start: %v", err)
	}
	h.t.Cleanup(func() { _ = h.v.Stop() })
	// The channel is deaf until the tier is resolved and the mic is open.
	waitUntil(h.t, func() bool { return h.v.ready.Load() })
}

// say feeds one spoken utterance: settle frames, speech, closing silence.
// The speech is long enough to clear the identification length bars, as an
// ordinary spoken sentence is; sayBriefly is the one that is not.
func (h *voiceHarness) say() { h.sayFor(110) }

// sayBriefly feeds an utterance with too little voice in it to name anybody —
// the "yes" that most of a conversation is made of.
func (h *voiceHarness) sayBriefly() { h.sayFor(20) }

func (h *voiceHarness) sayFor(speechFrames int) {
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), speechFrames)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
}

func (h *voiceHarness) turn(within time.Duration) turnCall {
	h.t.Helper()
	select {
	case call := <-h.turns:
		return call
	case <-time.After(within):
		h.t.Fatal("no turn arrived")
		return turnCall{}
	}
}

func (h *voiceHarness) noTurn(within time.Duration) {
	h.t.Helper()
	select {
	case call := <-h.turns:
		h.t.Fatalf("an unexpected turn ran: %q", call.content)
	case <-time.After(within):
	}
}

// synthesized lists every text handed to the TTS endpoint.
func (h *voiceHarness) synthesized() []string {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	var texts []string
	for _, body := range h.api.bodies {
		if input, ok := body["input"].(string); ok {
			texts = append(texts, input)
		}
	}
	return texts
}

// spoke reports whether text has been handed to the TTS endpoint.
func (h *voiceHarness) spoke(text string) bool {
	for _, said := range h.synthesized() {
		if said == text {
			return true
		}
	}
	return false
}

func (h *voiceHarness) setNotice(text string) {
	h.mu.Lock()
	h.notice = text
	h.mu.Unlock()
}

func (h *voiceHarness) setTranscript(text string) {
	h.api.mu.Lock()
	h.api.text = text
	h.api.mu.Unlock()
}

func (h *voiceHarness) setReplyPCM(pcm []byte) {
	h.api.mu.Lock()
	h.api.pcm = pcm
	h.api.mu.Unlock()
}

// setEmbedding scripts one voice in the recording — the ordinary case.
func (h *voiceHarness) setEmbedding(embedding []float64) {
	h.setVoices(speakers.Reading{Embedding: embedding})
}

// setVoices scripts what the speech server heard, in speaking order.
func (h *voiceHarness) setVoices(voices ...speakers.Reading) {
	h.api.mu.Lock()
	h.api.voices = voices
	h.api.mu.Unlock()
}

// enableSpeakerID points the managed speech endpoint at the fake API and
// turns identification on. Call before start.
func (h *voiceHarness) enableSpeakerID(policy string) {
	h.t.Helper()
	h.v.cfg.SpeechServer.Port = portOf(h.t, h.api.URL)
	h.v.cfg.SpeakerID = true
	h.v.cfg.SpeakerThreshold = defaultSpeakerThreshold
	h.v.cfg.UnknownSpeaker = policy
	h.v.openSpeakers()
	// Profiles a test plants by hand belong to the model the fake server
	// answers with; without this the first reading would see the model change
	// and clear them, which is the right production behaviour and the wrong
	// test fixture.
	h.v.speakers.UseModel(h.api.model)
}

// enableRoom turns audience scoping on. Like enableSpeakerID it reaches past
// New, whose validation wants the managed speech server the harness fakes.
func (h *voiceHarness) enableRoom(timeout time.Duration) {
	h.t.Helper()
	h.v.room = newRoom(h.v.home, timeout)
}

// waitQuiet waits for the floor to be genuinely free: no turn, no clip, and
// the playback tail elapsed. The scripted microphone has no real-time pacing,
// so without the last of those a test feeding the next utterance would have it
// captured as a barge on a reply the room has not finished hearing.
func (h *voiceHarness) waitQuiet() {
	h.t.Helper()
	waitUntil(h.t, func() bool {
		return !h.v.player.busy() && !h.v.player.playing() && !h.v.turnInFlight()
	})
}

func TestVoiceRegistersAsAConnector(t *testing.T) {
	for _, name := range channel.Registered() {
		if name == "voice" {
			return
		}
	}
	t.Error("the voice connector never registered")
}

func TestVoiceFactoryDecodesItsOwnSection(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	built := channel.Build(map[string]json.RawMessage{
		"voice": json.RawMessage(`{"stt_api_key": "dg", "elevenlabs_api_key": "el"}`),
	}, bus.New())
	if len(built) != 1 || built[0].Name() != "voice" {
		t.Fatalf("built = %v", built)
	}
	// A section that cannot parse, and one that cannot validate, are both
	// skipped by Build rather than failing the gateway.
	for _, raw := range []string{`{"enabled": "yes"}`, `{"activation": "sometimes"}`} {
		if built := channel.Build(map[string]json.RawMessage{"voice": json.RawMessage(raw)}, bus.New()); len(built) != 0 {
			t.Errorf("section %s built a channel", raw)
		}
	}
}

// The bare wake word is attention, not a request: the agent answers with a
// short prompt instead of running a turn.
func TestVoiceAcknowledgesTheBareWakeWord(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Activation = "wake-word" })
	h.start()
	h.setTranscript("Factor!")
	h.say()
	h.noTurn(2 * time.Second)
	waitUntil(t, func() bool {
		for _, text := range h.synthesized() {
			if text == "Yes?" {
				return true
			}
		}
		return false
	})
}

func TestVoiceSurvivesATranscriptionOutage(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	h.api.fail(http.StatusInternalServerError)
	h.say()
	h.noTurn(2 * time.Second)

	// The outage ends; the next utterance goes through.
	h.api.fail(http.StatusOK)
	h.say()
	h.turn(10 * time.Second)
}

// The whole path, no audio hardware: scripted PCM in, the transcript through
// the agent loop under the one session key, the reply synthesised and heard.
func TestVoiceRunsAnUtteranceThroughTheLoopAndSpeaksTheReply(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	h.say()

	call := h.turn(10 * time.Second)
	if call.session != "voice:local" {
		t.Errorf("session = %q", call.session)
	}
	// The turn carries the user's words and nothing else: the spoken-reply
	// briefing lives in the system prompt (channelBriefing), and anything
	// prepended here would be stored as the user's own testimony and mined
	// for entities by the memory engine.
	if call.content != "hello there" {
		t.Errorf("turn content = %q, want the bare transcript", call.content)
	}

	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	if texts := h.synthesized(); len(texts) == 0 || texts[len(texts)-1] != "as you wish" {
		t.Errorf("synthesized = %v, want the reply", texts)
	}
}

func TestVoiceWakeWordGatesAndStripsItself(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Activation = "wake-word" })
	h.mu.Lock()
	h.reply = "" // a blank reply is not spoken, so no follow-up window opens
	h.mu.Unlock()
	h.start()

	h.setTranscript("Factor, what time is it?")
	h.say()
	call := h.turn(10 * time.Second)
	if !contains(call.content, "what time is it?") || contains(call.content, "Factor,") {
		t.Errorf("turn content = %q, want the wake word stripped", call.content)
	}

	h.setTranscript("nothing for you")
	h.say()
	h.noTurn(2 * time.Second)
}

func TestVoiceBargeInReplacesTheReply(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setReplyPCM(clip(120000)) // 2.5 s of reply: plenty of room to interrupt
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })

	// Talk over it: the reply pauses at speech start, and once the utterance
	// gates in, playback is discarded and a new turn runs.
	h.setTranscript("actually, stop")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	second := h.turn(10 * time.Second)
	if !contains(second.content, "actually, stop") {
		t.Errorf("the barge-in turn carries %q", second.content)
	}
	// The first reply's helper run ended short of the clip: it was killed at
	// the barge, and never resumed.
	if first := h.speaker.runLength(0); first >= 120000 {
		t.Errorf("the interrupted reply still played all %d bytes", first)
	}
}

func TestVoiceBargeInCancelsATurnStillThinking(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.block = true // the runner answers only by being cancelled
	h.mu.Unlock()
	h.start()

	h.say()
	first := h.turn(10 * time.Second)

	h.mu.Lock()
	h.block = false
	h.mu.Unlock()
	h.say()
	h.turn(10 * time.Second)

	select {
	case <-first.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Error("the superseded turn was never cancelled")
	}
}

// A barge-in transcript carries the agent's own words from the speakers
// before the user's; the wake word must count wherever it appears, or "Factor,
// stop" over a reply gets rejected and the reply talks on.
func TestVoiceBargeInHearsTheWakeWordMidTranscript(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) {
		c.Activation = "wake-word"
		c.FollowUpSeconds = 1
	})
	h.setReplyPCM(clip(120000))
	h.start()

	h.setTranscript("factor hello")
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	time.Sleep(1100 * time.Millisecond) // the follow-up window lapses

	// What the mic actually hears: the reply from the speakers, then the user.
	// Not a bare "stop", which is an instant command and runs no turn at all
	// (command.go): a request the model has to answer.
	h.setTranscript("and the weather tomorrow will be Factor what about Sunday")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	if call := h.turn(10 * time.Second); !contains(call.content, "what about Sunday") ||
		contains(call.content, "weather tomorrow") {
		t.Errorf("the barge turn carried %q, want just what follows the wake word", call.content)
	}

	// Off playback the same mid-sentence mention stays rejected: someone
	// merely talking about Factor must not trigger it. Wait for the barge
	// turn's own reply to start and finish, and its follow-up window to
	// lapse, or this utterance would be a barge too.
	waitUntil(t, func() bool { return h.v.player.busy() })
	waitUntil(t, func() bool { return !h.v.player.busy() })
	time.Sleep(1100 * time.Millisecond)
	h.setTranscript("we discussed factor yesterday")
	h.say()
	h.noTurn(2 * time.Second)
}

// A barge-in does not need the wake word: it is spoken over the agent's own
// voice, so it is the word transcription mangles most — and talking over the
// reply is already the interruption.
func TestVoiceBargeInNeedsNoWakeWord(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) {
		c.Activation = "wake-word"
		c.FollowUpSeconds = 1 // the window must lapse, or it would mask the barge
	})
	h.setReplyPCM(clip(120000))
	h.start()

	h.setTranscript("factor hello")
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	time.Sleep(1100 * time.Millisecond) // let the wake-word window lapse

	h.setTranscript("stop, delete them all")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	if call := h.turn(10 * time.Second); !contains(call.content, "delete them all") {
		t.Errorf("the barge turn carried %q", call.content)
	}
}

// A barge-in the transcriber hears nothing in — a slammed door loud enough to
// open the mic — resumes the reply instead of abandoning it.
func TestVoiceUnintelligibleBargeInResumesTheReply(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) {
		c.Activation = "wake-word"
		c.FollowUpSeconds = 1 // the window after the reply must not mask the rejection
	})
	pcm := clip(120000)
	h.setReplyPCM(pcm)
	h.start()

	h.setTranscript("factor hello")
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	time.Sleep(1100 * time.Millisecond) // let the wake-word window lapse

	h.setTranscript("")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	h.noTurn(2 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) >= len(pcm) })
}

// The reply leaking from the speakers back into the microphone is not the
// user: a barged utterance that is nothing but the agent's own recent words is
// discarded as echo and the reply plays on.
func TestVoiceIgnoresItsOwnEchoFromTheSpeakers(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.reply = "the weather in madrid is sunny today"
	h.mu.Unlock()
	pcm := clip(120000)
	h.setReplyPCM(pcm)
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })

	// What the mic hears is the reply itself, coming back off the walls.
	h.setTranscript("the weather in madrid is sunny today")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	h.noTurn(2 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) >= len(pcm) })
}

// A real barge-in arrives with the reply's tail in front of it; only the
// user's words behind the echo become the turn.
func TestVoiceKeepsTheUserWordsBehindItsOwnEcho(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setReplyPCM(clip(120000))
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })

	h.setTranscript("as you wish what about tomorrow")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	call := h.turn(10 * time.Second)
	if call.content != "what about tomorrow" {
		t.Errorf("the barge turn carried %q, want the user's words with the echo stripped", call.content)
	}
}

// output_volume scales the synthesized voice on its way to the speakers — the
// blunt lever against feedback when the room is loud.
func TestVoiceOutputVolumeScalesTheReply(t *testing.T) {
	off := false
	// A constant-level frame is what the clarity filter removes as DC, so
	// the scaling is measured with the filter off.
	h := newVoiceHarness(t, func(c *Config) { c.OutputVolume = 50; c.ClearVoice = &off })
	h.setReplyPCM(toneFrame(1000))
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return len(h.speaker.heard()) >= frameBytes })

	heard := h.speaker.heard()
	if v := int16(binary.LittleEndian.Uint16(heard)); v != 500 {
		t.Errorf("first sample = %d, want half the synthesized 1000", v)
	}
}

// With speaker identification on and unknown voices enrolling, the first
// voice the machine hears becomes its owner and keeps the original session;
// a second, different voice holds its own conversation under its own key,
// with its words marked so the agent knows who is talking.
func TestVoiceSpeakerIdentificationSeparatesConversations(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	owner := h.turn(10 * time.Second)
	if owner.session != sessionKey || owner.content != "hello there" {
		t.Errorf("the owner's turn ran as %q in %q", owner.content, owner.session)
	}
	h.waitQuiet()

	// The owner again: same voice, same session, nothing marked.
	h.say()
	again := h.turn(10 * time.Second)
	if again.session != sessionKey || again.content != "hello there" {
		t.Errorf("the owner's second turn ran as %q in %q", again.content, again.session)
	}
	h.waitQuiet()

	// A different voice: enrolled on the spot, spoken to in its own session.
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	guest := h.turn(10 * time.Second)
	if guest.session != sessionKey+":speaker-2" {
		t.Errorf("the guest's turn ran in %q", guest.session)
	}
	// The name travels beside the words, not inside them: what the guest
	// actually said is what reaches the loop, and the loop decides how to
	// show it to the model and how memory records it.
	if guest.content != "hello there" || guest.speaker != "speaker-2" {
		t.Errorf("the guest's turn arrived as content %q from speaker %q", guest.content, guest.speaker)
	}
	if owner.speaker != "" {
		t.Errorf("the owner's turn was attributed to %q; a house with one voice narrates nobody", owner.speaker)
	}
}

// An utterance too short to embed — half a second of "sí" — inherits the
// conversation's current speaker instead of falling back to the owner's
// session mid-dialogue.
func TestVoiceShortUtteranceInheritsTheCurrentSpeaker(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	// The owner enrolls, then a guest speaks a full sentence.
	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	if call := h.turn(10 * time.Second); call.session != sessionKey+":speaker-2" {
		t.Fatalf("the guest's turn ran in %q", call.session)
	}
	h.waitQuiet()

	// A short answer follows: too little voice to embed, but the guest is
	// still the one talking. The owner's embedding on the wire proves the
	// short path never asked for one.
	h.setEmbedding([]float64{1, 0, 0})
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	if call := h.turn(10 * time.Second); call.session != sessionKey+":speaker-2" {
		t.Errorf("the short follow-up ran in %q, want the guest's session", call.session)
	}
}

// The embedding endpoint answering nothing — a server without the speaker
// model, an utterance it could not read — leaves the turn running, unnamed.
func TestVoiceRunsTheTurnWhenTheEmbeddingIsUnavailable(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding(nil)
	h.say()
	call := h.turn(10 * time.Second)
	if call.session != sessionKey || call.content != "hello there" {
		t.Errorf("the unnamed turn ran as %q in %q", call.content, call.session)
	}
	if profiles := h.v.speakers.List(); len(profiles) != 0 {
		t.Errorf("an utterance nobody could embed was enrolled: %+v", profiles)
	}
}

// Under the anonymous policy an unknown voice is not enrolled and not named:
// the conversation stays the channel's original one.
func TestVoiceUnknownSpeakerStaysAnonymousByDefault(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownAnonymous)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	call := h.turn(10 * time.Second)
	if call.session != sessionKey || call.content != "hello there" {
		t.Errorf("an anonymous turn ran as %q in %q", call.content, call.session)
	}
	if profiles := h.v.speakers.List(); len(profiles) != 0 {
		t.Errorf("the anonymous policy enrolled %+v", profiles)
	}
}

// The speakers tool is how profiles get their real names: renaming defaults
// to whoever spoke last, so "soy Roxana" works without naming a profile.
func TestVoiceSpeakersTool(t *testing.T) {
	h := newVoiceHarness(t, nil)
	if len(h.v.Toolset()) != 1 {
		t.Error("the speakers tool exists without speaker_id")
	}
	h.enableSpeakerID(unknownEnroll)
	if len(h.v.Toolset()) != 2 {
		t.Error("speaker_id did not bring the speakers tool")
	}
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0)})
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 1)})

	tool := &speakers.Tool{Store: h.v.speakers}
	run := func(ctx context.Context, args map[string]any) *tools.Result { return tool.Execute(ctx, args) }
	atMic := channel.WithTalker(context.Background(), &talker{voice: h.v})
	imRoxana := map[string]any{"action": "introduce", "name": "Roxana"}

	if res := run(atMic, imRoxana); !res.IsError {
		t.Error("a name was given to a voice nobody had saved")
	}
	h.v.rememberSpeaker(speakerIdentity{name: "speaker-2", via: viaMatch, similarity: 0.9})
	// Whoever spoke last at the microphone is not whoever is writing in a chat.
	if res := run(context.Background(), imRoxana); !res.IsError {
		t.Error("a name given in a chat went to the last voice at the microphone")
	}
	if res := run(atMic, imRoxana); res.IsError {
		t.Fatalf("introduce: %s", res.ForLLM)
	}
	if name := h.v.speakers.Match(vec(0, 1)).Name; name != "Roxana" {
		t.Errorf("the voice that was speaking was not the one named; match = %q", name)
	}
	if h.v.lastSpeakerName() != "Roxana" {
		t.Errorf("the sticky speaker still answers to %q", h.v.lastSpeakerName())
	}
	if res := run(atMic, imRoxana); res.IsError {
		t.Errorf("introducing herself again: %s", res.ForLLM)
	}
	if res := run(atMic, map[string]any{"action": "introduce", "name": "Lucía"}); !res.IsError {
		t.Error("a voice saved under a person's name was handed to somebody else")
	}

	listed := run(atMic, map[string]any{"action": "list"})
	if !contains(listed.ForLLM, "speaker-1 (primary)") || !contains(listed.ForLLM, "Speaking now: Roxana") {
		t.Errorf("list = %q", listed.ForLLM)
	}
	if res := run(atMic, map[string]any{"action": "forget", "name": "Roxana"}); res.IsError {
		t.Fatalf("forget: %s", res.ForLLM)
	}
	if name := h.v.speakers.Match(vec(0, 1)).Name; name == "Roxana" {
		t.Error("a forgotten voice still matches")
	}
}

func TestVoicePushToTalkOnlyHearsWhenArmed(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Activation = "push-to-talk" })
	h.start()

	h.say()
	h.noTurn(2 * time.Second)

	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/ptt", h.v.cfg.ControlPort), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("ptt = HTTP %d", resp.StatusCode)
	}

	h.say()
	if call := h.turn(10 * time.Second); !contains(call.content, "hello there") {
		t.Errorf("the armed utterance carried %q", call.content)
	}
}

// A restart notice arrives the moment the gateway boots, while the local
// speech server is still loading its models: it must wait for the tier to
// resolve, not bounce off the channel as an error.
func TestVoiceSendDuringStartupWaitsForTheSpeechTier(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.api.stall()
	if err := h.v.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = h.v.Stop() })

	if err := h.v.Send(context.Background(), bus.OutboundMessage{Channel: "voice", Content: "back after the upgrade"}); err != nil {
		t.Fatalf("a message during startup was refused: %v", err)
	}
	h.api.release()
	waitUntil(t, func() bool { return h.spoke("back after the upgrade") })
}

// A channel whose Start never ran (or failed before the run context existed)
// must refuse the message, not accept it into a goroutine that panics.
func TestVoiceSendBeforeStartRefuses(t *testing.T) {
	h := newVoiceHarness(t, nil)
	if err := h.v.Send(context.Background(), bus.OutboundMessage{Channel: "voice", Content: "x"}); err == nil {
		t.Error("a never-started channel accepted a message")
	}
}

func voiceSay(t *testing.T, v *Voice) tools.Tool {
	t.Helper()
	for _, tool := range v.Toolset() {
		if tool.Name() == "voice_say" {
			return tool
		}
	}
	t.Fatal("the voice channel offers no voice_say")
	return nil
}

// A task another agent hands this machine has no speakers of its own: asked
// to say something aloud, it says it through this channel, and hears back
// only once the words have been heard.
func TestVoiceSaySpeaksForATurnThatIsNotSpoken(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	tool := voiceSay(t, h.v)
	if tool.Parameters()["type"] != "object" || tool.Description() == "" {
		t.Error("the tool schema is incomplete")
	}
	ctx := tools.WithToolContext(context.Background(),
		tools.ToolContext{Channel: "a2a", SessionKey: "a2a:peer:ctx", Audience: tools.AudienceShared})
	res := tool.Execute(ctx, map[string]any{"message": "the closet box is up"})
	if res.IsError || !strings.Contains(res.ForLLM, "Said aloud") {
		t.Fatalf("Execute: %s", res.ForLLM)
	}
	if !h.spoke("the closet box is up") {
		t.Error("the tool answered before the words were spoken")
	}

	h.api.mu.Lock()
	h.api.status = http.StatusInternalServerError
	h.api.mu.Unlock()
	if res := tool.Execute(ctx, map[string]any{"message": "one more"}); !res.IsError ||
		!strings.Contains(res.ForLLM, "not said aloud") {
		t.Errorf("a failed synthesis reported %q", res.ForLLM)
	}
}

func TestVoiceSayRefuses(t *testing.T) {
	h := newVoiceHarness(t, nil)
	tool := voiceSay(t, h.v)
	shared := tools.WithToolContext(context.Background(),
		tools.ToolContext{Channel: "a2a", Audience: tools.AudienceShared})
	if res := tool.Execute(shared, map[string]any{"message": "hi"}); !res.IsError ||
		!strings.Contains(res.ForLLM, "not running") {
		t.Errorf("a never-started channel answered %q", res.ForLLM)
	}
	h.enableRoom(time.Hour)
	h.start()
	if res := tool.Execute(shared, map[string]any{"message": " "}); !res.IsError {
		t.Error("an empty message was accepted")
	}
	// A spoken turn holds the floor it would wait for.
	spoken := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "voice"})
	if res := tool.Execute(spoken, map[string]any{"message": "hi"}); !res.IsError {
		t.Error("a spoken turn was handed the speakers")
	}
	// So does a scheduled turn reporting to them.
	toSpeakers := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "cron", Outlet: "voice"})
	if res := tool.Execute(toSpeakers, map[string]any{"message": "hi"}); !res.IsError {
		t.Error("a turn whose reply is spoken was handed the speakers too")
	}
	// A caller is not in the room: the words reach it only when they were
	// meant for whoever is there.
	call := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "phone"})
	if res := tool.Execute(call, map[string]any{"message": "the answer"}); !res.IsError || h.spoke("the answer") {
		t.Error("an answer to a caller was spoken at home")
	}
	if res := tool.Execute(call, map[string]any{"message": "ten minutes away", "at_home": true}); res.IsError ||
		!h.spoke("ten minutes away") {
		t.Errorf("a caller could not have something said at home: %s", res.ForLLM)
	}
	// A private turn says nothing to a room with company in it.
	h.v.room.declare(true, []string{"Roxana"}, time.Now())
	private := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "telegram"})
	if res := tool.Execute(private, map[string]any{"message": "your passport number"}); !res.IsError {
		t.Error("a private turn was spoken into a shared room")
	}
	if h.spoke("your passport number") {
		t.Error("the private words reached the speakers")
	}
	if res := tool.Execute(shared, map[string]any{"message": "dinner is ready"}); res.IsError {
		t.Errorf("a shared turn was refused: %s", res.ForLLM)
	}
}

// The microphone is the case steering exists for: a spoken question during a
// job's turn is answered on the same speakers either way, so it belongs in
// that turn rather than in a queue behind it.
func TestVoiceAsksToBeSteeredRatherThanQueued(t *testing.T) {
	h := newVoiceHarness(t, nil)
	if _, ok := any(h.v).(channel.Steerable); !ok {
		t.Error("the voice channel does not declare channel.Steerable, so a turn it starts " +
			"while the session is busy waits in silence")
	}
}

// A turn this channel is not running — a finished background job reporting
// back — reaches the speakers only through Send, notes included. Dropping the
// notes leaves a turn that spends minutes in tools completely mute, which is
// the silence a user cannot tell from a hang.
func TestVoiceSpeaksBusNotesAheadOfTheReplyTheyPrecede(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()

	if err := h.v.Send(context.Background(), bus.OutboundMessage{Interim: true, Content: "thinking…"}); err != nil {
		t.Fatalf("interim: %v", err)
	}
	if err := h.v.Send(context.Background(), bus.OutboundMessage{Content: "the job finished"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitUntil(t, func() bool { return h.spoke("the job finished") })

	var order []string
	for _, said := range h.synthesized() {
		if said == "thinking…" || said == "the job finished" {
			order = append(order, said)
		}
	}
	if len(order) != 2 || order[0] != "thinking…" || order[1] != "the job finished" {
		t.Errorf("spoken order = %q, want the note then the reply", order)
	}
}

// Silence is the only thing a spoken turn gives the user to go on, so what
// the agent says before reaching for a tool is spoken while it works — ahead
// of the answer it precedes, not after it.
func TestVoiceSpeaksWhatATurnSaysOnItsWayToTheAnswer(t *testing.T) {
	const note = "one moment, looking that up"
	h := newVoiceHarness(t, nil)
	h.setNotice(note)
	h.start()

	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.spoke("as you wish") })

	var order []string
	for _, said := range h.synthesized() {
		if said == note || said == "as you wish" {
			order = append(order, said)
		}
	}
	if len(order) != 2 || order[0] != note || order[1] != "as you wish" {
		t.Errorf("spoken order = %q, want the note then the answer", order)
	}
}

func TestVoiceReopensTheMicrophoneAfterAHelperCrash(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	h.mic.die()
	waitUntil(t, func() bool { return h.mic.opens.Load() >= 2 })
	// The channel still works end to end on the reopened stream.
	waitUntil(t, func() bool { return h.v.ready.Load() })
	h.say()
	h.turn(10 * time.Second)
}

// micHealth reads the control endpoint's microphone gauges.
func micHealth(t *testing.T, port int) (level, floor float64, silent bool) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		MicLevel  float64 `json:"mic_level"`
		MicFloor  float64 `json:"mic_floor"`
		MicSilent bool    `json:"mic_silent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.MicLevel, body.MicFloor, body.MicSilent
}

// The health endpoint answers the first question of a mute session: is any
// signal reaching the code at all?
func TestVoiceHealthReportsMicrophoneGauges(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()

	h.mic.feed(repeat(toneFrame(2000), 10)...)
	waitUntil(t, func() bool {
		level, floor, _ := micHealth(t, h.v.cfg.ControlPort)
		return level > 0 && floor > 0
	})
}

// An unbroken run of exact-zero samples is the signature of a dead signal
// path — the wrong device, or a helper whose device was re-enumerated under
// it, which reads zeroes forever without failing. The channel must reopen the
// stream rather than warn and keep listening to nothing.
func TestVoiceRecoversFromADigitallySilentMicrophone(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()

	h.mic.feed(repeat(silenceFrame(), 10*1000/frameMs+5)...)
	waitUntil(t, func() bool {
		_, _, silent := micHealth(t, h.v.cfg.ControlPort)
		return silent
	})
	// The dead stream is handed back and reopened, and the flag holds
	// through the reopen: no sound has returned yet.
	waitUntil(t, func() bool { return h.mic.opens.Load() >= 2 })
	waitUntil(t, func() bool { return h.v.ready.Load() })
	if _, _, silent := micHealth(t, h.v.cfg.ControlPort); !silent {
		t.Error("the silent flag dropped on reopen, before any sound returned")
	}

	// Real signal clears the flag, and the reopened stream hears end to end.
	h.mic.feed(repeat(toneFrame(500), 5)...)
	waitUntil(t, func() bool {
		_, _, silent := micHealth(t, h.v.cfg.ControlPort)
		return !silent
	})
	h.say()
	h.turn(10 * time.Second)
}

func TestVoiceStartFailures(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.ControlPort = freePort(t)

	unbound, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := unbound.Start(context.Background()); err == nil || !contains(err.Error(), "not attached") {
		t.Errorf("Start without a loop = %v", err)
	}

	deaf, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	deaf.BindTurnRunner(func(context.Context, string, string, string, string, func(string)) (string, error) { return "", nil })
	deaf.env = scriptedEnv("linux") // no helpers at all
	if err := deaf.Start(context.Background()); err == nil || !contains(err.Error(), "helper") {
		t.Errorf("Start without helpers = %v", err)
	}

	taken, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.ControlPort))
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	blocked, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	blocked.BindTurnRunner(func(context.Context, string, string, string, string, func(string)) (string, error) { return "", nil })
	blocked.env = scriptedEnv("linux", "parec", "paplay")
	if err := blocked.Start(context.Background()); err == nil || !contains(err.Error(), "control") {
		t.Errorf("Start on a taken port = %v", err)
	}
}

func TestVoiceChannelShape(t *testing.T) {
	h := newVoiceHarness(t, nil)
	if h.v.Name() != "voice" {
		t.Errorf("Name = %q", h.v.Name())
	}
	if h.v.MaxMessageLength() != 0 {
		t.Errorf("MaxMessageLength = %d, want unlimited", h.v.MaxMessageLength())
	}
	if !bus.External("voice") {
		t.Error("voice must be an external channel: proactive messages can reach it")
	}
}

// gateNow judges an utterance that began this instant — the common case in
// these tests, where capture latency is not what is being exercised. A barge
// is by definition overlapped: it opened while the speakers were going.
func (v *Voice) gateNow(text string, barged bool) decision {
	return v.gate(text, time.Now(), barged, barged)
}

func TestGateDecisions(t *testing.T) {
	build := func(activation string) *Voice {
		t.Setenv("FACTOR_HOME", t.TempDir())
		cfg := validConfig()
		cfg.Activation = activation
		v, err := New(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	always := build("always")
	if dec := always.gateNow("anything", false); !dec.accept || dec.text != "anything" {
		t.Errorf("always: %+v", dec)
	}
	if dec := always.gateNow("  ", false); dec.accept {
		t.Error("an empty transcript was accepted")
	}

	ptt := build("push-to-talk")
	if dec := ptt.gateNow("anything", false); dec.accept {
		t.Error("push-to-talk accepted without being armed")
	}
	ptt.mu.Lock()
	ptt.pttUntil = time.Now().Add(time.Minute)
	ptt.mu.Unlock()
	if dec := ptt.gateNow("now", false); !dec.accept {
		t.Error("an armed push-to-talk rejected the utterance")
	}
	if dec := ptt.gateNow("again", false); dec.accept {
		t.Error("one arm admitted two utterances")
	}

	wake := build("wake-word")
	if dec := wake.gateNow("factor do the thing", false); !dec.accept || dec.text != "do the thing" {
		t.Errorf("wake word: %+v", dec)
	}
	if dec := wake.gateNow("do the thing", false); dec.accept {
		t.Error("wake-word mode accepted an unaddressed utterance")
	}
	if dec := wake.gateNow("Factor", false); !dec.acknowledge || dec.accept {
		t.Errorf("the bare wake word should acknowledge: %+v", dec)
	}
	// The bare wake word opened the follow-up window.
	if dec := wake.gateNow("do the thing", false); !dec.accept {
		t.Error("the follow-up window did not admit the next utterance")
	}
	wake.mu.Lock()
	wake.windowUntil = time.Time{}
	wake.mu.Unlock()
	if dec := wake.gateNow("do the thing", false); dec.accept {
		t.Error("a closed window still admitted utterances")
	}
	// A long sentence begun inside the window is admitted even though the
	// window lapsed while it was being spoken and transcribed.
	wake.mu.Lock()
	wake.windowUntil = time.Now().Add(-time.Second)
	wake.mu.Unlock()
	if dec := wake.gate("do the thing", time.Now().Add(-2*time.Second), false, false); !dec.accept {
		t.Error("an utterance was judged by when transcription finished, not when it began")
	}
	// Push-to-talk arms in wake-word mode too: the misfire rescue.
	wake.ArmPTT()
	if dec := wake.gateNow("no wake word here", false); !dec.accept {
		t.Error("push-to-talk did not override the wake word")
	}
	// A barge-in — captured over the agent's own voice — is an interruption
	// in its own right: no wake word, no window.
	if dec := wake.gateNow("stop right there", true); !dec.accept || dec.text != "stop right there" {
		t.Errorf("barge-in without the wake word: %+v", dec)
	}
}

func TestStripWakeWord(t *testing.T) {
	cases := []struct {
		text, wake string
		anywhere   bool
		want       string
		ok         bool
	}{
		{"Factor, open the browser", "factor", false, "open the browser", true},
		{"hey factor status report", "factor", false, "status report", true},
		{"FACTOR!", "factor", false, "", true},
		{"hey Jarvis do it", "hey jarvis", false, "do it", true},
		{"refactor this function", "factor", false, "", false},
		// The wake word may sit second ("hey factor"), which makes this a
		// deliberate false positive; push-to-talk is the documented rescue.
		{"the factor of two", "factor", false, "of two", true},
		{"and the factor of two", "factor", false, "", false}, // but no deeper than second
		{"completely unrelated", "factor", false, "", false},
		{"factor", "", false, "", false},
		// A barge-in transcript opens with the speakers' own words, so the
		// wake word counts anywhere in it.
		{"the forecast for tomorrow says Factor stop the reply", "factor", true, "stop the reply", true},
		{"tomorrow will be sunny with FACTOR", "factor", true, "", true},
		{"tomorrow will be sunny all day", "factor", true, "", false},
	}
	for _, tc := range cases {
		got, ok := stripWakeWord(tc.text, tc.wake, tc.anywhere)
		if got != tc.want || ok != tc.ok {
			t.Errorf("stripWakeWord(%q, %q, %v) = %q, %v; want %q, %v", tc.text, tc.wake, tc.anywhere, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSpokenLinesAreLocalized(t *testing.T) {
	if !contains(spokenFailure("es-MX"), "Perdón") || contains(spokenFailure("en"), "Perdón") {
		t.Error("spokenFailure localization")
	}
	if ackLine("es") != "¿Sí?" || ackLine("en") != "Yes?" {
		t.Error("ackLine localization")
	}
}

func contains(haystack, needle string) bool { return strings.Contains(haystack, needle) }

// At debug the channel prints every profile's score against the voice it just
// heard — the runners-up the decision alone does not report, and the numbers
// speaker_threshold is tuned against.
func TestVoiceLogsSpeakerScoresAtDebug(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	slog.SetLogLoggerLevel(slog.LevelDebug)
	t.Cleanup(func() { log.SetOutput(os.Stderr); slog.SetLogLoggerLevel(slog.LevelInfo) })

	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	h.turn(10 * time.Second)

	logged := out.String()
	if !strings.Contains(logged, "speaker scores") || !strings.Contains(logged, "speaker-1=") {
		t.Errorf("the per-profile scores never reached the log:\n%s", logged)
	}
	if !strings.Contains(logged, "threshold=0.5") {
		t.Errorf("the scores line does not say what they were judged against:\n%s", logged)
	}
}

// embedded is how much audio each speaker-embedding request carried.
func (h *voiceHarness) embedded() []int {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return append([]int(nil), h.api.embedded...)
}

// The failure this guards is the one that fills a log with the agent
// interviewing itself. A user who starts talking in the pause before the reply
// lands has the microphone segment open when the speakers begin, so the whole
// reply is recorded behind their words — and the segment never started over
// playback, so nothing about it looks like a barge. What comes back has to be
// recognized as the agent's own voice all the same.
func TestVoiceDoesNotAnswerAReplyThatLandedMidUtterance(t *testing.T) {
	const line = "the weather in madrid is sunny and warm today"
	h := newVoiceHarness(t, nil)
	h.setReplyPCM(clip(96000)) // two seconds, so it is still sounding
	h.start()

	// The microphone opens while the room is quiet: not a barge.
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 15)...)
	waitUntil(t, func() bool { return h.v.player != nil })

	// The agent starts speaking into that open segment.
	go func() { _ = h.v.Send(context.Background(), bus.OutboundMessage{Content: line}) }()
	waitUntil(t, func() bool { return h.v.player.playing() })

	// What the microphone hands back is the sentence off the speakers.
	h.setTranscript(line)
	h.mic.feed(repeat(toneFrame(8000), 15)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	h.noTurn(3 * time.Second)
}

// Audio recorded with the agent's own voice in it belongs to two speakers at
// once. Matching it against a profile would name the wrong person and folding
// it in would move the profile toward the synthesizer, so it is never
// embedded at all.
func TestVoiceNeverEmbedsAudioItsOwnVoiceIsIn(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.setReplyPCM(clip(96000))
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 15)...)
	go func() {
		_ = h.v.Send(context.Background(), bus.OutboundMessage{Content: "a spoken note"})
	}()
	waitUntil(t, func() bool { return h.v.player.playing() })
	h.mic.feed(repeat(toneFrame(8000), 40)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)

	h.turn(10 * time.Second)
	if got := h.embedded(); len(got) != 0 {
		t.Errorf("audio the agent was speaking during was embedded anyway: %v bytes", got)
	}
	if h.v.speakers.HasProfiles() {
		t.Error("a profile was enrolled from a recording holding two voices")
	}
}

// Nearly a fifth of everything the detector opens comes back from the
// transcriber as nothing at all — a door, a chair, a dog — and a little of
// what is left comes back as the credits of a subtitled video, which the
// decoder is entirely confident it heard. Neither holds a person. Reading a
// voice out of that audio names somebody who was never in the room (on this
// machine it has scored 0.40 against the owner's own profile) and, with a
// room being tracked, declares the house shared on the strength of it.
func TestVoiceDoesNotReadVoicesOutOfAudioNobodySpokeIn(t *testing.T) {
	for _, tc := range []struct{ name, transcript string }{
		{"nothing at all", ""},
		{"a subtitle credit", "Gracias por ver el video."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newVoiceHarness(t, nil)
			h.enableSpeakerID(unknownEnroll)
			h.enableRoom(time.Hour)
			h.start()

			h.setEmbedding([]float64{1, 0, 0})
			h.setTranscript(tc.transcript)
			h.say()
			h.noTurn(2 * time.Second)

			if got := h.embedded(); len(got) != 0 {
				t.Errorf("audio no person was transcribed out of was embedded anyway: %v", got)
			}
			if h.v.speakers.HasProfiles() {
				t.Error("a profile was enrolled from audio nobody spoke in")
			}
			if h.v.room.snapshot(time.Now()).Shared {
				t.Error("noise declared the room shared")
			}
		})
	}
}

// Creating a profile is the most expensive mistake this store can make. A
// spurious one never goes away on its own, it competes for every later match,
// and it is how a household of three ends up with fifteen voices — so minting
// one takes more speech than matching one does.
func TestVoiceDoesNotEnrollFromAGlimpseOfAVoice(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.sayFor(70) // around two seconds: enough to match on, not to enroll from
	h.turn(10 * time.Second)
	if got := h.v.speakers.List(); len(got) != 0 {
		t.Errorf("a profile was minted from a glimpse of a voice: %+v", got)
	}
}

// The failure this whole split exists for. Two people talking to each other
// leave gaps far shorter than silence_ms, so their exchange arrives as one
// recording; read as one voice it is a blend that lands on whichever profile
// it is nearest, and both of them answer to that one name.
func TestVoiceTellsTwoPeopleApartInOneRecording(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.start()

	// The owner alone first, so the machine knows one voice.
	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()

	// Now the owner and somebody else, in one recording the segmenter never
	// closed between them.
	h.setVoices(
		speakers.Reading{Embedding: []float64{1, 0, 0}},
		speakers.Reading{Embedding: []float64{0, 1, 0}})
	h.sayFor(220)
	call := h.turn(10 * time.Second)

	if call.audience != tools.AudienceShared {
		t.Errorf("audience = %q, want shared: two people were in the recording", call.audience)
	}
	if call.session != sessionKey+":"+roomSessionSlug {
		t.Errorf("session = %q, want the room's", call.session)
	}
	// Told apart, but not written down. A recording holding two people is
	// the one the diarizer is most likely to have split wrongly, and a
	// profile outlives the mistake — so the guest is recognized as somebody
	// else without a profile being minted for them here.
	if got := h.v.speakers.List(); len(got) != 1 {
		t.Errorf("a recording holding two voices minted profiles: %+v", got)
	}

	// They get one the moment they say something on their own.
	h.waitQuiet()
	h.setEmbedding([]float64{0, 1, 0})
	h.say()
	h.turn(10 * time.Second)
	if got := h.v.speakers.List(); len(got) != 2 {
		t.Errorf("a guest speaking alone was not enrolled: %+v", got)
	}
}

// A score above the threshold is not on its own evidence of who spoke. In
// this house the two distributions overlap — the same person has matched
// their own profile at 0.36 and a different person has come within 0.45 of
// one — so what has to decide is the distance back to the second-closest
// profile. A reading that sits between two of them is a coin flip, and
// calling it would both answer as the wrong person and drag the two profiles
// toward each other, which is how they collapse into one.
func TestVoiceWillNotChooseBetweenTwoProfilesTooCloseTogether(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownAnonymous)
	h.start()

	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 0, 1)}) // the owner, who keeps the plain session
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0, 0)})
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 1, 0)})
	if err := h.v.speakers.Rename("speaker-2", "Ana"); err != nil {
		t.Fatal(err)
	}
	if err := h.v.speakers.Rename("speaker-3", "Bob"); err != nil {
		t.Fatal(err)
	}

	// Ana, unmistakably.
	h.setEmbedding(vec(1, 0, 0))
	h.say()
	if got := h.turn(10 * time.Second).session; got != sessionKey+":ana" {
		t.Fatalf("session = %q, want Ana's", got)
	}
	h.waitQuiet()
	settled := h.v.speakers.List()

	// Now a reading exactly between Ana and Bob.
	h.setEmbedding(vec(1, 1, 0))
	h.say()
	call := h.turn(10 * time.Second)

	if call.session != sessionKey+":ana" {
		t.Errorf("session = %q: an unreadable moment mid-conversation belongs to whoever was just talking", call.session)
	}
	if got := h.v.speakers.List(); !reflect.DeepEqual(got, settled) {
		t.Errorf("an ambiguous reading moved the store: %+v, was %+v", got, settled)
	}
}

// The reading confidentiality can least afford to get wrong: the owner and a
// guest in one recording, the guest matching nobody and saying too little to
// be enrolled. One recording
// holds at most one owner, so somebody else is here — arithmetic says so even
// where acoustics cannot, and without it a private answer is spoken over both
// of them.
func TestVoiceSharesTheRoomForASecondVoiceItCannotName(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	if h.v.room.snapshot(time.Now()).Shared {
		t.Fatal("the owner alone made the room shared")
	}

	h.setVoices(
		speakers.Reading{Embedding: []float64{1, 0, 0}, Seconds: 3},
		speakers.Reading{Embedding: []float64{0, 1, 0}, Seconds: 1.2}) // a remark nobody can name
	h.say()
	if call := h.turn(10 * time.Second); call.audience != tools.AudienceShared {
		t.Errorf("audience = %q, want shared: a voice that is not the owner's was in the room",
			call.audience)
	}
}

// Matching and learning are different bets. A borderline match costs one
// misattributed sentence; borderline audio folded into a centroid moves it,
// and every later match is judged against the moved one — which is how a
// profile drifts until its owner stops being recognized.
func TestVoiceLearnsOnlyFromAConfidentMatch(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	if got := h.v.speakers.List(); len(got) != 1 || got[0].Utterances != 1 {
		t.Fatalf("the first voice enrolled as %+v", got)
	}

	// Cosine 0.42 against the profile: over the threshold, under the bar for
	// teaching it.
	h.setEmbedding([]float64{0.42, 0.9075, 0})
	h.say()
	if call := h.turn(10 * time.Second); call.session != sessionKey {
		t.Errorf("a borderline match ran in %q", call.session)
	}
	h.waitQuiet()
	if got := h.v.speakers.List(); got[0].Utterances != 1 {
		t.Errorf("a borderline match was folded into the profile: %+v", got)
	}

	// The same voice again, unmistakably: that one teaches.
	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.v.speakers.List()[0].Utterances == 2 })
}

// A conversation under way is mostly short replies, and none of them carry
// enough voice to identify. Measuring the sticky window from the last
// utterance long enough to read means the window quietly runs out while the
// person is still talking, and they become nobody mid-conversation — which
// is what "it knew me, then it didn't" looks like from the outside.
func TestVoiceKeepsTheSpeakerAcrossARunOfShortReplies(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.start()

	// One utterance long enough to name, establishing who is talking.
	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	if call := h.turn(10 * time.Second); call.session != sessionKey {
		t.Fatalf("the first turn ran in %q", call.session)
	}
	h.waitQuiet()
	named := h.v.lastSpeakerName()
	if named == "" {
		t.Fatal("the first utterance named nobody")
	}

	// Now a run of short ones, each too brief to be read, spread over more
	// than one sticky window's worth of conversation.
	h.v.mu.Lock()
	h.v.lastSpeakerAt = time.Now().Add(-speakerStickyWindow + time.Second)
	h.v.mu.Unlock()
	for i := 0; i < 3; i++ {
		h.sayBriefly()
		h.turn(10 * time.Second)
		h.waitQuiet()
		if got := h.v.lastSpeakerName(); got != named {
			t.Fatalf("short reply %d lost the speaker: %q became %q", i+1, named, got)
		}
		h.v.mu.Lock()
		aged := time.Since(h.v.lastSpeakerAt)
		h.v.mu.Unlock()
		if aged > time.Second {
			t.Errorf("short reply %d did not renew the window; it is already %s old", i+1, aged)
		}
	}
}

// Both voice tools are offered to the model, so both need a name, a
// description that says when to reach for them, and a schema the model can
// fill: a tool the registry accepts but the model cannot call is dead prompt
// weight.
func TestVoiceToolsDeclareUsableSchemas(t *testing.T) {
	h := newVoiceHarness(t, nil)
	for _, tool := range []interface {
		Name() string
		Description() string
		Parameters() map[string]any
	}{
		&speakers.Tool{Store: h.v.speakers},
		&roomTool{voice: h.v},
	} {
		name := tool.Name()
		if name == "" {
			t.Fatal("a tool with no name")
		}
		if len(tool.Description()) < 40 {
			t.Errorf("%s: description is too thin to act on: %q", name, tool.Description())
		}
		schema := tool.Parameters()
		if schema["type"] != "object" {
			t.Errorf("%s: schema type = %v", name, schema["type"])
		}
		props, ok := schema["properties"].(map[string]any)
		if !ok || len(props) == 0 {
			t.Fatalf("%s: no properties in %v", name, schema)
		}
		action, ok := props["action"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no action property", name)
		}
		if action["description"] == "" || action["enum"] == nil {
			t.Errorf("%s: action = %v, want the choices spelled out", name, action)
		}
		for key, raw := range props {
			spec, ok := raw.(map[string]any)
			if !ok || spec["type"] == "" || spec["description"] == "" {
				t.Errorf("%s: %s = %v, want a type and a description", name, key, raw)
			}
		}
	}
	if got := (&speakers.Tool{Store: h.v.speakers}).Name(); got != "voice_speakers" {
		t.Errorf("speakers tool = %q", got)
	}
	if got := (&roomTool{voice: h.v}).Name(); got != "room" {
		t.Errorf("room tool = %q", got)
	}
}

// The channel's capability declarations are what the gateway binds it by:
// the language the synthesized voice speaks, and that its replies come back
// through Send, which is what folds a spoken question into a busy turn
// instead of queuing it behind one.
func TestVoiceDeclaresItsCapabilities(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Language = "es" })
	if got := h.v.Language(); got != "es" {
		t.Errorf("Language = %q, want the configured one", got)
	}
	var _ channel.Steerable = h.v
	h.v.AcceptsSteering() // the marker itself does nothing
	var _ channel.Localized = h.v
	if h.v.MaxMessageLength() != 0 {
		t.Error("speech has no message length to cap")
	}
}

// A reply starts sounding on its first sentence: that sentence is rendered
// alone, and the rest is requested while it plays rather than after.
func TestVoiceSpeaksTheFirstSentenceWhileTheRestRenders(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.reply = "Claro que sí, ahora mismo lo veo. La respuesta es que mañana llueve por la tarde. Llevá paraguas."
	h.mu.Unlock()
	piece := playbackRate * 2
	h.setReplyPCM(make([]byte, piece)) // a second of audio per piece, paced in real time
	h.start()
	h.say()
	h.turn(10 * time.Second)

	// The second request leaves as the first piece arrives, before it is
	// cleaned and handed to the player, so whether the player has started
	// yet is a race; what the speakers had heard of the first piece is not.
	waitUntil(t, func() bool { return len(h.synthesized()) >= 2 })
	if heard := len(h.speaker.heard()); heard >= piece {
		t.Errorf("the second piece was requested only after the first had been heard out (%d of %d bytes)", heard, piece)
	}
	want := []string{
		"Claro que sí, ahora mismo lo veo.",
		"La respuesta es que mañana llueve por la tarde. Llevá paraguas.",
	}
	if got := h.synthesized(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("synthesized = %q, want %q", got, want)
	}
	waitUntil(t, func() bool { return len(h.speaker.heard()) >= 2*playbackRate*2 })
}

// A fan that starts up is speech to the detector for as long as it runs.
// The transcriber finding nobody in the recording is what teaches the
// detector the room's new level, so the fan stops opening segments.
func TestVoiceLearnsTheRoomFromASoundNobodySpokeIn(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setTranscript("")
	h.start()
	floorOf := func() float64 { return math.Float64frombits(h.v.micFloor.Load()) }

	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(1000), 12*1000/frameMs)...) // twelve seconds of fan
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	waitUntil(t, func() bool {
		h.api.mu.Lock()
		defer h.api.mu.Unlock()
		return len(h.api.forms) > 0
	})
	// The fan keeps running; the floor rises to meet it once the verdict
	// reaches the detector, and settles on the fan's own level.
	waitUntil(t, func() bool {
		h.mic.feed(toneFrame(1000))
		floor := floorOf()
		return floor > 800 && floor < 1200
	})
	h.noTurn(200 * time.Millisecond)
}

// A pair of speakers has no typing indicator. A turn that spends a minute in
// tools without saying anything is indistinguishable from a crash, so the
// channel fills the silence itself rather than trusting the model to.
func TestVoiceFillsALongTurnsSilence(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.block = true // the runner never answers: the whole turn is silence
	h.mu.Unlock()
	h.v.holdGrace = 20 * time.Millisecond
	h.v.holdEvery = 20 * time.Millisecond
	h.start()

	h.say()
	h.turn(10 * time.Second)

	waitUntil(t, func() bool { return h.spoke(holdingLine(0, "")) })
	// A turn that keeps running is told about more than once, and in
	// different words: the same sentence every twenty seconds is a metronome.
	waitUntil(t, func() bool { return h.spoke(holdingLine(1, "")) })
}

// The filler is for the wait, not for the answer: once the turn has replied
// there is nothing left to apologise for.
func TestVoiceStopsFillingOnceTheTurnAnswers(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.v.holdGrace = 20 * time.Millisecond
	h.v.holdEvery = 20 * time.Millisecond
	h.start()

	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.spoke("as you wish") })

	said := len(h.synthesized())
	time.Sleep(200 * time.Millisecond) // many intervals' worth of quiet
	if grown := len(h.synthesized()) - said; grown != 0 {
		t.Errorf("the channel said %d more things after the answer", grown)
	}
}

// A turn that says what it is about to do owes the user nothing else for a
// while: the filler exists to cover silence, and there is none.
func TestVoiceHoldingClockRestartsWhenTheTurnSpeaks(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.v.holdGrace = 50 * time.Millisecond
	h.v.holdEvery = time.Hour
	h.start()

	held := h.v.hold(context.Background())
	defer held.stop()
	held.mark()

	time.Sleep(300 * time.Millisecond) // six graces
	if h.spoke(holdingLine(0, "")) {
		t.Error("the channel filled a silence the turn had already broken")
	}
}

func TestHoldingLineLocalization(t *testing.T) {
	if holdingLine(0, "es") != "Dame un momento." || holdingLine(0, "en") != "Give me a moment." {
		t.Error("holdingLine localization")
	}
	if holdingLine(3, "en") != holdingLine(0, "en") {
		t.Error("holdingLine should cycle through its lines")
	}
}

// A turn that answers with nothing — an utterance folded into a turn already
// running — used to return the moment its runner did, and this function's own
// cancellation followed it out and cut whatever note was still on the
// speakers mid-word. Nothing else was going to speak; the line had only to be
// allowed to finish.
func TestVoiceLetsANoteFinishWhenTheTurnSaysNothing(t *testing.T) {
	const note = "dejame ver eso"
	h := newVoiceHarness(t, nil)
	// Long enough that a cut is a short run rather than a rounding error.
	h.setReplyPCM(clip(64000))
	h.v.BindTurnRunner(func(_ context.Context, _, _, _, _ string, notice func(string)) (string, error) {
		notice(note)
		return "", nil // steered into a live turn: this one has nothing to say
	})
	h.start()

	h.say()
	waitUntil(t, func() bool { return h.spoke(note) })
	waitUntil(t, func() bool { return len(h.speaker.heard()) >= 64000 })
}

// fakeSound stands in for the media player: it says whether music is on and
// counts who is holding it down.
type fakeSound struct {
	on    atomic.Bool
	mu    sync.Mutex
	holds int
	peak  int
	calls []bool
}

func (s *fakeSound) Sounding() bool { return s.on.Load() }

// Volume is 80 held, 20 ducked.
func (s *fakeSound) Volume() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holds > 0 {
		return 20
	}
	return 80
}

func (s *fakeSound) Duck(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, on)
	if on {
		s.holds++
		if s.holds > s.peak {
			s.peak = s.holds
		}
	} else {
		s.holds--
	}
}

func (s *fakeSound) held() (holds, peak int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holds, s.peak
}

// Music on the speakers is a record and a person in one recording: the
// utterance still becomes a turn, but nobody is named or enrolled out of it,
// the room does not fill up on the vocals, and the music is held down while
// the person talks.
func TestVoiceDoesNotReadPeopleOutOfMusic(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.enableRoom(time.Hour)
	sound := &fakeSound{}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.setVoices(speakers.Reading{Seconds: 4, Embedding: []float64{1, 0, 0}}, speakers.Reading{Seconds: 3, Embedding: []float64{0, 1, 0}})
	h.say()
	call := h.turn(10 * time.Second)
	if call.session != sessionKey || call.audience != "" {
		t.Errorf("the turn ran as %+v; music must not fill the room", call)
	}
	if got := h.embedded(); len(got) != 0 {
		t.Errorf("audio with music in it was embedded: %v", got)
	}
	if h.v.speakers.HasProfiles() {
		t.Error("a profile was enrolled out of a recording with music in it")
	}
	if st := h.v.room.snapshot(time.Now()); st.Shared {
		t.Errorf("the vocals filled the room: %+v", st)
	}
	waitUntil(t, func() bool { holds, _ := sound.held(); return holds == 0 })
	if _, peak := sound.held(); peak == 0 {
		t.Error("the music was never held down while the user talked")
	}
}

// musicFeed plays music into the fake microphone at a loudness that follows
// the fake player's volume, so ducking it is heard; voice, when set, is a
// person talking over it. It runs a frame ahead of the capture loop.
func musicFeed(t *testing.T, h *voiceHarness, sound *fakeSound, music int16, voice *atomic.Int32, frames int) {
	t.Helper()
	for i := 0; i < frames; i++ {
		for len(h.mic.frames) > 1 {
			time.Sleep(time.Millisecond)
		}
		level := int32(music) * int32(sound.Volume()) / 80
		h.mic.feed(toneFrame(int16(level + voice.Load())))
	}
}

// Loud music used to open the microphone, get ducked for the person it was
// taken for, and then either close too short to keep and come straight back
// (moderately loud: a duck every couple of seconds) or stay open to the
// thirty-second cap because even a quarter of it cleared the bar (very loud:
// the song held down). Now the first opening is caught by the duck itself —
// the sound fell with the music — and the music is held as background, so it
// is ducked once and not again, while somebody talking over it is still heard.
func TestVoiceLoudMusicDoesNotDuckItself(t *testing.T) {
	for _, music := range []int16{2000, 4000} {
		t.Run(strconv.Itoa(int(music)), func(t *testing.T) {
			h := newVoiceHarness(t, nil)
			sound := &fakeSound{}
			h.v.BindSound(sound)
			h.start()
			h.mic.feed(repeat(silenceFrame(), 20)...)
			sound.on.Store(true)

			var voice atomic.Int32
			musicFeed(t, h, sound, music, &voice, 900) // 27 s of it
			h.noTurn(500 * time.Millisecond)
			sound.mu.Lock()
			calls := append([]bool(nil), sound.calls...)
			sound.mu.Unlock()
			if len(calls) != 2 || !calls[0] || calls[1] {
				t.Errorf("duck calls = %v, want one duck and its release", calls)
			}

			h.setTranscript("factor stop the music")
			voice.Store(6000)
			musicFeed(t, h, sound, music, &voice, 60)
			voice.Store(0)
			musicFeed(t, h, sound, music, &voice, 90)
			if call := h.turn(10 * time.Second); !contains(call.content, "stop the music") {
				t.Errorf("the turn carried %q", call.content)
			}
		})
	}
}

// The music comes down for the answer and back up after it.
func TestVoiceDucksTheMusicWhileItSpeaks(t *testing.T) {
	h := newVoiceHarness(t, nil)
	sound := &fakeSound{}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.setReplyPCM(clip(48000))
	h.start()

	if err := h.v.Send(context.Background(), bus.OutboundMessage{Content: "a spoken note"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return len(h.speaker.heard()) > 0 })
	waitUntil(t, func() bool { holds, _ := sound.held(); return holds == 0 })
	if _, peak := sound.held(); peak != 1 {
		t.Errorf("held %d deep while speaking, want exactly one hold", peak)
	}
}

// A sentence the gate turns away while music plays may well be the lyrics:
// answering it with the chime would chime at every chorus.
func TestVoiceDoesNotChimeAtTheLyrics(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) {
		c.Activation = activationWakeWord
		c.WakeWord = "factor"
	})
	sound := &fakeSound{}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.setTranscript("we will we will rock you")
	h.start()

	h.say()
	h.noTurn(2 * time.Second)
	if heard := h.speaker.heard(); len(heard) != 0 {
		t.Errorf("the lyrics were chimed at: %d bytes on the speakers", len(heard))
	}
}

// The words the room tool checks survive the transcriber's punctuation and
// the model's casing, but not a paraphrase.
func TestSaidRecentlyMatchesWordsNotPunctuation(t *testing.T) {
	v := &Voice{}
	v.noteUtterance("¡Factor! Ya estamos solos, se fue Roxana.")
	for quote, want := range map[string]bool{
		"ya estamos solos":         true,
		"YA ESTAMOS SOLOS":         true,
		"se fue roxana":            true,
		"estamos solos se fue":     true,
		"estamos solas":            false,
		"solos ya":                 false,
		"":                         false,
		"Ya estamos solos, se fue": true,
	} {
		if got := v.saidRecently(quote); got != want {
			t.Errorf("saidRecently(%q) = %v, want %v", quote, got, want)
		}
	}
	for i := 0; i < recentKeep+2; i++ {
		v.noteUtterance(fmt.Sprintf("line %d", i))
	}
	if v.saidRecently("ya estamos solos") {
		t.Error("an utterance older than the last few was still quotable")
	}
	if len(v.recent) != recentKeep {
		t.Errorf("kept %d utterances, want %d", len(v.recent), recentKeep)
	}
}

// What reaches the speakers is the cleaned voice: a quiet synthesis comes
// out at speaking level, and clear_voice=false hands the synthesis through
// as it came.
func TestSpeakClearsTheVoiceUnlessTurnedOff(t *testing.T) {
	quiet := make([]byte, 2*playbackRate/2)
	for i := 0; i < len(quiet)/2; i++ {
		v := int16(800 * math.Sin(2*math.Pi*440*float64(i)/playbackRate))
		binary.LittleEndian.PutUint16(quiet[2*i:], uint16(v))
	}
	for _, clear := range []bool{true, false} {
		h := newVoiceHarness(t, func(c *Config) { c.ClearVoice = &clear })
		h.setReplyPCM(quiet)
		h.start()
		if err := h.v.Send(context.Background(), bus.OutboundMessage{Content: "a spoken note"}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, func() bool { return len(h.speaker.heard()) >= len(quiet) })
		heard := 20 * math.Log10(rms(h.speaker.heard()[:len(quiet)])/32768)
		in := 20 * math.Log10(rms(quiet)/32768)
		if clear && heard < in+6 {
			t.Errorf("clear_voice on: the speakers got %.1f dBFS for a %.1f dBFS synthesis", heard, in)
		}
		if !clear && math.Abs(heard-in) > 0.1 {
			t.Errorf("clear_voice off: the synthesis was changed from %.1f to %.1f dBFS", in, heard)
		}
	}
}

func TestGateTreatsASubtitleCreditAsNoise(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.Activation = "always"
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dec := v.gateNow("Gracias por ver el video.", false); dec.accept || !dec.noise {
		t.Errorf("a subtitle credit was not judged noise: %+v", dec)
	}
	// An empty transcript is the same finding by a different route: the
	// transcriber heard no person either way.
	if dec := v.gateNow("   ", false); dec.accept || !dec.noise {
		t.Errorf("an empty transcript was not judged noise: %+v", dec)
	}
	if dec := v.gateNow("Gracias, Factor.", false); !dec.accept || dec.noise {
		t.Errorf("a real sentence was judged noise: %+v", dec)
	}
}
