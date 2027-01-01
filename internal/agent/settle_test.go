package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
)

// unanswered reports what a provider that checks the pairing would refuse: a
// call with no result right behind it, or a result no call asked for.
func unanswered(messages []provider.Message) (faults []string) {
	for i := 0; i < len(messages); i++ {
		m := messages[i]
		if m.Role == "tool" {
			faults = append(faults, "stray result "+m.ToolCallID)
			continue
		}
		open := map[string]bool{}
		for _, call := range m.ToolCalls {
			open[call.ID] = true
		}
		for len(open) > 0 && i+1 < len(messages) && messages[i+1].Role == "tool" && open[messages[i+1].ToolCallID] {
			i++
			delete(open, messages[i].ToolCallID)
		}
		for id := range open {
			faults = append(faults, "unanswered call "+id)
		}
	}
	return faults
}

// The process died while a tool ran: the call is on disk and its result never
// will be. Every dialect refuses a request that carries such a call, and the
// history does not change, so the conversation would be refused for good.
func TestAHistoryCutOffInsideAToolCallStillReachesTheModel(t *testing.T) {
	h := newHarness(t, final("still here"))
	const key = "telegram:1"
	for _, m := range []provider.Message{
		{Role: "user", Content: "text Ana that I am late"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{
			{ID: "a", Name: "probe", Args: map[string]any{"value": "1"}},
			{ID: "b", Name: "probe", Args: map[string]any{"value": "2"}},
		}},
		{Role: "tool", ToolCallID: "a", Content: "first done"},
	} {
		if err := h.store.Append(key, m); err != nil {
			t.Fatal(err)
		}
	}

	for _, said := range []string{"are you there?", "and now?"} {
		if _, err := h.loop.ProcessDirect(context.Background(), said, key); err != nil {
			t.Fatal(err)
		}
	}

	for i, req := range h.chat.requests {
		if faults := unanswered(req.Messages); len(faults) > 0 {
			t.Errorf("request %d would be refused: %v", i, faults)
		}
		var lost string
		for _, m := range req.Messages {
			if m.Role == "tool" && m.ToolCallID == "b" {
				lost = m.Content
			}
		}
		if !strings.Contains(lost, "may or may not have") {
			t.Errorf("request %d says of the lost call: %q", i, lost)
		}
	}
}

func TestSettleCalls(t *testing.T) {
	call := func(ids ...string) provider.Message {
		m := provider.Message{Role: "assistant"}
		for _, id := range ids {
			m.ToolCalls = append(m.ToolCalls, provider.ToolCall{ID: id, Name: "probe"})
		}
		return m
	}
	result := func(id, content string) provider.Message {
		return provider.Message{Role: "tool", ToolCallID: id, Content: content}
	}
	said := func(content string) provider.Message { return provider.Message{Role: "user", Content: content} }

	for _, c := range []struct {
		name string
		in   []provider.Message
		want []string
	}{
		{"whole", []provider.Message{said("hi"), call("a", "b"), result("a", "1"), result("b", "2"), said("ok")},
			[]string{"user hi", "assistant", "a 1", "b 2", "user ok"}},
		// Some models number their calls from zero in every reply.
		{"an id used twice", []provider.Message{call("0"), result("0", "1"), call("0"), result("0", "2")},
			[]string{"assistant", "0 1", "assistant", "0 2"}},
		{"an id used twice, the first lost", []provider.Message{call("0"), said("?"), call("0"), result("0", "2")},
			[]string{"assistant", "0 " + lostTool, "user ?", "assistant", "0 2"}},
		// A screenshot's follow-up used to be written between two results.
		{"something said between two results",
			[]provider.Message{call("a", "b"), result("a", "1"), said("[image]"), result("b", "2")},
			[]string{"assistant", "a 1", "b 2", "user [image]"}},
		{"out of order", []provider.Message{call("a", "b"), result("b", "2"), result("a", "1")},
			[]string{"assistant", "a 1", "b 2"}},
		{"a result nothing asked for", []provider.Message{result("z", "9"), said("hi"), call("a"), result("y", "8"), result("a", "1")},
			[]string{"user hi", "assistant", "a 1"}},
		{"cut off at the call", []provider.Message{call("a")}, []string{"assistant", "a " + lostTool}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(c.in)
			out := settleCalls(c.in)
			var got []string
			for _, m := range out {
				switch m.Role {
				case "tool":
					got = append(got, m.ToolCallID+" "+m.Content)
				case "user":
					got = append(got, "user "+m.Content)
				default:
					got = append(got, m.Role)
				}
			}
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
			if faults := unanswered(out); len(faults) > 0 {
				t.Errorf("still refused: %v", faults)
			}
			if len(c.in) != before {
				t.Error("the history itself was changed")
			}
		})
	}
}

// Two calls of which the first brings a picture: the picture waits until both
// have been answered, in the request and on disk.
func TestAPictureIsNotPutBetweenTwoResults(t *testing.T) {
	h := newHarness(t, func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{ToolCalls: []provider.ToolCall{
			{ID: "a", Name: "shot", Args: map[string]any{}},
			{ID: "b", Name: "probe", Args: map[string]any{"value": "x"}},
		}}, nil
	}, final("seen"))
	h.registry.Register(&imageTool{})

	if _, err := h.loop.ProcessDirect(context.Background(), "look", "cli:x"); err != nil {
		t.Fatal(err)
	}
	if faults := unanswered(h.chat.requests[1].Messages); len(faults) > 0 {
		t.Errorf("the request would be refused: %v", faults)
	}
	pictures := 0
	for _, m := range h.chat.requests[1].Messages {
		pictures += len(m.Images)
	}
	if pictures != 1 {
		t.Errorf("the request carries %d pictures, want 1", pictures)
	}
	history, err := h.store.History("cli:x")
	if err != nil {
		t.Fatal(err)
	}
	if faults := unanswered(history); len(faults) > 0 {
		t.Errorf("the history would be refused: %v", faults)
	}
}

// sendTool has done its work by the time the turn around it is cancelled.
type sendTool struct{ cancel context.CancelFunc }

func (*sendTool) Name() string               { return "send" }
func (*sendTool) Description() string        { return "sends something that cannot be unsent" }
func (*sendTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (s *sendTool) Execute(context.Context, map[string]any) *tools.Result {
	s.cancel()
	return tools.Text("sent to Ana")
}

// Talking over a turn cancels it. A message that had gone out by then did go
// out, and a history saying it was cut short has it sent a second time.
func TestWhatWasDoneBeforeTheInterruptionIsRemembered(t *testing.T) {
	h := newHarness(t, toolCall("send", map[string]any{}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.registry.Register(&sendTool{cancel: cancel})

	if _, err := h.loop.ProcessDirect(ctx, "text Ana", "voice:local"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	history, err := h.store.History("voice:local")
	if err != nil {
		t.Fatal(err)
	}
	last := history[len(history)-1]
	if last.Role != "tool" || !strings.HasPrefix(last.Content, "sent to Ana") {
		t.Errorf("the history says of the call: %+v", last)
	}
	if !strings.Contains(last.Content, "interrupted") {
		t.Errorf("nothing says the turn ended there: %q", last.Content)
	}
}
