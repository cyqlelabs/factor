package rendezvous

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// bare is an agent's socket with nothing in between, so a test sees every byte
// the rendezvous sends it.
type bare struct {
	t    *testing.T
	id   *peer.Identity
	ws   *websocket.Conn
	mu   sync.Mutex
	got  []string
	dead chan struct{}
}

// before runs ahead of the hello that the rendezvous takes in the agent for.
func (r *rig) bare(t *testing.T, id *peer.Identity, swarm string, before ...func()) *bare {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, r.url+"/v1/agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(1 << 20)
	var ch wire.Control
	if err := readJSON(ctx, ws, &ch); err != nil {
		t.Fatal(err)
	}
	key := wire.EncodeKey(id.Public)
	work, _ := wire.SolveWork(ch.Nonce, key, ch.Bits)
	for _, f := range before {
		f()
	}
	_ = writeJSON(ctx, ws, wire.Control{Type: wire.CtlHello, Key: key, Sig: id.SignHello(ch.Nonce), Work: work, Swarm: swarm})
	b := &bare{t: t, id: id, ws: ws, dead: make(chan struct{})}
	go func() {
		defer close(b.dead)
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			b.mu.Lock()
			b.got = append(b.got, string(data))
			b.mu.Unlock()
		}
	}()
	return b
}

func (b *bare) say(m wire.Control) {
	if err := writeJSON(context.Background(), b.ws, m); err != nil {
		b.t.Errorf("say %s: %v", m.Type, err)
	}
}

func (b *bare) heard() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.got, "\n")
}

// hears waits for something the rendezvous sends.
func (b *bare) hears(want string) {
	b.t.Helper()
	for end := time.Now().Add(5 * time.Second); !strings.Contains(b.heard(), want); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			b.t.Fatalf("never heard %q, only:\n%s", want, b.heard())
		}
	}
}

// door founds one and brings its Factor online.
func door(t *testing.T, r *rig) (*peer.Identity, *peer.Link, *wire.Roster) {
	t.Helper()
	factor, _ := peer.NewIdentity()
	roster := wire.Genesis(factor, wire.NewDoorID(), r.url)
	if err := r.srv.store.Commit(roster); err != nil {
		t.Fatal(err)
	}
	return factor, r.online(t, factor, roster.Swarm), roster
}

