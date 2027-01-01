package swarm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

func TestAdoptRules(t *testing.T) {
	n := newNode(t, "desk")
	var told []string
	n.svc.OnNotice(func(s string) { told = append(told, s) })
	other, _ := peer.NewIdentity()
	third, _ := peer.NewIdentity()

	// A roster for a swarm this agent is not joining is refused.
	g := Genesis(other, NewSwarmID(), "wss://r")
	n.svc.adopt(g, true)
	if n.svc.book.Read().Joined() {
		t.Fatal("adopted a roster nobody asked for")
	}
	// Joining: the first roster that lists this agent is taken.
	two := g.Next(other, func(r *Roster) { r.Add(EncodeKey(n.svc.id.Public), RoleMember) })
	_ = n.svc.book.Update(func(st *State) error { st.Joining = g.Swarm; return nil })
	n.svc.adopt(two, true)
	st := n.svc.book.Read()
	if !st.Joined() || st.Joining != "" || st.Refreshed.IsZero() || st.Rendezvous != "wss://r" {
		t.Fatalf("join: %+v", st)
	}
	// The same roster again only refreshes it; an older one is a rollback.
	n.svc.adopt(two, true)
	n.svc.adopt(g, true)
	if n.svc.book.Read().Roster.Epoch != 2 {
		t.Error("rolled back")
	}
	// Another swarm's roster is ignored.
	n.svc.adopt(Genesis(third, NewSwarmID(), ""), true)
	// A roster that does not follow is refused.
	bad := two.Next(third, func(*Roster) {})
	n.svc.adopt(bad, true)
	if n.svc.book.Read().Roster.Epoch != 2 {
		t.Error("adopted a roster signed by a stranger")
	}
	// A jump of several epochs is taken on the signature.
	three := two.Next(other, func(r *Roster) { r.Add(EncodeKey(third.Public), RoleMember) })
	five := three.Next(other, func(*Roster) {}).Next(other, func(*Roster) {})
	n.svc.adopt(five, true)
	if n.svc.book.Read().Roster.Epoch != 5 || !n.svc.IsMember(third.ID) {
		t.Errorf("gap: epoch %d", n.svc.book.Read().Roster.Epoch)
	}
	// Two different rosters at one epoch freeze membership and say so.
	fork := three.Next(other, func(r *Roster) { r.Remove(EncodeKey(third.Public)) }).Next(other, func(*Roster) {})
	n.svc.adopt(fork, true)
	if n.svc.book.Read().Frozen == "" || len(told) == 0 || !strings.Contains(told[0], "frozen") {
		t.Errorf("fork: %q %v", n.svc.book.Read().Frozen, told)
	}
	if err := n.svc.commit(context.Background(), fork); err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Errorf("commit while frozen: %v", err)
	}
	if !strings.Contains(n.svc.Status(), "offline") {
		t.Errorf("status %q", n.svc.Status())
	}
	_ = n.svc.book.Update(func(st *State) error { st.Frozen = ""; return nil })
	// Removing this agent tells the user.
	out := n.svc.book.Read().Roster.Next(other, func(r *Roster) { r.Remove(EncodeKey(n.svc.id.Public)) })
	n.svc.adopt(out, true)
	if !strings.Contains(told[len(told)-1], "removed") || n.svc.book.Read().Joined() {
		t.Errorf("removal of this agent: %v, still joined: %v", told, n.svc.book.Read().Joined())
	}
	n.svc.adopt(nil, true)
}

