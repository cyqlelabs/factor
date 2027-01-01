package peer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTunnel(t *testing.T) {
	_, la, lb, a, b := linked(t)
	only := func(id string) func(string) bool { return func(peer string) bool { return peer == id } }
	// One side serves, for a tenth of a second a connection, and the other only
	// asks: that is a door and an agent at it.
	conns := make(chan string, 8)
	door := NewTunnel(a, la, only(b.ID), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := PeerID(*r.TLS)
		conns <- r.RemoteAddr
		_, _ = io.WriteString(w, "hello "+id)
	}))
	defer door.Close()
	door.SetLimits(Limits{Life: 100 * time.Millisecond})
	agent := NewTunnel(b, lb, only(a.ID), nil)
	defer agent.Close()
	ask := func() (string, error) {
		hc, base, err := agent.HTTPClient(a.ID)
		if err != nil {
			return "", err
		}
		resp, err := hc.Get(base)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	dials := 0
	agent.SetDirect(func(ctx context.Context, peer string) (net.Conn, error) {
		dials++
		return nil, ErrOffline
	})
	for range 2 {
		if said, err := ask(); err != nil || said != "hello "+b.ID {
			t.Fatalf("heard %q, %v", said, err)
		}
	}
	if dials != 1 {
		t.Errorf("two requests in a row took %d connections", dials)
	}
	time.Sleep(200 * time.Millisecond)
	if said, err := ask(); err != nil || said != "hello "+b.ID {
		t.Fatalf("after the connection ended: %q, %v", said, err)
	}
	if dials != 2 {
		t.Errorf("a connection past its life was used again (%d dials)", dials)
	}

	// Nobody is answered by the side that only asks.
	hc, base, err := door.HTTPClient(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := hc.Get(base); err == nil {
		_ = resp.Body.Close()
		t.Error("an agent at a door answered a request")
	}
	if _, _, err := agent.HTTPClient(b.ID); err == nil {
		t.Error("reached a key that was not pinned")
	}
}

// An agent at a door has so many connections and so much data, and what it had
// open ends when it is dropped.
func TestTunnelLimits(t *testing.T) {
	a, _ := NewIdentity()
	b, _ := NewIdentity()
	only := func(id string) func(string) bool { return func(peer string) bool { return peer == id } }
	var mu sync.Mutex
	moved, allowance := map[string]int{}, 1<<20
	door := NewTunnel(a, nil, only(b.ID), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer door.Close()
	door.SetLimits(Limits{Life: time.Minute, Conns: 2, Spend: func(peer string, n int) bool {
		mu.Lock()
		defer mu.Unlock()
		moved[peer] += n
		return moved[peer] < allowance
	}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = door.Serve(ln) }()

	client := func() (*Tunnel, *atomic.Int32) {
		c, dials := NewTunnel(b, nil, only(a.ID), nil), &atomic.Int32{}
		t.Cleanup(c.Close)
		c.SetDirect(func(ctx context.Context, _ string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		})
		return c, dials
	}
	send := func(c *Tunnel, text string) error {
		hc, base, err := c.HTTPClient(a.ID)
		if err != nil {
			return err
		}
		resp, err := hc.Post(base, "text/plain", strings.NewReader(text))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err == nil && string(got) != text {
			err = errors.New("another answer")
		}
		return err
	}
	// A client that has not heard yet that its connection is gone fails on it once.
	again := func(c *Tunnel) (err error) {
		for range 100 {
			if err = send(c, "hi"); err == nil {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return err
	}
	first, dials := client()
	second, _ := client()
	third, _ := client()
	for _, c := range []*Tunnel{first, second, third} {
		if err := send(c, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	if err := again(first); err != nil || dials.Load() != 2 {
		t.Errorf("the oldest of three connections was kept: %v, %d dials", err, dials.Load())
	}
	door.Drop(b.ID)
	if err := again(first); err != nil || dials.Load() != 3 {
		t.Errorf("a connection outlived its agent: %v, %d dials", err, dials.Load())
	}
	if err := send(first, strings.Repeat("x", allowance)); err == nil {
		t.Error("the data allowance did not hold")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(moved) != 1 || moved[b.ID] < allowance {
		t.Errorf("counted %v", moved)
	}
}
