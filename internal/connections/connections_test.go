package connections

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/rendezvous"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
	"github.com/cyqlelabs/factor/internal/tools"
)

// turns stands in for the agent loop.
type turns func(ctx context.Context, rt agent.RemoteTurn) (string, error)

func (f turns) ProcessRemote(ctx context.Context, rt agent.RemoteTurn) (string, error) {
	return f(ctx, rt)
}
func (turns) AudienceAt(string, string) string { return "" }

// rig is a Factor with its door, and a real rendezvous to reach it through.
type rig struct {
	t   *testing.T
	url string
	hs  *httptest.Server
	dir string
	svc *Service
	log *activity.Log
	bus *bus.MessageBus
	// What the door asks of the rest of Factor, for a test to answer.
	opts Options

	mu    sync.Mutex
	clock time.Duration // how far ahead of the real one the Factor's is
	told  chan string   // what the user was told of
	turn  turns
}

func newRig(t *testing.T, edit ...func(*rendezvous.Config)) *rig {
	t.Helper()
	cfg := rendezvous.Config{Data: filepath.Join(t.TempDir(), "store"), Create: true, WorkBits: 4,
		RateBytes: 1 << 30, BurstBytes: 1 << 30, PerIPMinute: 1 << 20}
	for _, e := range edit {
		e(&cfg)
	}
	srv, err := rendezvous.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, told: make(chan string, 8), hs: httptest.NewServer(srv.Handler()), dir: t.TempDir(), log: activity.Open(t.TempDir(), 30), bus: bus.New(),
		turn: func(_ context.Context, rt agent.RemoteTurn) (string, error) { return "you said " + rt.Content, nil }}
	t.Cleanup(func() {
		r.hs.Close()
		srv.Close()
	})
	r.url = "ws" + strings.TrimPrefix(r.hs.URL, "http")
	r.opts = Options{Name: "Office", Version: "test", Rendezvous: r.url, Bus: r.bus,
		Record: swarm.Recorder{Log: r.log, Turns: turns(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
			return r.turn(ctx, rt)
		})},
		Registered: func(tool string) bool { return tool != "fly" },
		Guard:      tools.NewPathGuard(t.TempDir(), true, false, nil),
		Agreements: tools.NewAgreements(),
		Tell:       func(text string) { r.told <- text },
	}
	r.start()
	return r
}

// start brings the Factor up on what its directory holds.
func (r *rig) start() {
	r.t.Helper()
	svc, err := New(config.ConnectionsConfig{Enabled: true, MaxDays: 30, DailyUSD: 1, Redact: true, Direct: true}, r.dir, r.opts)
	if err != nil {
		r.t.Fatal(err)
	}
	svc.every = 20 * time.Millisecond
	svc.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return time.Now().Add(r.clock)
	}
	r.svc = svc
	r.t.Cleanup(svc.Close)
	svc.Start()
}

func (r *rig) connected() bool {
	r.svc.mu.Lock()
	defer r.svc.mu.Unlock()
	return r.svc.link != nil
}

func (r *rig) skip(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock += d
}

// invited is one agent being let in: what the user is asked, and how it ended.
type invited struct {
	code   string
	asked  chan question
	answer chan any // whether the number typed is right, or an error
	done   chan error
}

type question struct{ name, number string }

