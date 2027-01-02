package connections

import (
	"context"
	"errors"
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
	c, _ := r.connect("Claude")
	waiting := func() int {
		r.svc.unseen.mu.Lock()
		defer r.svc.unseen.mu.Unlock()
		return len(r.svc.unseen.waiting)
	}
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
	if waiting() > 0 {
		t.Error("the answer that the agent has is still waiting for it")
	}

	r.svc.grace = 50 * time.Millisecond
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
		id := ""
		_, _ = c.Ask(ctx, request, "", func(r guest.Reply) {
			id = r.Request
			cancel() // so it never says that it has the news
		})
		return id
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

	// A restart in between leaves it to the Factor that comes up.
	r.skip(time.Hour)
	r.svc.grace = time.Hour
	slow = leave("slow")
	waits := func() bool { return waiting() == 1 }
	for end := time.Now().Add(5 * time.Second); !waits() && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	r.svc.Close()
	heard("")
	r.start()
	if !waits() {
		t.Error("the restart forgot what its user had yet to hear")
	}
	if got, err := c.Collect(t.Context(), slow); err != nil || got.Text != "late" || waits() {
		t.Errorf("collected %+v, %v, and it still waits: %v", got, err, waits())
	}
}

// A Factor that turns an agent away for the day says so to one that waits for an answer.
func TestAnAllowanceUsedUpWhileItWaits(t *testing.T) {
	r := newRig(t)
	c, id := r.connect("Claude")
	got, err := c.Ask(t.Context(), "hello", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.svc.used.add(id.ID, r.svc.now(), int(r.svc.data))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got, err := c.Collect(ctx, got.Request); !errors.As(err, new(guest.NotNow)) || !strings.Contains(err.Error(), "tomorrow") {
		t.Errorf("collected %+v, %v", got, err)
	}
}

// An answer that arrived, sent again because the line broke, brings what came of it.
func TestAnAnswerSentTwice(t *testing.T) {
	r := newRig(t)
	c, _ := r.connect("Claude")
	release := make(chan struct{})
	r.turn = func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which month?"})
		<-release
		return "sent " + a.Text, err
	}
	asked, err := c.Ask(t.Context(), "send it", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, _ = c.Answer(ctx, asked.Question, "March")
	time.AfterFunc(300*time.Millisecond, func() { close(release) })
	for range 2 { // while it works, and when it is done
		if got, err := c.Answer(t.Context(), asked.Question, "March"); err != nil || got.Text != "sent March" {
			t.Errorf("sent again: %+v, %v", got, err)
		}
	}
}

// Two agents that come under one name while the user is asked about both.
func TestTwoOfOneNameAtOnce(t *testing.T) {
	r := newRig(t)
	first, done := r.svc.call("Claude Code")
	second, _ := r.svc.call("claude code")
	if strings.EqualFold(first, second) {
		t.Errorf("both are called %q", first)
	}
	done()
	if again, _ := r.svc.call("Claude Code"); again != first {
		t.Errorf("%q is free, and it is called %q", first, again)
	}
}
