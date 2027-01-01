package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
)

// awaitNumber asks in the chat telegram:42 and waits for the question to go out.
func awaitNumber(t *testing.T, h *harness, ctx context.Context, number string) <-chan any {
	t.Helper()
	verdict := make(chan any, 1)
	go func() {
		right, err := h.loop.AwaitNumber(ctx, "telegram", "42", number, "Type the number for "+number[:1])
		if err != nil {
			verdict <- err
			return
		}
		verdict <- right
	}()
	if out := awaitOutbound(t, h); out.Channel != "telegram" || out.ChatID != "42" || out.Content != "Type the number for "+number[:1] {
		t.Fatalf("asked %+v", out)
	}
	return verdict
}

func verdictOf(t *testing.T, v <-chan any) any {
	t.Helper()
	select {
	case got := <-v:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the question got no answer")
		return nil
	}
}

func stands(t *testing.T, v <-chan any) {
	t.Helper()
	select {
	case got := <-v:
		t.Fatalf("the question was answered with %v", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestANumberIsTypedWithNoTurnBehindTheQuestion(t *testing.T) {
	h := newHarness(t, final("one"), final("two"), final("three"), final("four"), final("five"), final("six"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.loop.Run(ctx)
	say := func(msg bus.InboundMessage) {
		if msg.Channel == "" {
			msg.Channel, msg.ChatID = "telegram", "42"
		}
		h.bus.PublishInbound(msg)
	}

	claude := awaitNumber(t, h, ctx, "7120")
	// None of these is the answer, and each is an ordinary message.
	for _, msg := range []bus.InboundMessage{{Content: "yes"}, {Content: "is 7120 the number?"}, {Content: "71200"},
		{Content: "7120", System: true}, {Channel: "telegram", ChatID: "43", Content: "7120"}} {
		say(msg)
		if reply := awaitOutbound(t, h); reply.Content == "" {
			t.Errorf("%+v got no reply", msg)
		}
	}
	stands(t, claude)

	// Two wait at once, each for its own number.
	gemini := awaitNumber(t, h, ctx, "8888")
	if _, err := h.loop.AwaitNumber(ctx, "telegram", "42", "8888", "again"); err == nil {
		t.Error("two agents wait under one number")
	}
	say(bus.InboundMessage{Content: " 8888\n"})
	if got := verdictOf(t, gemini); got != true {
		t.Errorf("the right number for the second: %v", got)
	}
	stands(t, claude)
	// A number nobody has is a wrong answer.
	say(bus.InboundMessage{Content: "0712"})
	if got := verdictOf(t, claude); got != false {
		t.Errorf("a wrong number: %v", got)
	}

	// With nobody waiting, four digits are a message like any other. The model
	// has heard nothing of the ones before it.
	say(bus.InboundMessage{Content: "2026"})
	awaitOutbound(t, h)
	h.chat.mu.Lock()
	defer h.chat.mu.Unlock()
	if n := len(h.chat.requests); n == 0 || !userMessageExactly(h.chat.requests[n-1], "2026") {
		t.Error("four digits with nobody waiting never reached the model")
	}
	for _, req := range h.chat.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "8888") || strings.Contains(m.Content, "0712") {
				t.Errorf("the model read a number: %q", m.Content)
			}
		}
	}
}

func TestANumberBesideAnotherQuestion(t *testing.T) {
	h := newHarness(t, askToolCall("Which year?"), func(req *provider.Request) (*provider.Response, error) {
		if !containsToolResult(req, "the user answered: 2027") {
			t.Error("the turn's own question was not answered with the year")
		}
		return &provider.Response{Content: "2027 it is"}, nil
	})
	h.registry.Register(tools.NewAskTool(h.loop.Asker(nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.loop.Run(ctx)
	claude := awaitNumber(t, h, ctx, "7120")
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "42", Content: "file the report"})
	if q := awaitOutbound(t, h); q.Content != "Which year?" {
		t.Fatalf("asked %q", q.Content)
	}
	// A year answers the turn and spends nobody's code; the number still counts.
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "42", Content: "2027"})
	if out := awaitOutbound(t, h); out.Content != "2027 it is" {
		t.Fatalf("said %q", out.Content)
	}
	stands(t, claude)
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "42", Content: "7120"})
	if got := verdictOf(t, claude); got != true {
		t.Errorf("the right number: %v", got)
	}
}

func TestANumberNobodyTypes(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got := verdictOf(t, awaitNumber(t, h, ctx, "7120")); got != context.DeadlineExceeded {
		t.Errorf("silence: %v", got)
	}
	for h.bus.PublishOutbound(bus.OutboundMessage{Channel: "telegram", ChatID: "42", Content: "filler"}) {
	}
	if _, err := h.loop.AwaitNumber(context.Background(), "telegram", "42", "7120", "?"); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a question that could not go out: %v", err)
	}
	if len(h.loop.awaiting) != 0 {
		t.Errorf("still waiting: %v", h.loop.awaiting)
	}
}
