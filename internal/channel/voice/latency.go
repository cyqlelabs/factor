package voice

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// turnClock times one spoken turn against the moment the user stopped being
// listened to: the close of the utterance that asked it.
//
// "It took a while to answer" has three different causes here and they want
// three different fixes. The transcript can be slow (stt_ms on the voice
// heard line), the model can be slow to say anything (reply_ms, and a turn
// that streams sounds well before it), or the speech can be slow to render its
// first piece. The one number that says what the user lived through is the
// gap between closing their sentence and hearing something back,
// whichever line that turned out to be — the room's announcement, a note before
// a tool call, the holding line, the first sentence of a streamed answer or the
// answer itself — so that is what this measures, and it is measured where the
// sound is handed to the speakers rather than inferred from any of them.
type turnClock struct {
	// asked is when the utterance closed: silence_ms after the user's last
	// word, since that is how long the segmenter waits to be sure.
	asked time.Time
	// first is when the turn first put sound on the speakers, in Unix
	// nanoseconds, or 0. Every speaking path of the turn races to set it.
	first atomic.Int64
	// replied is when the model's answer was complete.
	replied time.Time
}

// newTurnClock starts a clock for a turn asked at asked, or now if the caller
// does not know.
func newTurnClock(asked time.Time) *turnClock {
	if asked.IsZero() {
		asked = time.Now()
	}
	return &turnClock{asked: asked}
}

type clockKey struct{}

// withClock carries the turn's clock to everything that speaks for it.
func withClock(ctx context.Context, c *turnClock) context.Context {
	return context.WithValue(ctx, clockKey{}, c)
}

// soundStarted notes that ctx's turn has just put sound on the speakers. Only
// the first call counts.
func soundStarted(ctx context.Context) {
	if c, _ := ctx.Value(clockKey{}).(*turnClock); c != nil {
		c.first.CompareAndSwap(0, time.Now().UnixNano())
	}
}

// Turn outcomes, as the voice answered line and /health name them.
const (
	outcomeSpoken   = "spoken"   // the answer was spoken once it was complete
	outcomeStreamed = "streamed" // the answer was spoken while it was written
	outcomeFailed   = "failed"   // the turn failed and said so
	outcomeSilent   = "silent"   // the turn had nothing to say
	outcomeCut      = "cut"      // barged in on, or re-asked for a room that filled up
)

// turnLatency is one finished turn's clock, in milliseconds from the close of
// the utterance. FirstAudioMs is -1 when nothing was heard.
type turnLatency struct {
	Outcome      string `json:"outcome"`
	FirstAudioMs int64  `json:"first_audio_ms"`
	ReplyMs      int64  `json:"reply_ms"`
	TurnMs       int64  `json:"turn_ms"`
}

// reading is the clock as it stands at ended.
func (c *turnClock) reading(outcome string, ended time.Time) turnLatency {
	l := turnLatency{Outcome: outcome, FirstAudioMs: -1, TurnMs: ended.Sub(c.asked).Milliseconds()}
	if first := c.first.Load(); first != 0 {
		l.FirstAudioMs = time.Unix(0, first).Sub(c.asked).Milliseconds()
	}
	if !c.replied.IsZero() {
		l.ReplyMs = c.replied.Sub(c.asked).Milliseconds()
	}
	return l
}

// noteAnswered logs a finished turn's clock and keeps it for /health.
func (v *Voice) noteAnswered(c *turnClock, outcome string) {
	l := c.reading(outcome, time.Now())
	v.lastTurn.Store(&l)
	fields := []any{"outcome", l.Outcome, "reply_ms", l.ReplyMs, "turn_ms", l.TurnMs}
	if l.FirstAudioMs >= 0 {
		fields = append(fields, "first_audio_ms", l.FirstAudioMs)
	}
	slog.Info("voice answered", fields...)
}

// lastLatency is the newest finished turn's clock, or nil before the first.
func (v *Voice) lastLatency() *turnLatency { return v.lastTurn.Load() }
