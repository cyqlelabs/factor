package peer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoPath is two agents that found no way to each other but the relay.
var ErrNoPath = errors.New("no direct path opened")

// Tunnel is how this agent and the others reach each other: mutual TLS 1.3
// with each side's key pinned, and HTTP/2 inside, over whatever path there
// is — a stream relayed through the rendezvous, or a direct connection when
// one exists. A2A rides it as https://<agent-id>.swarm/.
//
// Both halves use the HTTP/2 the standard library already carries: the
// client negotiates it over the TLS connections it dials, and the server
// takes it from connections handed to it already wrapped in TLS.
type Tunnel struct {
	id     *Identity
	link   *Link
	member func(string) bool
	client atomic.Pointer[http.Client]
	server *http.Server
	ln     *chanListener

	// direct dials a member without the relay, when it can; nil or an error
	// means the relay.
	direct func(ctx context.Context, peer string) (net.Conn, error)

	limits Limits

	mu      sync.Mutex
	served  int // connections so far, which numbers them
	inbound map[string]map[net.Conn]int
	// unproven are the connections that have not finished their handshake, by where
	// they say they come from.
	unproven map[net.Conn]string
}

// How many connections may be unproven at once, from one place and from all. Whoever
// opens one has shown nothing yet, and each costs memory until it is given up on.
const (
	maxUnproven    = 8
	maxUnprovenAll = 64
)

// Limits are what each agent may take of a tunnel it comes in by.
type Limits struct {
	// Life ends every connection after that long, so whoever is behind it has to
	// prove its key again to go on.
	Life time.Duration
	// Conns is how many one agent may have open. One more closes its oldest, since
	// a phone that lost its network leaves connections behind.
	Conns int
	// Spend is told of the bytes an agent moves, either way, and ends the
	// connection by reporting false.
	Spend func(peer string, n int) bool
}

// keepalive is how often an idle tunnel is pinged: often enough to keep a
// recently used path warm and to find a dead one before a request does.
const keepalive = 15 * time.Second

// NewTunnel serves handler to the members link brings in, and reaches them
// through it. With no handler it reaches them and answers nobody.
func NewTunnel(id *Identity, link *Link, member func(string) bool, handler http.Handler) *Tunnel {
	t := &Tunnel{id: id, link: link, member: member, ln: newChanListener(id.ID),
		inbound: map[string]map[net.Conn]int{}, unproven: map[net.Conn]string{}}
	t.client.Store(t.newClient())
	t.server = &http.Server{Handler: handler, HTTP2: pinged(), ReadHeaderTimeout: 30 * time.Second,
		ConnState: t.track, ConnContext: nearby, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}
	if handler == nil {
		return t
	}
	if link != nil {
		link.OnAccept(t.Accept)
	}
	go func() { _ = t.server.Serve(t.ln) }()
	return t
}

func pinged() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: keepalive, PingTimeout: 10 * time.Second}
}

func (t *Tunnel) newClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return t.dialTLS(ctx, addr)
		},
		ForceAttemptHTTP2: true,
		HTTP2:             pinged(),
		IdleConnTimeout:   10 * time.Minute,
	}}
}

// SetDirect installs a way to reach members without the relay.
func (t *Tunnel) SetDirect(dial func(ctx context.Context, peer string) (net.Conn, error)) {
	t.direct = dial
}

// SetLimits applies l to the connections that come in from here on. Without it
// there are none.
func (t *Tunnel) SetLimits(l Limits) { t.limits = l }

// Close stops serving.
func (t *Tunnel) Close() {
	_ = t.server.Close()
	t.CloseIdle()
}

// HTTPClient implements Transport.
func (t *Tunnel) HTTPClient(peer string) (*http.Client, string, error) {
	if !t.member(peer) {
		return nil, "", fmt.Errorf("agent %s is not a member of this swarm", peer)
	}
	return t.client.Load(), "https://" + peer + HostSuffix + "/", nil
}

func (t *Tunnel) dialTLS(ctx context.Context, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	peer, ok := strings.CutSuffix(host, HostSuffix)
	if !ok || !t.member(peer) {
		return nil, fmt.Errorf("%s is not a member of this swarm", host)
	}
	// A direct path is tried only where one already answered, so a call to
	// a member never waits on a route that may not exist. One that has stopped
	// answering since leaves the relay.
	if t.direct != nil {
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if raw, err := t.direct(dctx, peer); err == nil {
			if conn, err := t.secure(dctx, raw, peer); err == nil {
				return conn, nil
			}
		}
	}
	if t.link == nil {
		return nil, ErrOffline
	}
	raw, err := t.link.Dial(ctx, peer)
	if err != nil {
		return nil, err
	}
	return t.secure(ctx, raw, peer)
}

// secure proves both ends of raw to each other, or closes it.
func (t *Tunnel) secure(ctx context.Context, raw net.Conn, peer string) (net.Conn, error) {
	conn := tls.Client(raw, t.id.ClientTLS(peer))
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// Serve takes connections from a listener — the direct path on a local
// network — until it closes.
func (t *Tunnel) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		from, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		t.Accept(conn, from)
	}
}

