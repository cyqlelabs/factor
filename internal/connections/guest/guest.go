// Package guest is an outside agent's half of a connection to a Factor
// (docs/connect.md): it enters with a code, shows the number the user types, and
// from then on reaches that one Factor over A2A. The command and the web page are
// both built on it, so nothing of Factor's agent comes with it.
package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// AppID names the mailboxes the codes for outside agents use, which are not the
// ones codes for a new machine use: each kind of code is unknown to the other kind
// of pairing.
const AppID = "fctr.app/connect/pair/v1"

// Where a Factor answers what is not A2A.
const (
	PassPath  = "connections/v1/pass"
	LeavePath = "connections/v1/leave"
	SeenPath  = "connections/v1/seen"
)

// Factor is what an agent keeps of a Factor that let it in. Key is the pin: the
// Factor behind it is the only one this agent will talk to.
type Factor struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	Swarm      string `json:"swarm"`
	Rendezvous string `json:"rendezvous"`
}

// Pass is what an agent is let in as, and until when.
type Pass struct {
	Factor string    `json:"factor"`
	Name   string    `json:"name"`
	Access string    `json:"access"`
	Until  time.Time `json:"until"`
}

// Knock is an agent at the door with its code spent, waiting for the user to type
// Number into their Factor.
type Knock struct {
	Number string
	Factor Factor

	id      *peer.Identity
	pairing *peer.Pairing
}

// Enter enters a code under the name the agent goes by.
func Enter(ctx context.Context, rendezvous, code string, id *peer.Identity, as string) (*Knock, error) {
	p, err := peer.TakeCode(ctx, rendezvous, AppID, code)
	if err != nil {
		return nil, err
	}
	theirs, number, err := p.Meet(ctx, id, peer.Envelope{Name: as})
	if err != nil {
		return nil, err
	}
	return &Knock{Number: number, id: id, pairing: p,
		Factor: Factor{Key: theirs.Key, Name: theirs.Name, Swarm: theirs.Swarm, Rendezvous: theirs.Rendezvous}}, nil
}

// patience is how long a Factor can take to let an agent in: its user has ten
// minutes to type the number.
const patience = peer.CodeTTL + 30*time.Second

// Wait waits to be let in, and returns the agent's connection. Factor says so in
// the mailbox, which may be gone by the time the user types the number, and the
// rendezvous says so as well; neither is taken at its word. What counts is that
// the Factor whose key this agent pinned answers it.
func (k *Knock) Wait(ctx context.Context) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	c, err := Open(k.id, k.Factor)
	if err != nil {
		return nil, err
	}
	verdict := make(chan error, 1)
	go func() { verdict <- k.pairing.Verdict(ctx) }()
	var again <-chan time.Time
	for {
		select {
		case err := <-verdict:
			verdict = nil
			if errors.Is(err, peer.ErrRefused) {
				c.Close()
				return nil, err
			}
			if err != nil {
				continue
			}
		case <-c.let:
		case <-again:
		case <-ctx.Done():
			c.Close()
			return nil, errors.New("the Factor did not let this agent in in time")
		}
		if _, err := c.Pass(ctx); err == nil {
			k.pairing.Done()
			return c, nil
		}
		again = time.After(2 * time.Second)
	}
}

// Client is an agent's connection to the Factor that let it in.
type Client struct {
	Factor Factor

	peer   string // the Factor's id
	link   *peer.Link
	tunnel *peer.Tunnel
	stop   context.CancelFunc
	let    chan struct{}
	gone   chan struct{}

	mu    sync.Mutex
	fresh time.Time // since when the connections in use may date
}

// Open reaches a Factor this agent was let into before. It returns at once, and
// requests wait for the connection.
func Open(id *peer.Identity, f Factor) (*Client, error) {
	pin, err := wire.DecodeKey(f.Key)
	if err != nil {
		return nil, fmt.Errorf("the Factor's key: %w", err)
	}
	c := &Client{Factor: f, peer: wire.IDOf(pin), let: make(chan struct{}, 1), gone: make(chan struct{}, 1)}
	c.link = peer.NewLink(f.Rendezvous, id, func() string { return f.Swarm })
	c.link.OnLetIn(func() { signal(c.let) })
	c.link.OnNotice(func(n wire.Notice) {
		if n.Signer == f.Key && n.Swarm == f.Swarm {
			signal(c.gone)
		}
	})
	// It asks and never answers: no other agent gets anything out of it, whatever
	// a rendezvous lets through.
	c.tunnel = peer.NewTunnel(id, c.link, func(other string) bool { return other == c.peer }, nil)
	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	go c.link.Run(ctx)
	return c, nil
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Close hangs up. The Factor still knows the agent.
func (c *Client) Close() {
	c.stop()
	c.tunnel.Close()
}

// Done lets go of the code without waiting, for an agent that comes back later to
// see whether it was let in.
func (k *Knock) Done() { k.pairing.Done() }

// ErrAway is a Factor that is not connected, or one that has not let this agent in:
// the rendezvous does not tell a stranger which.
var ErrAway = errors.New("that Factor is not connected right now; its computer may be off or asleep")

// ErrGone is a Factor that no longer lets this agent in.
var ErrGone = errors.New("the Factor disconnected this agent; it takes a new code to come back")

// online waits for the rendezvous, unless it says this agent was removed.
func (c *Client) online(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	up := make(chan error, 1)
	go func() { up <- c.link.WaitOnline(ctx) }()
	select {
	case <-c.gone:
		signal(c.gone)
		return ErrGone
	case err := <-up:
		if err != nil {
			state, _ := c.link.Status()
			return fmt.Errorf("%w: %s", peer.ErrUnreachable, state)
		}
		return nil
	}
}

// Pass asks the Factor what this agent may do.
func (c *Client) Pass(ctx context.Context) (Pass, error) {
	var p Pass
	body, err := c.call(ctx, http.MethodGet, PassPath)
	if err == nil {
		err = json.Unmarshal(body, &p)
	}
	return p, err
}

// Leave gives the connection up: the Factor refuses this agent from then on.
func (c *Client) Leave(ctx context.Context) error {
	_, err := c.call(ctx, http.MethodPost, LeavePath)
	return err
}

func (c *Client) call(ctx context.Context, method, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	hc, base, err := c.reach(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 64<<10))
}

// freshFor is how long a connection is used for new requests. The Factor ends
// each at fifteen minutes, and a request on its way then is lost.
const freshFor = 10 * time.Minute

// reach is the way to the Factor, once the rendezvous is there.
func (c *Client) reach(ctx context.Context) (*http.Client, string, error) {
	if err := c.online(ctx); err != nil {
		return nil, "", err
	}
	c.mu.Lock()
	if time.Since(c.fresh) > freshFor {
		c.tunnel.CloseIdle()
		c.fresh = time.Now()
	}
	c.mu.Unlock()
	hc, base, err := c.tunnel.HTTPClient(c.peer)
	if err != nil {
		return nil, "", err
	}
	return &http.Client{Transport: plain{hc.Transport}}, base, nil
}

// plain turns a refusal into the sentence the Factor gives for it.
type plain struct{ http.RoundTripper }

func (p plain) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := p.RoundTripper.RoundTrip(req)
	if err != nil && strings.Contains(err.Error(), wire.NotOnline) {
		return nil, ErrAway
	}
	if err != nil || resp.StatusCode == http.StatusOK {
		return resp, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrGone
	}
	return nil, errors.New(strings.TrimSpace(string(body)))
}
