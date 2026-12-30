package speakers

import (
	"context"
	"testing"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Somebody Factor telephoned may leave their own voice and touch no other.
func TestToolLetsAGuestSaveOnlyTheirOwnVoice(t *testing.T) {
	store := load(t.TempDir())
	saved := store.Enroll(Reading{Embedding: vec(1, 0, 0)})
	tool := &Tool{Store: store}
	guest := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "phone", Audience: tools.AudienceGuest})

	for _, args := range []map[string]any{
		{"action": "list"},
		{"action": "rename", "name": saved, "new_name": "Mallory"},
		{"action": "forget", "name": saved},
	} {
		if res := tool.Execute(guest, args); !res.IsError {
			t.Errorf("a guest was allowed %v: %s", args, res.ForLLM)
		}
	}
	if left := store.List(); len(left) != 1 || left[0].Name != saved {
		t.Errorf("a guest changed the saved voices: %+v", left)
	}

	voice := &introduced{}
	ctx := channel.WithTalker(guest, voice)
	if res := tool.Execute(ctx, map[string]any{"action": "introduce", "name": "Marta"}); res.IsError || voice.name != "Marta" {
		t.Errorf("a guest could not save their voice: %+v", res)
	}
	if res := tool.Execute(context.Background(), map[string]any{"action": "list"}); res.IsError {
		t.Errorf("the user was refused: %s", res.ForLLM)
	}
}

type introduced struct{ name string }

func (*introduced) Describe() string { return "" }
func (*introduced) Name() string     { return "" }
func (i *introduced) Introduce(name string) (string, error) {
	i.name = name
	return "saved", nil
}