func TestMembershipErrors(t *testing.T) {
	n := newNode(t, "desk")
	ctx := context.Background()
	if err := n.svc.Found(ctx); err == nil {
		t.Error("founded a swarm with no link")
	}
	if err := n.svc.Admit(ctx, "x", "", ""); err == nil {
		t.Error("admitted outside a swarm")
	}
	if err := n.svc.commit(ctx, Genesis(n.svc.id, NewSwarmID(), "")); err == nil {
		t.Error("committed with no link")
	}
	home := newNode(t, "home")
	pair(t, map[string]*node{"desk": n, "home": home})
	if err := n.svc.Found(ctx); err != nil {
		t.Errorf("found while in a swarm: %v", err)
	}
	if err := n.svc.Admit(ctx, "not a key", "", ""); err == nil {
		t.Error("admitted a malformed key")
	}
	if err := n.svc.Admit(ctx, EncodeKey(home.svc.id.Public), "nas", ""); err != nil {
		t.Errorf("admitting a member again: %v", err)
	}
	if n.svc.book.Read().Label(home.svc.ID()) != "nas" {
		t.Error("admit did not rename")
	}
	if err := n.svc.Remove(ctx, n.svc.ID()); err == nil {
		t.Error("removed itself")
	}
	if err := n.svc.Remove(ctx, "nobody"); err == nil {
		t.Error("removed a stranger")
	}
	if res := n.svc.removeMember(ctx, "nobody"); !res.IsError {
		t.Error("remove tool with an unknown member")
	}
	if res := n.svc.removeMember(ctx, "nas"); !res.IsError {
		t.Error("removed with no link to commit through")
	}
	if n.svc.Status() == "" || n.svc.offlineText() != "offline" {
		t.Errorf("status %q", n.svc.Status())
	}
	n.svc.offline = "no rendezvous"
	if !strings.Contains(n.svc.Status(), "no rendezvous") {
		t.Errorf("status %q", n.svc.Status())
	}
}

// An agent in no swarm opens nothing; one joining a swarm with no rendezvous
// to meet at says why it is offline.
func TestConnectWaitsForASwarm(t *testing.T) {
	n := newNode(t, "desk")
	n.svc.Connect()
	if homeLink(n.svc) != nil || n.svc.offline != "" {
		t.Fatalf("an agent in no swarm connected (offline %q)", n.svc.offline)
	}
	joining(t, n.svc, "s")
	if !strings.Contains(n.svc.offline, "no rendezvous") {
		t.Errorf("offline %q", n.svc.offline)
	}
}

// A founding that cannot reach the rendezvous leaves no link behind.
func TestFailedFoundingClosesTheLink(t *testing.T) {
	n := newNode(t, "desk")
	n.svc.cfg.Rendezvous = "ws://127.0.0.1:1"
	n.svc.Connect()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := n.svc.Found(ctx); err == nil || !strings.Contains(err.Error(), "ws://127.0.0.1:1") {
		t.Fatalf("founding with no rendezvous to reach: %v", err)
	}
	if homeLink(n.svc) != nil {
		t.Error("a failed founding left the link open")
	}
}

func TestNoticeTo(t *testing.T) {
	b := bus.New()
	NoticeTo(b, func() (string, string, bool) { return "telegram", "9", true })("hello")
	select {
	case m := <-b.Outbound():
		if m.Channel != "telegram" || m.ChatID != "9" || m.Content != "hello" {
			t.Errorf("%+v", m)
		}
	default:
		t.Error("nothing sent")
	}
	NoticeTo(b, func() (string, string, bool) { return "", "", false })("nowhere")
	if len(b.Outbound()) != 0 {
		t.Error("sent with no chat")
	}
}

func TestRemovalCancelsRunningTasks(t *testing.T) {
	r := newRelay(t)
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, 1)
	desk := r.agent("desk", func(agent.RemoteTurn) string {
		started <- struct{}{}
		<-release
		return "late"
	})
	home := r.agent("home", func(agent.RemoteTurn) string { return "" })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := desk.Found(ctx); err != nil {
		t.Fatal(err)
	}
	joining(t, home, desk.Book().Read().Roster.Swarm)
	if err := desk.Admit(ctx, EncodeKey(home.Identity().Public), "home", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "join", func() bool { return home.Book().Read().Joined() })
	// home hands desk something slow; desk removes home while it runs.
	done := make(chan *tools.Result, 1)
	go func() { done <- relaySend(t, home, desk.ID(), "ping") }()
	select {
	case <-started:
	case res := <-done:
		t.Fatalf("the task never started: %q", res.ForLLM)
	case <-time.After(10 * time.Second):
		t.Fatal("the task never started")
	}
	if err := desk.Remove(ctx, home.ID()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the removed member's task to end", func() bool { return desk.server.Running() == 0 })
	waitFor(t, "home to drop its link", func() bool { return homeLink(home) == nil })
	<-done
}

func homeLink(s *Service) *Link {
	_, l, _ := s.net()
	return l
}
