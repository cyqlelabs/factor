package voice

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// A sentence beginning opens the model's connections before it can be
// transcribed, once per stretch of conversation rather than once a sentence.
func TestVoiceWarmsTheModelAsASentenceBegins(t *testing.T) {
	h := newVoiceHarness(t, nil)
	var warms atomic.Int32
	h.v.BindWarmup(func(ctx context.Context) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("a warm-up with no deadline")
		}
		warms.Add(1)
	})
	h.start()
	h.mic.feed(repeat(silenceFrame(), 20)...)
	h.mic.feed(repeat(toneFrame(8000), 10)...)
	// The sentence is still being spoken: no transcript, no turn, but the
	// connection is already on its way.
	waitUntil(t, func() bool { return warms.Load() == 1 })
	h.mic.feed(repeat(toneFrame(8000), 50)...)
	h.mic.feed(repeat(silenceFrame(), silenceEndFrames)...)
	h.turn(10 * time.Second)
	h.waitQuiet()

	h.say()
	h.turn(10 * time.Second)
	if n := warms.Load(); n != 1 {
		t.Errorf("warmed %d times in one stretch of conversation, want once", n)
	}

	// Once the pooled connection may have gone, the next sentence warms it
	// again.
	h.v.warming.mu.Lock()
	h.v.warming.last = time.Now().Add(-warmEvery)
	h.v.warming.mu.Unlock()
	h.waitQuiet()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return warms.Load() == 2 })
}
