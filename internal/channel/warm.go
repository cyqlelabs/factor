package channel

import (
	"context"
	"sync"
	"time"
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

// Warmer holds the hook a Warming connector was bound to and when it last ran.
type Warmer struct {
	mu   sync.Mutex
	fn   func(context.Context)
	last time.Time
}

// Bind sets the hook.
func (w *Warmer) Bind(fn func(context.Context)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fn = fn
}

// Warm opens the model's connections for a question on its way, unless they
// were opened recently. It never waits.
func (w *Warmer) Warm(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fn == nil || time.Since(w.last) < warmEvery {
		return
	}
	w.last = time.Now()
	fn := w.fn
	go func() {
		ctx, cancel := context.WithTimeout(ctx, warmTimeout)
		defer cancel()
		fn(ctx)
	}()
}
