package memory

import (
	"context"
	"slices"
	"testing"

	"github.com/cyqlelabs/factor/internal/tools"
)

func TestGuestSpace(t *testing.T) {
	p, err := NewSpacePolicy("origin", "main", "system", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if sc, ok := p.Scope("a2a", "ana:1", tools.AudienceGuest); ok || sc.Space != "" {
		t.Errorf("a guest recalled with no guest space: %+v", sc)
	}
	g, err := p.WithGuest("guest")
	if err != nil {
		t.Fatal(err)
	}
	// Each guest has a space of its own, the same in every conversation.
	sc, ok := g.Scope("a2a", "ana:1", tools.AudienceGuest)
	if !ok || sc.Space != "guest:ana" || !slices.Equal(sc.ReadSpaces, []string{"guest:ana"}) {
		t.Errorf("guest scope %+v", sc)
	}
	if again, _ := g.Scope("a2a", "ana:2", tools.AudienceGuest); again.Space != sc.Space {
		t.Errorf("another conversation of the same guest got %+v", again)
	}
	if other, _ := g.Scope("a2a", "bob:1", tools.AudienceGuest); other.Space != "guest:bob" {
		t.Errorf("another guest got %+v", other)
	}
	// A turn that cannot say which guest it is for has no memory at all.
	for _, turn := range [][2]string{{"a2a", ""}, {"a2a", ":1"}, {"job", "j1"}} {
		if sc, ok := g.Scope(turn[0], turn[1], tools.AudienceGuest); ok {
			t.Errorf("%v was given %+v", turn, sc)
		}
	}
	// Somebody Factor telephoned is not another agent's guest: one is not to
	// recall what the other said.
	if sc, ok := g.Scope("phone", "+15550001111:1", tools.AudienceGuest); ok || sc.Space != "" {
		t.Errorf("somebody on the phone was given the swarm guests' memory: %+v", sc)
	}
	for _, clash := range []string{"main", "system", "shared"} {
		if _, err := p.WithGuest(clash); err == nil {
			t.Errorf("guest space %q shared with another", clash)
		}
	}
	single, _ := NewSpacePolicy("single", "main", "system", "")
	if _, ok := single.Scope("a2a", "ana:1", tools.AudienceGuest); ok {
		t.Error("a single-space engine served a guest")
	}
}

// Naming a space is no way around the one a guest has: the deliberate tools
// take a space argument, and another guest's is as closed as the user's own.
func TestGuestCannotNameAnotherSpace(t *testing.T) {
	g, _ := (SpacePolicy{Strategy: "origin", Main: "main", System: "system", Shared: "shared"}).WithGuest("guest")
	ctx := tools.WithToolContext(context.Background(),
		tools.ToolContext{Channel: "a2a", ChatID: "ana:1", Audience: tools.AudienceGuest})
	engine := newScopeEngine()
	for _, tool := range NewTools(engine, g)[:3] {
		args := map[string]any{"content": "x", "query": "x"}
		for _, space := range []string{"main", "shared", "system", "guest", "guest:bob"} {
			args["space"] = space
			if res := tool.Execute(ctx, args); !res.IsError {
				t.Errorf("%s reached %q for a guest", tool.Name(), space)
			}
		}
		args["space"] = "guest:ana"
		if res := tool.Execute(ctx, args); res.IsError {
			t.Errorf("%s refused a guest its own space: %s", tool.Name(), res.ForLLM)
		}
		delete(args, "space")
		if res := tool.Execute(ctx, args); res.IsError {
			t.Errorf("%s refused a guest: %s", tool.Name(), res.ForLLM)
		}
	}
	if engine.forgotSpace != "guest:ana" || engine.remembered[0].Space != "guest:ana" || engine.remembered[1].Space != "guest:ana" ||
		!slices.Equal(engine.recallScope.ReadSpaces, []string{"guest:ana"}) {
		t.Errorf("the engine was asked for %+v %+v %q", engine.remembered, engine.recallScope, engine.forgotSpace)
	}
}

func TestGuestWithoutASpaceWritesNothing(t *testing.T) {
	p, _ := NewSpacePolicy("origin", "main", "system", "shared")
	tc := tools.ToolContext{Channel: "a2a", Audience: tools.AudienceGuest}
	ctx := tools.WithToolContext(context.Background(), tc)
	if _, refusal := requestedSpace(ctx, routing{}, p, map[string]any{}); refusal == nil {
		t.Error("a guest with no space was given the default one")
	}
}

// routing is an engine that routes spaces and writes main by default.
type routing struct{ Engine }

func (routing) SpaceSupport() (bool, string) { return true, "main" }
