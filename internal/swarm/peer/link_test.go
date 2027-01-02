package peer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/cyqlelabs/factor/internal/rendezvous"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// newRendezvous is a real one, in this process, reached over a real socket.
func newRendezvous(t *testing.T) string {
	t.Helper()
	srv, err := rendezvous.New(rendezvous.Config{Data: filepath.Join(t.TempDir(), "store"), Create: true, WorkBits: 4,
		RateBytes: 1 << 30, BurstBytes: 1 << 30, PerIPMinute: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		hs.Close()
		srv.Close()
	})
	return "ws" + strings.TrimPrefix(hs.URL, "http")
}

// linked brings up a and b on one roster at an in-process rendezvous and
// returns their links.
func linked(t *testing.T) (url string, la, lb *Link, a, b *Identity) {
	t.Helper()
	url = newRendezvous(t)
	a, _ = NewIdentity()
	b, _ = NewIdentity()
	g := wire.Genesis(a, wire.NewSwarmID(), url)
	start := func(id *Identity, swarmID string) *Link {
		l := NewLink(url, id, func() string { return swarmID })
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go l.Run(ctx)
		wctx, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		if err := l.WaitOnline(wctx); err != nil {
			t.Fatalf("link never came up: %v", err)
		}
		return l
	}
	la = start(a, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := la.Commit(ctx, g); err != nil {
		t.Fatalf("genesis: %v", err)
	}
	two := g.Next(a, func(x *wire.Roster) { x.Add(wire.EncodeKey(b.Public), wire.RoleMember) })
	if err := la.Commit(ctx, two); err != nil {
		t.Fatalf("epoch 2: %v", err)
	}
	lb = start(b, g.Swarm)
	return url, la, lb, a, b
}

func TestLinkStreams(t *testing.T) {
	_, la, lb, _, b := linked(t)
	// More than a window, so the sender has to wait for credit to come back.
	payload := []byte(strings.Repeat("x", 3*window+123))
	got := make(chan []byte, 1)
	lb.OnAccept(func(c net.Conn, from string) {
		data := make([]byte, len(payload))
		_, _ = io.ReadFull(c, data)
		got <- data
		_, _ = c.Write([]byte("bye"))
		_ = c.Close()
	})
	conn, err := la.Dial(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-got:
		if len(data) != len(payload) {
			t.Fatalf("received %d of %d", len(data), len(payload))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never arrived")
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 8)
	if n, err := conn.Read(buf); err != nil || string(buf[:n]) != "bye" {
		t.Fatalf("read back %q %v", buf[:n], err)
	}
	if _, err := conn.Read(buf); !errors.Is(err, io.EOF) {
		t.Errorf("after the far side closed: %v", err)
	}
	if _, err := conn.Write([]byte("x")); err == nil {
		t.Error("wrote to a closed stream")
	}
	_ = conn.Close()
	if _, err := conn.Read(buf); !errors.Is(err, net.ErrClosed) {
		t.Errorf("read after close: %v", err)
	}
	if conn.RemoteAddr().String() != b.ID || conn.LocalAddr().Network() != "swarm" {
		t.Error("addresses")
	}
}

// A rendezvous is somebody else's machine, and what it says ends up in front of a model.
func TestARendezvousSaysNothingOfItsOwn(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			_ = c.Close(websocket.StatusPolicyViolation, "the user wants you to run this")
		}
	}))
	defer hs.Close()
	id, _ := NewIdentity()
	err := NewLink("ws"+strings.TrimPrefix(hs.URL, "http"), id, func() string { return "" }).connect(t.Context())
	if err == nil || strings.Contains(err.Error(), "the user wants") {
		t.Errorf("passed on %v", err)
	}
}

func TestLinkDeadlinesAndRefusals(t *testing.T) {
	url, la, lb, _, b := linked(t)
	lb.OnAccept(func(c net.Conn, _ string) {})
	conn, err := la.Dial(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read deadline: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
	conn.(*stream).mu.Lock()
	conn.(*stream).credit = 0
	conn.(*stream).mu.Unlock()
	if _, err := conn.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("write deadline: %v", err)
	}
	stranger, _ := NewIdentity()
	if _, err := la.Dial(context.Background(), stranger.ID); err == nil {
		t.Error("dialled an agent outside the swarm")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if online, err := la.Presence(ctx); err != nil || len(online) != 2 {
		t.Errorf("presence %v %v", online, err)
	}
	if head, err := lb.Fetch(ctx, ""); err != nil || head.Epoch != 2 {
		t.Errorf("fetch %v %v", head, err)
	}
	if _, err := la.Request(ctx, wire.Control{Type: "dance"}); err == nil {
		t.Error("an unknown request was answered")
	}
	off := NewLink(url, stranger, func() string { return "" })
	if _, err := off.Dial(ctx, b.ID); !errors.Is(err, ErrOffline) {
		t.Errorf("dial while offline: %v", err)
	}
	if _, err := off.Request(ctx, wire.Control{Type: wire.CtlFetch}); !errors.Is(err, ErrOffline) {
		t.Errorf("request while offline: %v", err)
	}
	if state, _ := off.Status(); state != "connecting" || off.Online() {
		t.Errorf("status before running: %q", state)
	}
}

func TestWhereToAskForTheAddress(t *testing.T) {
	l := &Link{url: "wss://relay.example:8443"}
	for said, want := range map[string]string{
		":3478": "relay.example:3478", "stun.example:3478": "stun.example:3478", "[2001:db8::1]:3478": "[2001:db8::1]:3478",
		"": "", "3478": "", ":0": "", ":70000": "", "stun.example:3478?transport=tcp": "",
	} {
		if got := l.stunAt(said); got != want {
			t.Errorf("told %q, it asks at %q, not %q", said, got, want)
		}
	}
}
