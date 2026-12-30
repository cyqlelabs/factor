package agent

import (
	"context"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/tools"
)

// waitTool waits for the user's yes to one thing.
type waitTool struct {
	agreements *tools.Agreements
	agreed     bool
}

func (*waitTool) Name() string               { return "wait" }
func (*waitTool) Description() string        { return "Wait for a yes." }
func (*waitTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (w *waitTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	w.agreed = len(w.agreements.Waiting(ctx, "the photos")) == 0
	return tools.Text("asked")
}

// On a call Factor placed the first message opens with the goal, in the words of
// whoever set the call up. A yes in there is not the person's.
func TestAYesInWhatTheChannelAddedIsNotTheUsers(t *testing.T) {
	h := newHarness(t)
	w := &waitTool{agreements: tools.NewAgreements()}
	h.registry.Register(w)
	ask := func(ctx context.Context, message string) bool {
		t.Helper()
		h.chat.script = append(h.chat.script, toolCall("wait", nil), final("ok"))
		if _, err := h.loop.ProcessDirectNotice(ctx, message, "phone:+1555", "", "", nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
		return w.agreed
	}
	ask(context.Background(), "hello")
	if ask(channel.WithSaid(context.Background(), "hola"), "yes") {
		t.Error("words the channel put in the message counted as the user's yes")
	}
	if !ask(channel.WithSaid(context.Background(), "sí"), "[a call you placed] sí") {
		t.Error("the user's own yes did not count")
	}
}
