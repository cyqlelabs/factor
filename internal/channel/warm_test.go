package channel

import (
	"context"
	"testing"
	"time"
)

func TestWarmerRunsOncePerStretchOfConversation(t *testing.T) {
	var w Warmer
	w.Warm(context.Background()) // unbound: nothing to do

	ran := make(chan bool, 4)
	w.Bind(func(ctx context.Context) {
		_, bounded := ctx.Deadline()
		ran <- bounded
	})
	w.Warm(context.Background())
	w.Warm(context.Background())
	if bounded := <-ran; !bounded {
		t.Error("a warm-up with no deadline")
	}
	// Once the pooled connection may have gone, the next sentence warms it
	// again.
	w.mu.Lock()
	w.last = time.Now().Add(-warmEvery)
	w.mu.Unlock()
	w.Warm(context.Background())
	<-ran
	if len(ran) != 0 {
		t.Error("warmed twice in one stretch of conversation")
	}
}