// CloseIdle drops idle connections, so the next request dials afresh and
// takes the best path there is by then.
func (t *Tunnel) CloseIdle() { t.client.Load().CloseIdleConnections() }

// Renew moves the requests from here on to a new connection, once try went through on it.
// The one in use until then is left to the requests on it.
func (t *Tunnel) Renew(try func(*http.Client) error) error {
	hc := t.newClient()
	if err := try(hc); err != nil {
		hc.CloseIdleConnections()
		return err
	}
	t.client.Swap(hc).CloseIdleConnections()
	return nil
}

// Accept serves one inbound connection from any path: pinned TLS first, then
// HTTP/2 until it ends. A key the roster does not list fails the handshake.
func (t *Tunnel) Accept(raw net.Conn, from string) {
	if t.limits.Life > 0 {
		conn := raw
		raw = &metered{Conn: conn, spend: t.limits.Spend, end: time.AfterFunc(t.limits.Life, func() { _ = conn.Close() })}
	}
	conn := tls.Server(raw, t.id.ServerTLS(t.member))
	t.mu.Lock()
	same := 0
	for _, other := range t.unproven {
		if other == from {
			same++
		}
	}
	full := same >= maxUnproven || len(t.unproven) >= maxUnprovenAll
	if !full {
		t.unproven[conn] = from
	}
	t.mu.Unlock()
	if full || !t.ln.push(conn) {
		t.proven(conn)
		_ = raw.Close()
	}
}

type nearKey struct{}

// Near reports whether a request came from an agent on this one's own network, which is
// what the rendezvous says of whoever it relays.
func Near(ctx context.Context) bool { return ctx.Value(nearKey{}) != nil }

func nearby(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		raw := tc.NetConn()
		if m, ok := raw.(*metered); ok {
			raw = m.Conn
		}
		if st, ok := raw.(*stream); ok && st.near {
			return context.WithValue(ctx, nearKey{}, true)
		}
	}
	return ctx
}

func (t *Tunnel) proven(c net.Conn) {
	t.mu.Lock()
	delete(t.unproven, c)
	t.mu.Unlock()
}

// metered is a connection with a date to end at, and its traffic counted once it
// is known whose it is.
type metered struct {
	net.Conn
	end   *time.Timer
	spend func(peer string, n int) bool
	peer  atomic.Pointer[string]
}

func (m *metered) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	return n, m.count(n, err)
}

func (m *metered) Write(p []byte) (int, error) {
	n, err := m.Conn.Write(p)
	return n, m.count(n, err)
}

func (m *metered) count(n int, err error) error {
	if peer := m.peer.Load(); peer != nil && m.spend != nil && !m.spend(*peer, n) {
		_ = m.Close()
		return errors.New("this agent has used its data for today")
	}
	return err
}

func (m *metered) Close() error {
	m.end.Stop()
	return m.Conn.Close()
}

// track keeps the open connections by the member they came from, so a
// removal can close them.
func (t *Tunnel) track(c net.Conn, state http.ConnState) {
	tc, ok := c.(*tls.Conn)
	if !ok {
		return
	}
	if state != http.StateNew {
		t.proven(c)
	}
	switch state {
	case http.StateActive:
		peer, ok := PeerID(tc.ConnectionState())
		if !ok {
			return
		}
		if m, ok := tc.NetConn().(*metered); ok {
			m.peer.Store(&peer)
		}
		t.mu.Lock()
		if t.inbound[peer] == nil {
			t.inbound[peer] = map[net.Conn]int{}
		}
		conns := t.inbound[peer]
		if conns[c] == 0 {
			t.served++
			conns[c] = t.served
		}
		oldest := c
		for other, n := range conns {
			if n < conns[oldest] {
				oldest = other
			}
		}
		crowded := t.limits.Conns > 0 && len(conns) > t.limits.Conns
		if crowded {
			delete(conns, oldest)
		}
		t.mu.Unlock()
		if crowded {
			_ = oldest.Close()
		}
	case http.StateClosed, http.StateHijacked:
		t.mu.Lock()
		for _, conns := range t.inbound {
			delete(conns, c)
		}
		t.mu.Unlock()
	}
}

// Drop closes every connection from peer, which a removal calls for: a
// member taken off the roster loses what it already had open.
func (t *Tunnel) Drop(peer string) {
	t.mu.Lock()
	conns := t.inbound[peer]
	delete(t.inbound, peer)
	t.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
	t.CloseIdle()
}

// chanListener is a net.Listener fed by hand: relayed streams and direct
// connections alike, each wrapped in the server's pinned TLS.
type chanListener struct {
	addr  swarmAddr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newChanListener(self string) *chanListener {
	return &chanListener{addr: swarmAddr(self), conns: make(chan net.Conn, 16), done: make(chan struct{})}
}

// push hands a connection over, and reports whether it was taken.
func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
	case <-time.After(10 * time.Second):
		slog.Warn("swarm: an inbound connection waited too long to be served")
	}
	return false
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }
