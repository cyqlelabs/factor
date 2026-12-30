package memory

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/tools"
)

// gatedEngine answers a recall with the question itself, once let through.
type gatedEngine struct {
	Noop
	gate  chan struct{}
	asked atomic.Int64
}

func (e *gatedEngine) Healthy() bool { return true }
func (e *gatedEngine) Enabled() bool { return true }

func (e *gatedEngine) Recall(ctx context.Context, query string, _ int, _ float64, _ Scope) ([]Memory, error) {
	e.asked.Add(1)
	select {
	case <-e.gate:
		return []Memory{{ID: query, Content: "about " + query, Confidence: 0.9}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func onCall(session, audience string) context.Context {
	return tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "phone", SessionKey: session, Audience: audience})
}

// waitFor polls until ok, since a lookup finishes on its own time.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("still waiting: %s", what)
		}
	}
}

func TestASpokenQuestionDoesNotWaitForSlowMemory(t *testing.T) {
	eng := &gatedEngine{gate: make(chan struct{})}
	a := NewAmbient(eng, 5, 0.1, 5, 500, 500, nil, SpacePolicy{})
	talkedOver, hangUp := context.WithCancel(onCall("phone:+1", ""))

	started := time.Now()
	if got := a.SpokenMemoryPrompt(talkedOver, nil, "flats"); got != memoryLate {
		t.Errorf("a late lookup said %q", got)
	}
	if waited := time.Since(started); waited > 4*spokenWait {
		t.Errorf("the question waited %v", waited)
	}
	hangUp()

	// While it runs nothing else is looked up in this conversation.
	if got := a.SpokenMemoryPrompt(onCall("phone:+1", ""), nil, "and garages"); got != memoryLate {
		t.Errorf("the next question was given %q", got)
	}
	if n := eng.asked.Load(); n != 1 {
		t.Errorf("%d lookups ran at once", n)
	}

	close(eng.gate)
	waitFor(t, "the lookup of a question that was talked over", func() bool { return a.spokenSlow.Load() })
	started = time.Now()
	if got := a.SpokenMemoryPrompt(onCall("phone:+1", ""), nil, "prices"); !strings.Contains(got, "about ") {
		t.Errorf("what was found late was lost: %q", got)
	}
	if waited := time.Since(started); waited > spokenWait {
		t.Errorf("a machine that was late was waited for %v", waited)
	}
}

func TestASpokenQuestionGetsItsOwnMemoryWhereItIsQuick(t *testing.T) {
	eng := &gatedEngine{gate: make(chan struct{})}
	close(eng.gate)
	a := NewAmbient(eng, 5, 0.1, 5, 500, 500, nil, SpacePolicy{})
	for _, question := range []string{"flats", "garages"} {
		if got := a.SpokenMemoryPrompt(onCall("phone:+1", ""), nil, question); !strings.Contains(got, "about "+question) {
			t.Errorf("asked about %s, was given %q", question, got)
		}
	}
	if got := (*Ambient)(nil).SpokenMemoryPrompt(context.Background(), nil, "q"); got != "" {
		t.Errorf("no memory at all said %q", got)
	}
	if got := a.SpokenMemoryPrompt(onCall("phone:+1", ""), nil, " "); got != "" {
		t.Errorf("a question with no words was given %q", got)
	}
}

// What was found for somebody alone is not read out to the room that walked in
// before the next question, nor to another conversation.
func TestLateMemoryStaysInItsOwnConversation(t *testing.T) {
	eng := &gatedEngine{gate: make(chan struct{})}
	a := NewAmbient(eng, 5, 0.1, 5, 500, 500, nil, SpacePolicy{})
	a.SpokenMemoryPrompt(onCall("voice:local", ""), nil, "my passport")
	close(eng.gate)
	waitFor(t, "the lookup", func() bool { return a.spokenSlow.Load() })
	for _, ctx := range []context.Context{onCall("voice:local", "shared"), onCall("phone:+1", "")} {
		if got := a.SpokenMemoryPrompt(ctx, nil, "hello"); strings.Contains(got, "passport") {
			t.Errorf("one conversation's memory reached another: %q", got)
		}
	}
}