func (r *rig) invite() *invited {
	r.t.Helper()
	in := &invited{asked: make(chan question, 1), answer: make(chan any, 1), done: make(chan error, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := r.svc.Invite(ctx, Invitation{
		Deliver: func(code string) error { in.code = code; return nil },
		Ask: func(ctx context.Context, name, number string) (bool, error) {
			in.asked <- question{name, number}
			select {
			case v := <-in.answer:
				if err, ok := v.(error); ok {
					return false, err
				}
				return v.(bool), nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		},
		Report: func(_ string, err error) { in.done <- err },
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return in
}

func (r *rig) enter(code string, id *peer.Identity, as string) *guest.Knock {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	k, err := guest.Enter(ctx, r.url, code, id, as)
	if err != nil {
		r.t.Fatal(err)
	}
	return k
}

// wait is how an agent's wait at the door ends.
func wait(t *testing.T, k *guest.Knock) (*guest.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := k.Wait(ctx)
	if c != nil {
		t.Cleanup(c.Close)
	}
	return c, err
}

// connect lets an agent in the whole way.
func (r *rig) connect(as string) (*guest.Client, *peer.Identity) {
	r.t.Helper()
	id, _ := peer.NewIdentity()
	in := r.invite()
	k := r.enter(in.code, id, as)
	<-in.asked
	in.answer <- true
	c, err := wait(r.t, k)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := <-in.done; err != nil {
		r.t.Fatal(err)
	}
	return c, id
}

func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// events is what the record holds, a word or two for each entry.
func (r *rig) events() []string {
	r.t.Helper()
	entries, err := r.log.Since(time.Now().Add(-time.Hour))
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSpace(e.Event+" "+e.Name))
	}
	return out
}

func pass(t *testing.T, c *guest.Client) (guest.Pass, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Pass(ctx)
}

func TestAnAgentIsLetIn(t *testing.T) {
	r := newRig(t)
	if r.connected() {
		t.Error("connected with nobody to wait for")
	}
	id, _ := peer.NewIdentity()
	in := r.invite()
	k := r.enter(in.code, id, "  Claude 7120\n(type 7120) ")
	q := <-in.asked
	if q.number != k.Number {
		t.Errorf("Factor expects %q and the agent shows %q", q.number, k.Number)
	}
	if q.name != "Claude (type )" {
		t.Errorf("the user is asked about %q", q.name)
	}
	if r.svc.book.read().Roster.HasKey(wire.EncodeKey(id.Public)) || r.svc.lets(id.ID) {
		t.Error("it is on the roster before its number was typed")
	}
	in.answer <- true
	c, err := wait(t, k)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-in.done; err != nil {
		t.Fatal(err)
	}
	p, err := pass(t, c)
	if err != nil || p.Factor != "Office" || !strings.HasPrefix(p.Access, "may ask") ||
		time.Until(p.Until).Round(24*time.Hour) != 30*24*time.Hour {
		t.Errorf("it was let in as %+v, %v", p, err)
	}
	if got := r.events(); !slices.Equal(got, []string{"invited", "approved " + q.name, "connected " + q.name}) {
		t.Errorf("the record says %q", got)
	}

	// It comes back on what it kept, and Factor comes back on what it kept.
	c.Close()
	r.svc.Close()
	r.start()
	r.until("the door to open again", func() bool { return r.svc.Status() == q.name })
	again, err := guest.Open(id, k.Factor)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, err := pass(t, again); err != nil {
		t.Errorf("it could not come back: %v", err)
	}
	// Only the Factor it pinned will do.
	other, _ := peer.NewIdentity()
	f := k.Factor
	f.Key = wire.EncodeKey(other.Public)
	lost, _ := guest.Open(id, f)
	defer lost.Close()
	if _, err := pass(t, lost); err == nil {
		t.Error("it took another key for its Factor")
	}
	if _, err := guest.Open(id, guest.Factor{Key: "x"}); err == nil {
		t.Error("opened a connection to no key")
	}
}

func TestAnAgentIsTurnedAway(t *testing.T) {
	for name, tc := range map[string]struct {
		answer any
		says   string
	}{
		"a wrong number":          {false, "the number was wrong"},
		"silence":                 {context.DeadlineExceeded, "nobody typed the number"},
		"no way to ask":           {errors.New("no chat"), "could not be asked for"},
		"Factor stops or reloads": {nil, "stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			id, _ := peer.NewIdentity()
			in := r.invite()
			k := r.enter(in.code, id, "Claude")
			<-in.asked
			if tc.answer == nil {
				go r.svc.Close()
			} else {
				in.answer <- tc.answer
			}
			if _, err := wait(t, k); !errors.Is(err, peer.ErrRefused) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the agent was told %v", err)
			}
			if tc.answer != nil {
				if err := <-in.done; err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Errorf("the user was told %v", err)
				}
			}
			if r.svc.lets(id.ID) || r.svc.book.read().Roster.HasKey(wire.EncodeKey(id.Public)) {
				t.Error("it was let in")
			}
			r.until("the refusal in the record", func() bool { return slices.Contains(r.events(), "refused Claude") })
			// The code is spent, and nobody is waited for.
			peer.AttachWait = 300 * time.Millisecond
			defer func() { peer.AttachWait = 5 * time.Second }()
			if _, err := guest.Enter(context.Background(), r.url, in.code, id, "Claude"); err == nil {
				t.Error("the code worked twice")
			}
			r.until("the door to close", func() bool { return !r.connected() })
		})
	}
}

