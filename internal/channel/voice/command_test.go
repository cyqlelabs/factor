package voice

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

// controlledSound is a fakeSound the channel can also operate.
type controlledSound struct {
	fakeSound
	cmu     sync.Mutex
	paused  bool
	level   int
	ops     []string
	nextErr error
}

var _ channel.SoundControl = (*controlledSound)(nil)

func (s *controlledSound) record(op string) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.ops = append(s.ops, op)
}

func (s *controlledSound) done() []string {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return append([]string(nil), s.ops...)
}

func (s *controlledSound) Pause(context.Context) error {
	s.record("pause")
	s.on.Store(false)
	s.cmu.Lock()
	s.paused = true
	s.cmu.Unlock()
	return nil
}

func (s *controlledSound) Resume(context.Context) error {
	s.record("resume")
	s.on.Store(true)
	s.cmu.Lock()
	s.paused = false
	s.cmu.Unlock()
	return nil
}

func (s *controlledSound) Next(context.Context) error {
	s.record("next")
	return s.nextErr
}

func (s *controlledSound) Stop(context.Context) error {
	s.record("stop")
	s.on.Store(false)
	return nil
}

func (s *controlledSound) SetVolume(_ context.Context, level int) error {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.ops = append(s.ops, "volume")
	s.level = level
	return nil
}

func (s *controlledSound) Level() int {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return s.level
}

func (s *controlledSound) Paused() bool {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return s.paused
}

func TestParseInstant(t *testing.T) {
	cases := map[string]instant{
		"Stop.":                           cmdHush,
		"¡Cállate!":                       cmdHush,
		"Ok, stop please":                 cmdHush,
		"Por favor, basta ya.":            cmdHush,
		"Pause the music.":                cmdPause,
		"Pausa la música":                 cmdPause,
		"Sigue":                           cmdResume,
		"Next song":                       cmdNext,
		"La siguiente, porfa":             cmdNext,
		"Para la música.":                 cmdStopMusic,
		"Louder!":                         cmdLouder,
		"Más fuerte":                      cmdLouder,
		"Baja el volumen":                 cmdQuieter,
		"Stop the timer at five":          cmdNone,
		"What's next week?":               cmdNone,
		"Play something by Radiohead":     cmdNone,
		"":                                cmdNone,
		"para qué sirve esto":             cmdNone,
		"Next, tell me about the weather": cmdNone,
	}
	for text, want := range cases {
		if got := parseInstant(text); got != want {
			t.Errorf("parseInstant(%q) = %v, want %v", text, instantNames[got], instantNames[want])
		}
	}
}

func TestInstantCommandsOnlyWhereTheyMeanSomething(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	if got := h.v.instantFor("next"); got != cmdNone {
		t.Errorf("with no player bound, next = %v", instantNames[got])
	}
	sound := &controlledSound{level: 50}
	h.v.BindSound(sound)
	for text, want := range map[string]instant{
		"stop": cmdNone, "next": cmdNone, "resume": cmdNone, "louder": cmdNone, "stop the music": cmdNone,
	} {
		if got := h.v.instantFor(text); got != want {
			t.Errorf("silent room, %q = %v", text, instantNames[got])
		}
	}
	sound.on.Store(true)
	for text, want := range map[string]instant{
		"stop": cmdStopMusic, "next": cmdNext, "resume": cmdNone, "pause": cmdPause, "quieter": cmdQuieter,
	} {
		if got := h.v.instantFor(text); got != want {
			t.Errorf("music on, %q = %v, want %v", text, instantNames[got], instantNames[want])
		}
	}
	sound.on.Store(false)
	sound.cmu.Lock()
	sound.paused = true
	sound.cmu.Unlock()
	if got := h.v.instantFor("sigue"); got != cmdResume {
		t.Errorf("music paused, sigue = %v", instantNames[got])
	}
	if got := h.v.instantFor("para la música"); got != cmdStopMusic {
		t.Errorf("music paused, stopping it = %v", instantNames[got])
	}
	h.v.mu.Lock()
	h.v.turnCancel = func() {}
	h.v.mu.Unlock()
	if got := h.v.instantFor("stop"); got != cmdHush {
		t.Errorf("a turn running, stop = %v", instantNames[got])
	}
}

func TestVoicePausesTheMusicWithoutAskingTheModel(t *testing.T) {
	h := newVoiceHarness(t, nil)
	sound := &controlledSound{level: 50}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.setTranscript("Pause the music, please.")
	h.start()
	h.say()
	waitUntil(t, func() bool { return len(sound.done()) > 0 })
	h.noTurn(500 * time.Millisecond)
	if ops := sound.done(); len(ops) != 1 || ops[0] != "pause" {
		t.Errorf("ops = %q", ops)
	}
}

func TestVoiceTurnsTheMusicUpAndDown(t *testing.T) {
	h := newVoiceHarness(t, nil)
	sound := &controlledSound{level: 95}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.start()
	h.v.runInstant(context.Background(), cmdLouder, func() { t.Error("fell back") })
	waitUntil(t, func() bool { return sound.Level() == 100 })
	_ = sound.SetVolume(context.Background(), 10)
	h.v.runInstant(context.Background(), cmdQuieter, func() { t.Error("fell back") })
	waitUntil(t, func() bool { return sound.Level() == 0 })
}

func TestVoiceHandsAFailedCommandToTheModel(t *testing.T) {
	h := newVoiceHarness(t, nil)
	sound := &controlledSound{level: 50, nextErr: errors.New("nothing is queued")}
	sound.on.Store(true)
	h.v.BindSound(sound)
	h.setTranscript("Next song.")
	h.start()
	h.say()
	call := h.turn(10 * time.Second)
	if call.content != "Next song." {
		t.Errorf("the turn was asked %q", call.content)
	}
}

func TestVoiceStopsATurnWithoutAskingTheModel(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.block = true
	h.mu.Unlock()
	h.start()
	h.say()
	first := h.turn(10 * time.Second)

	h.setTranscript("Stop.")
	h.say()
	select {
	case <-first.ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the running turn was not cancelled")
	}
	h.noTurn(500 * time.Millisecond)
}

func TestVoiceCommandWithNothingToActOnIsARequest(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setTranscript("Next.")
	h.start()
	h.say()
	if call := h.turn(10 * time.Second); call.content != "Next." {
		t.Errorf("the turn was asked %q", call.content)
	}
}

// "Factor, stop" over a reply is the case the barge-in rules exist for: it
// stops the reply on the spot, with no turn asked to say "okay".
func TestVoiceBargedStopSilencesTheReplyWithoutATurn(t *testing.T) {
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
	time.Sleep(1100 * time.Millisecond)

	h.setTranscript("and the weather tomorrow will be Factor stop talking")
	h.mic.feed(repeat(toneFrame(16000), 12)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	waitUntil(t, func() bool { return !h.v.player.busy() })
	h.noTurn(time.Second)
}
