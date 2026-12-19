package voice

import (
	"context"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

// The model's connection is opened while the user is still talking.
//
// A spoken question is seconds old before it can be asked: the sentence
// itself, the pause that closes it, the transcript. A request sent over a
// connection that went idle in the meantime pays a DNS lookup and a TLS
// handshake on top of all that — a few hundred milliseconds to a cloud
// provider, more on a slow link, all of it before the first token. The
// microphone knows a sentence has begun long before it knows what it says, so
// that is when the connection is opened, and the request finds it ready.
//
// It is a HEAD request carrying no key, so it says nothing to the provider
// but that this address is about to call it. warmEvery keeps it to one per
// stretch of conversation: a connection opened for one sentence is still
// pooled for the next.
const (
	warmEvery   = 45 * time.Second
	warmTimeout = 5 * time.Second
)

var _ channel.Warming = (*Voice)(nil)

// warmer is the bound warm-up hook and when it last ran.
type warmer struct {
	mu   sync.Mutex
	fn   func(context.Context)
	last time.Time
}

// BindWarmup implements channel.Warming.
func (v *Voice) BindWarmup(warm func(context.Context)) {
	v.warming.mu.Lock()
	v.warming.fn = warm
	v.warming.mu.Unlock()
}

// warmup opens the model's connections for a sentence that has just begun,
// unless they were opened recently. It never waits.
func (v *Voice) warmup(ctx context.Context) {
	w := &v.warming
	w.mu.Lock()
	fn := w.fn
	due := fn != nil && time.Since(w.last) >= warmEvery
	if due {
		w.last = time.Now()
	}
	w.mu.Unlock()
	if !due {
		return
	}
	v.spawn(func() {
		ctx, cancel := context.WithTimeout(ctx, warmTimeout)
		defer cancel()
		fn(ctx)
	})
}
