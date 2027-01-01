package connections

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/tools"
)

type guestReply = guest.Reply

func TestAConversation(t *testing.T) {
	r := newRig(t)
	c, _ := r.connect("Claude")
	first, err := c.Ask(t.Context(), "hello", "", nil)
	if err != nil || first.State != guest.Answered || first.Text != "you said hello" || first.Chat == "" {
		t.Fatalf("%+v, %v", first, err)
	}
	next, err := c.Ask(t.Context(), "and", first.Chat, nil)
	if err != nil || next.Chat != first.Chat || next.Request == first.Request {
		t.Errorf("a second request in one chat: %+v, %v", next, err)
	}
	if got, err := c.Collect(t.Context(), first.Request); err != nil || got.Text != first.Text {
		t.Errorf("collected later: %+v, %v", got, err)
	}
	if _, err := c.Collect(t.Context(), "nothing"); err == nil {
		t.Error("collected a request nobody made")
	}
	if got, err := c.Answer(t.Context(), first.Request, "x"); err == nil {
		t.Errorf("answered a request that asks nothing: %+v", got)
	}
}

// An agent never sees another's requests, whatever number it asks with.
func TestRequestsArePrivate(t *testing.T) {
	r := newRig(t)
	claude, _ := r.connect("Claude")
	codex, _ := r.connect("Codex")
	release := make(chan struct{})
	r.turn = func(context.Context, agent.RemoteTurn) (string, error) { <-release; return "secret", nil }
	id := make(chan string, 1)
	done := make(chan guest.Reply, 1)
	go func() {
		got, _ := claude.Ask(t.Context(), "x", "", func(r guest.Reply) { id <- r.Request })
		done <- got
	}()
	request := <-id
	if got, err := codex.Collect(t.Context(), request); err == nil {
		t.Errorf("another agent collected %+v", got)
	}
	if _, err := codex.Cancel(t.Context(), request); err == nil {
		t.Error("another agent cancelled it")
	}
	close(release)
	if got := <-done; got.Text != "secret" {
		t.Errorf("its own agent got %+v", got)
	}
	if got, err := codex.Collect(t.Context(), request); err == nil {
		t.Errorf("another agent collected %+v afterwards", got)
	}
}

// The user hears of news that nobody was there for, once, and of no other.
func TestNewsNobodyWasThereFor(t *testing.T) {
	r := newRig(t)
	r.svc.grace = 50 * time.Millisecond
	c, _ := r.connect("Claude")
	heard := func(says string) {
		t.Helper()
		patience := 400 * time.Millisecond
		if says != "" {
			patience = 10 * time.Second
		}
		select {
		case text := <-r.told:
			if says == "" || !strings.Contains(text, says) || !strings.Contains(text, `"Claude"`) {
				t.Errorf("the user was told %q, not of %q", text, says)
			}
		case <-time.After(patience):
			if says != "" {
				t.Errorf("the user was not told of %q", says)
			}
		}
	}
	if _, err := c.Ask(t.Context(), "hello", "", nil); err != nil {
		t.Fatal(err)
	}
	heard("")

	release := make(chan struct{})
	r.turn = func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		if rt.Content == "ask" {
			a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?", Options: []string{"this", "that"}})
			return "so " + a.Text, err
		}
		<-release
		return "late", nil
	}
	leave := func(request string) string {
		ctx, cancel := context.WithCancel(t.Context())
		id := make(chan string, 1)
		go func() { _, _ = c.Ask(ctx, request, "", func(r guest.Reply) { id <- r.Request }) }()
		defer cancel()
		return <-id
	}
	slow := leave("slow")
	close(release)
	heard("finished")
	if got, err := c.Collect(t.Context(), slow); err != nil || got.Text != "late" {
		t.Errorf("collected %+v, %v", got, err)
	}
	// A second piece of news right behind it is there when they look.
	question := leave("ask")
	heard("")
	got, err := c.Collect(t.Context(), question)
	if err != nil || got.State != guest.Asking || got.Text != "which?" || len(got.Options) != 2 {
		t.Fatalf("collected %+v, %v", got, err)
	}
	if got, err := c.Answer(t.Context(), question, "2"); err != nil || got.Text != "so that" {
		t.Errorf("answered: %+v, %v", got, err)
	}
	r.skip(time.Hour)
	question = leave("ask")
	heard("15 minutes")
	if got, err := c.Cancel(t.Context(), question); err != nil || got.State != guest.Cancelled {
		t.Errorf("cancelled: %+v, %v", got, err)
	}
	heard("")
}
