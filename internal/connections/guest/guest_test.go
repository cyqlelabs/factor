package guest_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

func enter(t *testing.T, d *doortest.Door, right bool) (*peer.Identity, *guest.Knock) {
	t.Helper()
	code, asked := d.Code()
	id, _ := peer.NewIdentity()
	k, err := guest.Enter(t.Context(), d.Rendezvous, code, id, "Claude")
	if err != nil {
		t.Fatal(err)
	}
	a := <-asked
	if a.Number != k.Number || a.Name != "Claude" {
		t.Errorf("the user is asked for %+v and the agent shows %s", a, k.Number)
	}
	a.Let <- right
	return id, k
}

func TestAConnection(t *testing.T) {
	d := doortest.New(t, "Office")
	id, k := enter(t, d, true)
	c, err := k.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	p, err := c.Pass(t.Context())
	if err != nil || p.Factor != "Office" || time.Until(p.Until) < 29*24*time.Hour {
		t.Errorf("let in as %+v, %v", p, err)
	}

	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		if rt.Content == "fail" {
			return "", errors.New("no disk")
		}
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?", Options: []string{"March", "April"}})
		return "sent " + a.Text, err
	})
	var started guest.Reply
	q, err := c.Ask(t.Context(), "send it", "", func(r guest.Reply) { started = r })
	if err != nil || q.State != guest.Asking || q.Text != "which?" || !slices.Equal(q.Options, []string{"March", "April"}) || started.Request != q.Request {
		t.Fatalf("asked %+v, %v, having started %+v", q, err, started)
	}
	// Its answer can be given and fetched later, on another connection.
	c.Close()
	again, err := guest.Open(id, k.Factor)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if r, err := again.Collect(t.Context(), q.Request); err != nil || r.Text != "which?" || len(r.Options) != 2 {
		t.Errorf("collected %+v, %v", r, err)
	}
	if r, err := again.Answer(t.Context(), q.Question, "2"); err != nil || r.State != guest.Answered || r.Text != "sent April" {
		t.Errorf("answered: %+v, %v", r, err)
	}
	if r, err := again.Ask(t.Context(), "fail", q.Chat, nil); err != nil || r.State != guest.Failed || !strings.Contains(r.Text, "no disk") || r.Chat != q.Chat {
		t.Errorf("a failure: %+v, %v", r, err)
	}
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		_, _ = rt.Ask.Ask(ctx, tools.Question{Prompt: "delete the copy?"})
		_, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "delete the original?"})
		return "", err
	})
	q, _ = again.Ask(t.Context(), "tidy up", "", nil)
	for range 2 {
		if r, err := again.Answer(t.Context(), q.Question, "yes"); err != nil || r.Text != "delete the original?" {
			t.Errorf("one answer, sent twice: %+v, %v", r, err)
		}
	}
	if r, err := again.Cancel(t.Context(), q.Request); err != nil || r.State != guest.Cancelled {
		t.Errorf("cancelled: %+v, %v", r, err)
	}

	// A wait that runs out leaves the request running.
	release := make(chan struct{})
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { <-release; return "done", nil })
	short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	r, err := again.Ask(short, "slow", "", nil)
	if !errors.Is(err, context.DeadlineExceeded) || r.State != guest.Working || r.Request == "" {
		t.Fatalf("after the wait: %+v, %v", r, err)
	}
	time.AfterFunc(100*time.Millisecond, func() { close(release) })
	if r, err := again.Collect(t.Context(), r.Request); err != nil || r.Text != "done" {
		t.Errorf("collected %+v, %v", r, err)
	}
	if r, err := again.Cancel(t.Context(), r.Request); err != nil || r.Text != "done" {
		t.Errorf("cancelled after its end: %+v, %v", r, err)
	}

	d.Close()
	if _, err := again.Pass(t.Context()); !errors.Is(err, guest.ErrAway) {
		t.Errorf("with the Factor gone: %v", err)
	}
}

func TestLeaving(t *testing.T) {
	d := doortest.New(t, "Office")
	_, k := enter(t, d, true)
	c, err := k.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Leave(t.Context()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, err := c.Ask(t.Context(), "hi", "", nil)
		if errors.Is(err, guest.ErrGone) {
			break
		}
		if err == nil || time.Now().After(end) {
			t.Fatalf("after leaving: %v", err)
		}
	}
}

// Somebody waiting for an answer hears that there will be none.
func TestRemovedWhileWaiting(t *testing.T) {
	d := doortest.New(t, "Office")
	_, k := enter(t, d, true)
	c, err := k.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d.Answer(func(ctx context.Context, _ agent.RemoteTurn) (string, error) { <-ctx.Done(); return "", ctx.Err() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, err := c.Ask(ctx, "slow", "", func(guest.Reply) { go d.Remove("Claude") })
	// The end of its request may get there before the end of its access.
	if !errors.Is(err, guest.ErrGone) && (r.State != guest.Failed || !strings.Contains(r.Text, "was removed")) {
		t.Errorf("removed while it waited: %+v, %v", r, err)
	}
}

func TestAWrongNumber(t *testing.T) {
	d := doortest.New(t, "Office")
	_, k := enter(t, d, false)
	if _, err := k.Wait(t.Context()); !errors.Is(err, peer.ErrRefused) || !strings.Contains(err.Error(), "number was wrong") {
		t.Errorf("let in on a wrong number: %v", err)
	}
	short, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	id, _ := peer.NewIdentity()
	if _, err := guest.Enter(short, d.Rendezvous, "99-11112222", id, "Claude"); err == nil {
		t.Error("a code nobody made opened the door")
	}
}

// A direct path is put to use as it opens, and not by whatever is asked next: the Factor
// keeps one that nobody uses for half a minute. Nor does it wait for the request that the
// relay is carrying.
func TestAPathIsUsedAtOnce(t *testing.T) {
	doortest.OnNetwork(t)
	d := doortest.New(t, "Office")
	_, k := enter(t, d, true)
	held, release := context.WithCancel(t.Context())
	defer release()
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { <-held.Done(); return "done", nil })
	c, err := k.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	answer := make(chan guest.Reply, 1)
	go func() {
		r, _ := c.Ask(t.Context(), "slow", "", nil)
		answer <- r
	}()
	for deadline := time.Now().Add(15 * time.Second); !c.Proven(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the path is left alone; open: %v", c.Direct())
		}
	}
	release()
	if r := <-answer; r.Text != "done" {
		t.Errorf("the request on the relay came to %+v", r)
	}
}
