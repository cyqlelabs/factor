package app

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/cyqlelabs/factor/internal/provider"
)

// warmProvider counts the warm-ups it is asked for.
type warmProvider struct {
	name  string
	warms atomic.Int32
}

func (p *warmProvider) Chat(context.Context, *provider.Request) (*provider.Response, error) {
	return &provider.Response{Content: "ok"}, nil
}
func (p *warmProvider) Model() string            { return "m" }
func (p *warmProvider) Name() string             { return p.name }
func (p *warmProvider) Warm(ctx context.Context) { p.warms.Add(1) }

// Warm reaches the conversation's chain and the light one, and an App with
// no light chain warms what it has.
func TestWarmOpensEveryChainATurnUses(t *testing.T) {
	main, light := &warmProvider{name: "main"}, &warmProvider{name: "light"}
	a := &App{
		Chain: provider.NewChain([]provider.Provider{main}, 0, 0),
		light: provider.NewChain([]provider.Provider{light}, 0, 0),
	}
	a.Warm(context.Background())
	if main.warms.Load() != 1 || light.warms.Load() != 1 {
		t.Errorf("warms: main %d, light %d", main.warms.Load(), light.warms.Load())
	}
	a.light = nil
	a.Warm(context.Background())
	if main.warms.Load() != 2 {
		t.Errorf("main warmed %d times, want 2", main.warms.Load())
	}
}