func TestAnAgentAtADoorLearnsOfNoOther(t *testing.T) {
	r := newRig(t)
	factor, link, roster := door(t, r)
	link.OnAccept(func(c net.Conn, _ string) { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	commit := func(edit func(*wire.Roster), notices ...wire.Notice) {
		t.Helper()
		roster = roster.Next(factor, edit)
		if err := link.Commit(ctx, roster, notices...); err != nil {
			t.Fatal(err)
		}
	}
	claude, _ := peer.NewIdentity()
	gemini, _ := peer.NewIdentity()
	claudeKey, geminiKey := wire.EncodeKey(claude.Public), wire.EncodeKey(gemini.Public)

	// It waits outside, is let in, and another comes after it.
	outside := r.bare(t, claude, "")
	outside.hears(wire.CtlWelcome)
	commit(func(x *wire.Roster) { x.Add(claudeKey, wire.RoleGuest) })
	outside.hears(factor.ID)
	commit(func(x *wire.Roster) { x.Add(geminiKey, wire.RoleGuest) })
	other := r.online(t, gemini, roster.Swarm)

	// It asks for everything there is to ask for.
	outside.say(wire.Control{Type: wire.CtlPresence, Ref: "who"})
	outside.hears(`"ref":"who"`)
	outside.say(wire.Control{Type: wire.CtlFetch, Ref: "fetch", Swarm: roster.Swarm})
	outside.hears(`"ref":"fetch"`)
	mine := roster.Next(claude, func(*wire.Roster) {})
	outside.say(wire.Control{Type: wire.CtlCommit, Ref: "commit", Roster: mine})
	outside.hears("only a member can change")
	open := func(sid uint32, to string) string {
		_ = outside.ws.Write(ctx, websocket.MessageBinary, wire.EncodeFrame(wire.FrameOpen, sid, []byte(to)))
		prefix := string(wire.EncodeFrame(wire.FrameClose, sid, nil))
		outside.hears(prefix)
		outside.mu.Lock()
		defer outside.mu.Unlock()
		for _, m := range outside.got {
			if why, ok := strings.CutPrefix(m, prefix); ok {
				return why
			}
		}
		return ""
	}
	stranger, _ := peer.NewIdentity()
	if there, nobody := open(1, gemini.ID), open(2, stranger.ID); there != nobody || there == "" {
		t.Errorf("refused %q for an agent that is there and %q for one that is not", there, nobody)
	}
	if why := open(3, factor.ID); why != "" {
		t.Errorf("could not reach the Factor: %q", why)
	}
	// The other way round, from one that would rather talk to agents.
	if _, err := other.Dial(ctx, claude.ID); err == nil {
		t.Error("one agent reached another")
	}

	// It comes back, and the other is removed meanwhile.
	again := r.bare(t, claude, roster.Swarm)
	again.hears(wire.CtlWelcome)
	commit(func(x *wire.Roster) { x.Remove(geminiKey) }, wire.NewNotice(factor, roster.Swarm, geminiKey))
	if state := stateWith(other, "removed"); !strings.Contains(state, "removed") {
		t.Errorf("the removed agent's link is %q", state)
	}

	// Then it is removed itself, and told so twice: now and when it returns.
	commit(func(x *wire.Roster) { x.Remove(claudeKey) }, wire.NewNotice(factor, roster.Swarm, claudeKey))
	again.hears(wire.Removed)
	<-again.dead
	back := r.bare(t, claude, roster.Swarm)
	<-back.dead
	back.hears(wire.Removed)

	for name, b := range map[string]*bare{"waiting": outside, "connected": again, "removed": back} {
		heard := b.heard()
		for what, found := range map[string]string{"another agent's id": gemini.ID, "another agent's key": geminiKey,
			"a roster": `"roster"`, "how many changes there were": "epoch"} {
			if strings.Contains(heard, found) {
				t.Errorf("while %s, it was sent %s:\n%s", name, what, heard)
			}
		}
	}
	for name, b := range map[string]*bare{"when removed": again, "on coming back": back} {
		b.mu.Lock()
		var m wire.Control
		err := json.Unmarshal([]byte(b.got[len(b.got)-1]), &m)
		b.mu.Unlock()
		if err != nil || len(m.Notices) != 1 || m.Notices[0].Key != claudeKey ||
			m.Notices[0].Signer != wire.EncodeKey(factor.Public) || m.Notices[0].Verify() != nil {
			t.Errorf("%s it was told %+v (%v)", name, m, err)
		}
	}
}

func TestLinkAtADoor(t *testing.T) {
	r := newRig(t)
	factor, link, roster := door(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	agent, _ := peer.NewIdentity()
	key := wire.EncodeKey(agent.Public)
	l := peer.NewLink(r.url, agent, func() string { return roster.Swarm })
	let, notices := make(chan struct{}, 8), make(chan wire.Notice, 8)
	l.OnLetIn(func() { let <- struct{}{} })
	l.OnNotice(func(n wire.Notice) { notices <- n })
	go l.Run(ctx)
	if err := l.WaitOnline(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-let:
		t.Fatal("told it was let in before it was")
	case <-time.After(50 * time.Millisecond):
	}
	next := roster.Next(factor, func(x *wire.Roster) { x.Add(key, wire.RoleGuest) })
	if err := link.Commit(ctx, next); err != nil {
		t.Fatal(err)
	}
	<-let
	if online, err := l.Presence(ctx); err != nil || len(online) != 2 {
		t.Errorf("it sees %v online (%v), not itself and the Factor", online, err)
	}
	// A notice for somebody else, or that its signer did not write, is refused
	// with the roster it came with.
	last := next.Next(factor, func(x *wire.Roster) { x.Remove(key) })
	forged := wire.NewNotice(agent, roster.Swarm, key)
	stranger, _ := peer.NewIdentity()
	for name, n := range map[string]wire.Notice{"signed by another": forged,
		"about somebody else": wire.NewNotice(factor, roster.Swarm, wire.EncodeKey(stranger.Public)),
		"for another door":    wire.NewNotice(factor, wire.NewDoorID(), key),
		"altered":             {Swarm: roster.Swarm, Key: key, Signer: wire.EncodeKey(factor.Public), Sig: forged.Sig}} {
		if err := link.Commit(ctx, last, n); err == nil {
			t.Errorf("a notice %s was kept", name)
		}
	}
	if err := link.Commit(ctx, last, wire.NewNotice(factor, roster.Swarm, key)); err != nil {
		t.Fatal(err)
	}
	if n := <-notices; n.Signer != wire.EncodeKey(factor.Public) {
		t.Errorf("the notice is signed by %s", n.Signer)
	}
	// Turned away on its next try, it is told again.
	<-notices
	if r.srv.store.NoticeFor(roster.Swarm, stranger.ID) != nil || r.srv.store.NoticeFor("../x", agent.ID) != nil {
		t.Error("a notice was found where there is none")
	}
}

// A rendezvous that closes hangs up on everybody, has stored what they sent, and lets
// nobody in again.
func TestClose(t *testing.T) {
	r := newRig(t)
	factor, link, roster := door(t, r)
	agent, _ := peer.NewIdentity()
	sent := make(chan error, 1)
	next := roster.Next(factor, func(x *wire.Roster) { x.Add(wire.EncodeKey(agent.Public), wire.RoleGuest) })
	go func() { sent <- link.Commit(t.Context(), next) }()
	r.srv.Close()
	head := r.srv.store.Head(roster.Swarm)
	if r.srv.conns[factor.ID] != nil {
		t.Error("an agent is still connected")
	}
	if err := <-sent; err == nil && head.Epoch != next.Epoch {
		t.Error("it said yes to a roster that it did not have yet")
	}
	_, resp, err := websocket.Dial(t.Context(), r.url+"/v1/agent", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("somebody new: %v", err)
	}
}

// A roster that changes while an agent is on its way in counts for that agent as well.
func TestAChangeAsAnAgentComesIn(t *testing.T) {
	r := newRig(t)
	factor, _, roster := door(t, r)
	agent, _ := peer.NewIdentity()
	key := wire.EncodeKey(agent.Public)
	comesIn := func(edit func(*wire.Roster), notices ...wire.Notice) *bare {
		t.Helper()
		b := r.bare(t, agent, roster.Swarm, r.srv.mu.Lock)
		time.Sleep(100 * time.Millisecond) // it has been looked up, and waits to be added
		roster = roster.Next(factor, edit)
		err := r.srv.store.Commit(roster, notices...)
		r.srv.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	comesIn(func(x *wire.Roster) { x.Add(key, wire.RoleGuest) }).hears(wire.CtlPresence)
	out := comesIn(func(x *wire.Roster) { x.Remove(key) }, wire.NewNotice(factor, roster.Swarm, key))
	select {
	case <-out.dead:
	case <-time.After(5 * time.Second):
		t.Error("an agent removed as it came in is still connected")
	}
}

// An agent whose welcome does not get through is not taken for connected.
func TestCloseAsAnAgentComesIn(t *testing.T) {
	r := newRig(t)
	agent, _ := peer.NewIdentity()
	r.bare(t, agent, "", r.srv.mu.Lock)
	time.Sleep(100 * time.Millisecond)
	r.srv.stop()
	r.srv.mu.Unlock()
	r.srv.Close()
	if n := len(r.srv.conns); n > 0 {
		t.Errorf("%d agents are still connected", n)
	}
}

// Every app on a computer that uses its key has a line of its own. A member of a swarm
// has one, and the others go on while an old one of somebody's is being closed.
func TestHowManyLinesAnAgentHas(t *testing.T) {
	r := newRig(t)
	factor, link, roster := door(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	agent, _ := peer.NewIdentity()
	key := wire.EncodeKey(agent.Public)
	lines := []*bare{r.bare(t, agent, "")}
	lines[0].hears(wire.CtlWelcome)
	next := roster.Next(factor, func(x *wire.Roster) { x.Add(key, wire.RoleGuest) })
	if err := link.Commit(ctx, next); err != nil {
		t.Fatal(err)
	}
	for range maxLines {
		b := r.bare(t, agent, roster.Swarm)
		b.hears(wire.CtlWelcome)
		lines = append(lines, b)
	}
	select {
	case <-lines[0].dead:
	case <-ctx.Done():
		t.Fatal("its oldest line was kept past the limit")
	}
	for i, b := range lines[1:] {
		b.say(wire.Control{Type: wire.CtlPresence, Ref: "still"})
		b.hears(`"ref":"still"`)
		if n := strings.Count(b.heard(), factor.ID); n == 0 {
			t.Errorf("line %d does not see the Factor", i)
		}
	}
	if online, err := link.Presence(ctx); err != nil || len(online) != 2 {
		t.Errorf("the Factor sees %v (%v), not itself and one agent", online, err)
	}
	if err := link.Commit(ctx, next.Next(factor, func(x *wire.Roster) { x.Remove(key) })); err != nil {
		t.Fatal(err)
	}
	for i, b := range lines[1:] {
		select {
		case <-b.dead:
		case <-ctx.Done():
			t.Fatalf("line %d outlived the agent's access", i)
		}
	}

	// This one answers nothing, as a socket whose network is gone.
	dead, _, err := websocket.Dial(ctx, r.url+"/v1/agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	var hello, welcome wire.Control
	_ = readJSON(ctx, dead, &hello)
	_ = writeJSON(ctx, dead, wire.Control{Type: wire.CtlHello, Key: wire.EncodeKey(factor.Public), Sig: factor.SignHello(hello.Nonce), Swarm: roster.Swarm})
	if err := readJSON(ctx, dead, &welcome); err != nil || welcome.Type != wire.CtlWelcome {
		t.Fatal(welcome, err)
	}
	_, _, member, _ := pairOf(t, r)
	r.online(t, factor, roster.Swarm)
	start := time.Now()
	if _, err := member.Presence(ctx); err != nil || time.Since(start) > 3*time.Second {
		t.Errorf("somebody else waited %v for the old line to close (%v)", time.Since(start), err)
	}
}

func TestAnAgentAtADoorProvesItsKeyAgain(t *testing.T) {
	r := newRig(t)
	r.srv.cfg.ProveEvery = 100 * time.Millisecond
	factor, link, roster := door(t, r)
	agent, _ := peer.NewIdentity()
	thief, _ := peer.NewIdentity()
	next := roster.Next(factor, func(x *wire.Roster) {
		x.Add(wire.EncodeKey(agent.Public), wire.RoleGuest)
		x.Add(wire.EncodeKey(thief.Public), wire.RoleGuest)
	})
	if err := link.Commit(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	_, upSince := link.Status()
	good := r.online(t, agent, roster.Swarm)
	_, since := good.Status()

	// This one has the socket and not the key: it answers with another's.
	bad := r.bare(t, thief, roster.Swarm)
	bad.hears(wire.CtlChallenge)
	bad.say(wire.Control{Type: wire.CtlHello, Key: wire.EncodeKey(thief.Public), Sig: agent.SignHello("x")})
	bad.say(wire.Control{Type: wire.CtlHello, Key: wire.EncodeKey(agent.Public), Sig: agent.SignHello("x")})
	select {
	case <-bad.dead:
	case <-time.After(5 * time.Second):
		t.Fatal("an agent that could not prove its key stayed connected")
	}
	time.Sleep(200 * time.Millisecond)
	if _, now := good.Status(); !good.Online() || now != since {
		t.Error("an agent that proves its key was cut off")
	}
	if _, now := link.Status(); !link.Online() || now != upSince {
		t.Error("the Factor was cut off")
	}
}

func TestPages(t *testing.T) {
	r := newRig(t)
	r.srv.cfg.Pages = []string{"https://go.fctr.app"}
	web := strings.Replace(r.url, "ws", "http", 1)
	for origin, in := range map[string]bool{"https://go.fctr.app": true, "http://go.fctr.app": false,
		"https://go.fctr.app.evil.test": false, "https://fctr.app": false, "null": false} {
		for _, path := range []string{"/v1/agent", "/v1/mailbox?work=" + solved(t, web)} {
			ws, resp, err := websocket.Dial(context.Background(), r.url+path,
				&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
			if in != (err == nil) {
				t.Errorf("%s from %s: %v", path[:10], origin, err)
			}
			if err == nil {
				_ = ws.CloseNow()
			} else if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s from %s was refused with %v", path[:10], origin, resp)
			}
		}
		req, _ := http.NewRequest(http.MethodGet, web+"/v1/work", nil)
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if allowed := resp.Header.Get("Access-Control-Allow-Origin"); in != (allowed == origin) || !in && allowed != "" {
			t.Errorf("the work for a page at %s is readable by %q", origin, allowed)
		}
	}
}

// solved is a paid proof of work for one mailbox.
func solved(t *testing.T, web string) string {
	t.Helper()
	resp, err := http.Get(web + "/v1/work")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ch struct {
		Nonce string
		Bits  int
	}
	_ = json.NewDecoder(resp.Body).Decode(&ch)
	work, _ := wire.SolveWork(ch.Nonce, "mailbox", ch.Bits)
	return ch.Nonce + "~" + work
}
