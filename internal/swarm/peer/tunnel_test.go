package peer

import (
	"context"
	"io"
	"net"
	"net/http"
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
	door.SetLife(100 * time.Millisecond)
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