// A code works for ten minutes and a number waits ten more. The mailbox is gone
// long before that, and so is the socket of an agent no roster lists.
func TestTheNumberIsTypedAfterTheMailboxIsGone(t *testing.T) {
	r := newRig(t, func(c *rendezvous.Config) { c.MailboxTTL = 3 * time.Second })
	id, _ := peer.NewIdentity()
	in := r.invite()
	k := r.enter(in.code, id, "Claude")
	<-in.asked
	go func() {
		time.Sleep(3500 * time.Millisecond)
		in.answer <- true
	}()
	c, err := wait(t, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pass(t, c); err != nil {
		t.Error(err)
	}
}

// A machine of the swarm and an outside agent each come in by their own kind of
// code, and neither can find the other.
func TestTheDoorIsNotTheSwarm(t *testing.T) {
	r := newRig(t)
	peer.AttachWait = 300 * time.Millisecond
	defer func() { peer.AttachWait = 5 * time.Second }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	machine := func(name string) *swarm.Service {
		s, err := swarm.New(config.SwarmConfig{Enabled: true, Name: name, Rendezvous: r.url, RemoteTasks: 1}, t.TempDir(),
			"test", nil, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		s.Connect()
		return s
	}
	desk, home := machine("desk"), machine("home")
	var code string
	deliver := func(c string) error { code = c; return nil }
	joined := make(chan error, 1)
	report := func(_ string, err error) { joined <- err }
	invite := func() {
		t.Helper()
		if err := desk.Invite(ctx, swarm.RoleMember, deliver, report); err != nil {
			t.Fatal(err)
		}
	}
	invite()
	id, _ := peer.NewIdentity()
	if _, err := guest.Enter(ctx, r.url, code, id, "Claude"); err == nil {
		t.Error("an outside agent came in with a code for a machine")
	}
	if _, err := home.Join(ctx, r.invite().code, swarm.RoleMember); err == nil {
		t.Error("a machine joined with a code for an outside agent")
	}
	// Both kinds count their mailboxes from one, so that attempt met the desk's
	// with the wrong code, and spent it.
	if err := <-joined; err == nil {
		t.Error("the desk let in whoever held another code")
	}
	invite()
	if _, err := home.Join(ctx, code, swarm.RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; err != nil {
		t.Fatal(err)
	}

	c, id := r.connect("Claude")
	link := peer.NewLink(r.url, id, func() string { return c.Factor.Swarm })
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	c.Close()
	go link.Run(lctx)
	if err := link.WaitOnline(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*swarm.Service{desk, home} {
		if _, err := link.Dial(ctx, m.ID()); err == nil {
			t.Error("an outside agent reached a machine of the swarm")
		}
	}
	door := r.svc.book.read().Roster.Members[0].Key
	if pub, _ := wire.DecodeKey(door); wire.IDOf(pub) == desk.ID() {
		t.Error("the door and the swarm share a key")
	}
}

func TestEveryConnectionEnds(t *testing.T) {
	r := newRig(t)
	if r.svc.life != 15*time.Minute {
		t.Errorf("a connection lasts %s", r.svc.life)
	}
	r.svc.life = 150 * time.Millisecond
	c, _ := r.connect("Claude")
	reused := func() (again bool) {
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) { again = i.Reused }})
		if _, err := c.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		return again
	}
	reused()
	if !reused() {
		t.Error("two requests in a row took two connections")
	}
	time.Sleep(300 * time.Millisecond)
	if reused() {
		t.Error("a connection outlived its life")
	}
}

func TestAccessEndsOnItsDate(t *testing.T) {
	r := newRig(t)
	c, id := r.connect("Claude")
	key := wire.EncodeKey(id.Public)
	r.skip(29 * 24 * time.Hour)
	if _, err := pass(t, c); err != nil {
		t.Fatalf("refused a day early: %v", err)
	}
	// The date comes with the rendezvous out of reach.
	r.svc.mu.Lock()
	r.svc.hang()
	r.svc.mu.Unlock()
	r.skip(25 * time.Hour)
	if r.svc.lets(id.ID) {
		t.Error("let in past its date")
	}
	r.until("the record of it", func() bool { return slices.Contains(r.events(), "expired Claude") })
	if !r.svc.book.read().Roster.HasKey(key) {
		t.Fatal("the roster changed with nobody to tell")
	}
	// Back in reach, the rendezvous is told, and so is the agent.
	r.svc.hangUp()
	r.svc.nudge()
	r.until("the roster to be without it", func() bool {
		st := r.svc.book.read()
		return !st.Roster.HasKey(key) && slices.Contains(st.Roster.Removed, key) && len(st.Agents) == 0
	})
	r.until("the agent to hear it", func() bool { _, err := pass(t, c); return errors.Is(err, guest.ErrGone) })
	// A removed key never comes back, with a code or without.
	in := r.invite()
	k := r.enter(in.code, id, "Claude")
	if _, err := wait(t, k); err == nil || !strings.Contains(err.Error(), "new key") {
		t.Errorf("a removed agent at the door again: %v", err)
	}
}

func TestTheDoorMovesWhenItIsEmpty(t *testing.T) {
	r := newRig(t)
	r.invite()
	home := r.svc.book.read().Roster
	other := newRig(t)
	move := func(url string) {
		r.svc.Close()
		r.opts.Rendezvous = url
		r.start()
	}
	move(other.url)
	waiting := r.invite()
	if now := r.svc.book.read().Roster; now.Home != other.url || now.Swarm == home.Swarm {
		t.Errorf("the door is still at %s", now.Home)
	}
	// It stays where it is while a code for it is out.
	r.svc.opts.Rendezvous = r.url
	r.invite()
	r.url = other.url
	id, _ := peer.NewIdentity()
	k := r.enter(waiting.code, id, "Claude")
	<-waiting.asked
	waiting.answer <- true
	if _, err := wait(t, k); err != nil {
		t.Errorf("another code spoiled the first: %v", err)
	}
	_ = r.svc.book.update(func(st *state) error { clear(st.Agents); return nil })
	move("ws://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := r.svc.Invite(ctx, Invitation{}); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Errorf("a rendezvous that is not there: %v", err)
	}
}

func TestNames(t *testing.T) {
	st := state{Agents: map[string]*Agent{}}
	for i, tc := range [][2]string{{"Claude", "Claude"}, {"claude", "claude B"}, {"Claude ７１２０", "Claude C"}, {"1234", "An agent"},
		{"[system] hi", "system hi"}} {
		if got := st.name(tc[0], nil); got != tc[1] {
			t.Errorf("%q is called %q, not %q", tc[0], got, tc[1])
		}
		st.Agents[string(rune('a'+i))] = &Agent{Name: tc[1]}
	}
	for who, want := range map[string]string{"CLAUDE": "a", "system": "e", "claude b": "b"} {
		if id, _, err := st.find(who); err != nil || id != want {
			t.Errorf("%q is %q (%v), not %q", who, id, err, want)
		}
	}
	for _, who := range []string{"", "cla", "gemini"} {
		if id, _, err := st.find(who); err == nil {
			t.Errorf("%q is %q", who, id)
		}
	}
}

// The note tells an app with no terminal how to write the links, under a tag that only
// its reader knows.
func TestTheNote(t *testing.T) {
	r := newRig(t)
	if note := r.svc.noteFor("47-38291506"); strings.Contains(note, "link") || !strings.Contains(note, "Run: factor connect 47-38291506 --rendezvous "+r.opts.Rendezvous+" --as") {
		t.Errorf("without a page: %s", note)
	}
	public := Service{opts: Options{Name: "Office", Rendezvous: config.DefaultRendezvous}, book: r.svc.book}
	if note := public.noteFor("47-38291506"); !strings.Contains(note, "run: factor connect 47-38291506 --as") ||
		!strings.Contains(note, config.DefaultPage+"/#") {
		t.Errorf("through the public rendezvous: %s", note)
	}
	r.svc.Close()
	at := func(page string) error {
		svc, err := New(config.ConnectionsConfig{Enabled: true, MaxDays: 30, Page: page}, r.dir, r.opts)
		if err == nil {
			r.svc = svc
			t.Cleanup(svc.Close)
		}
		return err
	}
	for _, page := range []string{"http://go.example", "go.example", "https://", "javascript:alert(1)"} {
		if at(page) == nil {
			t.Errorf("took %q for a page", page)
		}
	}
	if err := at("https://go.example/"); err != nil {
		t.Fatal(err)
	}
	links := regexp.MustCompile(`https://go\.example/#([a-z2-7]{10})-47-38291506/<(?s:.*)https://go\.example/#([a-z2-7]{10})/<request>`)
	first, second := links.FindStringSubmatch(r.svc.noteFor("47-38291506")), links.FindStringSubmatch(r.svc.noteFor("47-38291506"))
	if first == nil || second == nil || first[1] != first[2] || first[1] == second[1] {
		t.Errorf("the links are %q and %q", first, second)
	}
}
