// Package doortest is a Factor with its door open and a real rendezvous to reach it
// through, for the tests of what comes in by it.
package doortest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections"
	"github.com/cyqlelabs/factor/internal/rendezvous"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Turn is one request, answered by a test in place of the agent loop.
type Turn func(ctx context.Context, rt agent.RemoteTurn) (string, error)

// Door is the Factor.
type Door struct {
	*connections.Service
	Rendezvous string

	t    *testing.T
	mu   sync.Mutex
	turn Turn
}

// ProcessRemote implements swarm.Turns.
func (d *Door) ProcessRemote(ctx context.Context, rt agent.RemoteTurn) (string, error) {
	d.mu.Lock()
	turn := d.turn
	d.mu.Unlock()
	return turn(ctx, rt)
}

// AudienceAt implements swarm.Turns.
func (d *Door) AudienceAt(string, string) string { return "" }

// Answer has turn answer the requests from here on.
func (d *Door) Answer(turn Turn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.turn = turn
}

// New opens a door for a Factor called name. A page is served beside the rendezvous,
// at the same address.
func New(t *testing.T, name string, page ...http.Handler) *Door {
	t.Helper()
	srv, err := rendezvous.New(rendezvous.Config{Data: filepath.Join(t.TempDir(), "store"), Create: true, WorkBits: 4,
		RateBytes: 1 << 30, BurstBytes: 1 << 30, PerIPMinute: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/", srv.Handler())
	for _, h := range page {
		mux.Handle("/", h)
	}
	hs := httptest.NewServer(mux)
	t.Cleanup(func() {
		hs.Close()
		srv.Close()
	})
	return At(t, name, "ws"+strings.TrimPrefix(hs.URL, "http"))
}

// At opens a door at a rendezvous that is already there.
func At(t *testing.T, name, rendezvous string) *Door {
	t.Helper()
	d := &Door{t: t, Rendezvous: rendezvous}
	d.Answer(func(_ context.Context, rt agent.RemoteTurn) (string, error) { return "you said " + rt.Content, nil })
	svc, err := connections.New(config.ConnectionsConfig{Enabled: true, MaxDays: 30, DailyUSD: 1, Redact: true, Direct: true}, t.TempDir(),
		connections.Options{Name: name, Version: "test", Rendezvous: rendezvous, Bus: bus.New(),
			Record:     swarm.Recorder{Log: activity.Open(t.TempDir(), 30), Turns: d},
			Registered: func(string) bool { return true },
			Guard:      tools.NewPathGuard(t.TempDir(), true, false, nil),
			Agreements: tools.NewAgreements(),
			Tell:       func(string) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	svc.Start()
	d.Service = svc
	return d
}

// Asked is an agent at the door, and the number its user has to type.
type Asked struct {
	Name, Number string
	// Let types the number, or a wrong one.
	Let chan bool
}

// Code makes a code. Whoever enters it turns up on the channel.
func (d *Door) Code() (string, <-chan Asked) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, asked := "", make(chan Asked, 1)
	if err := d.Invite(ctx, connections.Invitation{
		Deliver: func(c string) error { code = c; return nil },
		Ask: func(ctx context.Context, name, number string) (bool, error) {
			a := Asked{Name: name, Number: number, Let: make(chan bool, 1)}
			asked <- a
			select {
			case right := <-a.Let:
				return right, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		},
		Report: func(string, error) {},
	}); err != nil {
		d.t.Fatal(err)
	}
	return code, asked
}

// Remove has the user disconnect an agent.
func (d *Door) Remove(name string) {
	d.t.Helper()
	ctx := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "telegram", ChatID: "1", Trigger: "user"})
	if res := d.Tool().Execute(ctx, map[string]any{"action": "remove", "agent": name}); res.IsError {
		d.t.Fatal(res.ForLLM)
	}
}

// OnNetwork skips a machine with no network at all: a direct path never uses loopback.
func OnNetwork(t *testing.T) {
	t.Helper()
	o, err := peer.OfferPath(t.Context(), "")
	if errors.Is(err, peer.ErrNoPath) {
		t.Skip("this build keeps to the relay")
	}
	if err != nil {
		t.Fatal(err)
	}
	o.Close()
	all, _ := net.InterfaceAddrs()
	for _, a := range all {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			return
		}
	}
	t.Skip("this machine is on no network")
}
