package speakers

import (
	"context"
	"strings"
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

// Somebody only another model knew is named as somebody to introduce again,
// whether or not this one knows anybody yet.
func TestToolListsWhoHasToBeIntroducedAgain(t *testing.T) {
	store := load(t.TempDir())
	list := func() string {
		return (&Tool{Store: store}).Execute(context.Background(), map[string]any{"action": "list"}).ForLLM
	}
	store.UseModel("model-a")
	store.Enroll(Reading{Embedding: vec(1, 0, 0)})
	if err := store.Rename("speaker-1", "Ana"); err != nil {
		t.Fatal(err)
	}
	if got := list(); strings.Contains(got, "introduced again") {
		t.Errorf("somebody who is known was asked for: %s", got)
	}
	store.UseModel("model-b")
	if got := list(); !strings.Contains(got, "introduced again: Ana") {
		t.Errorf("before anybody is known: %s", got)
	}
	store.Enroll(Reading{Embedding: vec(0, 1, 0)})
	if got := list(); !strings.Contains(got, "introduced again: Ana") || !strings.Contains(got, "speaker-2") {
		t.Errorf("once somebody is: %s", got)
	}
}

type introduced struct{ name string }

func (*introduced) Describe() string { return "" }
func (*introduced) Name() string     { return "" }
func (i *introduced) Introduce(_ context.Context, name string) (string, error) {
	i.name = name
	return "saved", nil
}
