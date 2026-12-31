package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

func TestTurnClockReading(t *testing.T) {
	asked := time.Now().Add(-time.Second)
	c := newTurnClock(asked)
	if got := c.reading(outcomeSilent, asked.Add(300*time.Millisecond)); got.FirstAudioMs != -1 || got.ReplyMs != 0 || got.TurnMs != 300 {
		t.Errorf("a turn that said nothing read %+v", got)
	}
	c.replied = asked.Add(400 * time.Millisecond)
	c.first.Store(asked.Add(250 * time.Millisecond).UnixNano())
	got := c.reading(outcomeSpoken, asked.Add(2*time.Second))
	if got != (turnLatency{Outcome: outcomeSpoken, FirstAudioMs: 250, ReplyMs: 400, TurnMs: 2000}) {
		t.Errorf("reading = %+v", got)
	}

	// Zero means the caller did not know: the clock starts now.
	if c := newTurnClock(time.Time{}); time.Since(c.asked) > time.Second {
		t.Errorf("asked = %v", c.asked)
	}
}

func TestSoundStartedKeepsTheFirst(t *testing.T) {
	soundStarted(context.Background()) // no clock: nothing to note, no panic
	c := newTurnClock(time.Now())
	ctx := withClock(context.Background(), c)
	soundStarted(ctx)
	first := c.first.Load()
	if first == 0 {
		t.Fatal("the first sound was not noted")
	}
	time.Sleep(2 * time.Millisecond)
	soundStarted(ctx)
	if c.first.Load() != first {
		t.Error("a later sound moved the first")
	}
}

// lastTurnHealth reads the control endpoint's clock of the newest turn.
func lastTurnHealth(t *testing.T, port int) *turnLatency {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		LastTurn *turnLatency `json:"last_turn"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.LastTurn
}

// A spoken turn is timed from the close of the utterance that asked it to the
// first sound it made, and the reading is on the health endpoint.
func TestVoiceTimesTheTurnFromTheCloseOfTheUtterance(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.start()
	if got := lastTurnHealth(t, h.v.cfg.ControlPort); got != nil {
		t.Fatalf("a clock before any turn: %+v", got)
	}
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.v.lastLatency() != nil })
	got := lastTurnHealth(t, h.v.cfg.ControlPort)
	if got == nil || got.Outcome != outcomeSpoken {
		t.Fatalf("last_turn = %+v", got)
	}
	if got.FirstAudioMs < 0 || got.FirstAudioMs > got.TurnMs || got.ReplyMs > got.TurnMs {
		t.Errorf("an impossible clock: %+v", got)
	}
}

func TestVoiceTimesEachWayATurnEnds(t *testing.T) {
	cases := []struct {
		name   string
		script func(h *voiceHarness)
		want   string
		heard  bool
	}{
		{"streamed", func(h *voiceHarness) {
			h.streamingRunner(func(s channel.Speech) (string, error) {
				s.Say("All done.")
				s.Delivered()
				return "All done.", nil
			})
		}, outcomeStreamed, true},
		{"failed", func(h *voiceHarness) {
			h.mu.Lock()
			h.err = errors.New("the model is down")
			h.mu.Unlock()
		}, outcomeFailed, true},
		{"silent", func(h *voiceHarness) {
			h.mu.Lock()
			h.reply = "  "
			h.mu.Unlock()
		}, outcomeSilent, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newVoiceHarness(t, nil)
			tc.script(h)
			h.start()
			h.say()
			h.turn(10 * time.Second)
			waitUntil(t, func() bool { return h.v.lastLatency() != nil })
			got := h.v.lastLatency()
			if got.Outcome != tc.want || (got.FirstAudioMs >= 0) != tc.heard {
				t.Errorf("clock = %+v, want outcome %s heard=%v", got, tc.want, tc.heard)
			}
		})
	}
}

// A turn barged in on is timed as cut.
func TestVoiceTimesABargedTurnAsCut(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.mu.Lock()
	h.block = true
	h.mu.Unlock()
	h.start()
	h.say()
	first := h.turn(10 * time.Second)
	time.Sleep(2 * time.Millisecond) // the reply is timed in whole ones
	h.setTranscript("never mind that")
	h.say()
	h.turn(10 * time.Second)
	<-first.ctx.Done()
	waitUntil(t, func() bool {
		l := h.v.lastLatency()
		return l != nil && l.Outcome == outcomeCut && l.ReplyMs > 0
	})
}

// BenchmarkVoiceFirstAudio measures the channel's own share of the time to
// first sound: utterance closed, transcribed, gated, run, and its first
// sentence rendered and handed to the speakers, with an instant speech server
// and a model that answers at once. Whatever it reports is latency Factor
// adds on top of the transcriber, the model and the voice, so a change that
// moves it moved the pipeline rather than a dependency.
//
//	go test ./internal/channel/voice -run '^$' -bench FirstAudio
func BenchmarkVoiceFirstAudio(b *testing.B) {
	h := newVoiceHarness(b, nil)
	h.streamingRunner(func(s channel.Speech) (string, error) {
		s.Say("Sure. ")
		s.Say("Here it is.")
		s.Delivered()
		return "Sure. Here it is.", nil
	})
	h.start()
	var total int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		before := h.v.lastLatency()
		h.say()
		h.turn(10 * time.Second)
		waitUntil(b, func() bool { l := h.v.lastLatency(); return l != nil && l != before })
		total += h.v.lastLatency().FirstAudioMs
		b.StopTimer()
		h.waitQuiet()
		b.StartTimer()
	}
	b.ReportMetric(float64(total)/float64(b.N), "first-audio-ms")
}
