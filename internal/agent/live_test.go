package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/decision"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
)

// recordedSpeech is a connector's Speech that writes down what it was told.
type recordedSpeech struct {
	mu        sync.Mutex
	stretches []string
	current   strings.Builder
	delivered int
}

func (r *recordedSpeech) Say(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current.WriteString(text)
}

func (r *recordedSpeech) Pause() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stretches = append(r.stretches, r.current.String())
	r.current.Reset()
}

func (r *recordedSpeech) Delivered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delivered++
}

func (r *recordedSpeech) snapshot() ([]string, string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stretches...), r.current.String(), r.delivered
}

// streaming answers a call the way a streaming provider does: the pieces go
// to the stream as they are "written", then the reply comes back whole.
func streaming(resp *provider.Response, pieces ...string) func(*provider.Request) (*provider.Response, error) {
	return func(req *provider.Request) (*provider.Response, error) {
		for _, p := range pieces {
			if req.Stream != nil {
				req.Stream(provider.TextDelta{Text: p})
			}
		}
		return resp, nil
	}
}

func TestAStreamedAnswerIsSaidAsWrittenAndMarkedDelivered(t *testing.T) {
	h := newHarness(t, streaming(&provider.Response{Content: "Hola, ¿qué tal?"}, "Hola, ", "¿qué ", "tal?"))
	speech := &recordedSpeech{}
	ctx := channel.WithSpeech(context.Background(), speech)
	var notes []string
	reply, err := h.loop.ProcessDirectNotice(ctx, "hola", "voice:local", "", "", func(s string) { notes = append(notes, s) })
	if err != nil || reply != "Hola, ¿qué tal?" {
		t.Fatalf("reply %q, err %v", reply, err)
	}
	stretches, open, delivered := speech.snapshot()
	if len(stretches) != 1 || stretches[0] != "Hola, ¿qué tal?" || open != "" {
		t.Errorf("stretches %q, open %q", stretches, open)
	}
	if delivered != 1 {
		t.Errorf("delivered %d times, want 1", delivered)
	}
	if len(notes) != 0 {
		t.Errorf("notes %q: a streamed turn must not be noticed as well", notes)
	}
}

func TestStreamedNarrationReplacesTheNotice(t *testing.T) {
	h := newHarness(t,
		streaming(&provider.Response{Content: "Let me check.", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "probe", Args: map[string]any{"value": "x"}}}}, "Let me "),
		streaming(&provider.Response{Content: "It is x."}, "It is x."),
	)
	speech := &recordedSpeech{}
	ctx := channel.WithSpeech(context.Background(), speech)
	var notes []string
	if _, err := h.loop.ProcessDirectNotice(ctx, "check", "voice:local", "", "", func(s string) { notes = append(notes, s) }); err != nil {
		t.Fatal(err)
	}
	stretches, _, delivered := speech.snapshot()
	// The rest of the narration the stream had not carried yet is said at
	// the end of its call, before the tools run.
	if len(stretches) != 2 || stretches[0] != "Let me check." || stretches[1] != "It is x." {
		t.Errorf("stretches %q", stretches)
	}
	if len(notes) != 0 || delivered != 1 {
		t.Errorf("notes %q delivered %d", notes, delivered)
	}
}

func TestAReplyHeldForTheCompletionCheckIsNotStreamed(t *testing.T) {
	h := newHarness(t,
		toolCall("probe", map[string]any{"value": "x"}),
		streaming(&provider.Response{Content: "Done, I sent it."}, "Done, I sent it."),
	)
	withDecider(h, &fakeBackend{choice: completionVerified, confidence: 0.95}, decision.ModeActive, Policies{Verify: true})
	speech := &recordedSpeech{}
	ctx := channel.WithSpeech(context.Background(), speech)
	reply, err := h.loop.ProcessDirectNotice(ctx, "send it", "voice:local", "", "", nil)
	if err != nil || reply != "Done, I sent it." {
		t.Fatalf("reply %q, err %v", reply, err)
	}
	stretches, open, delivered := speech.snapshot()
	// The first call streamed (and said nothing); the checked one did not.
	if len(stretches) != 1 || stretches[0] != "" || open != "" || delivered != 0 {
		t.Errorf("stretches %q open %q delivered %d", stretches, open, delivered)
	}
	if h.chat.requests[1].Stream != nil {
		t.Error("the call whose reply is checked must not stream")
	}
}

func TestTurnsWithoutSpeechDoNotStream(t *testing.T) {
	h := newHarness(t, final("plain"))
	if _, err := h.loop.ProcessDirectNotice(context.Background(), "hi", "voice:local", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if h.chat.requests[0].Stream != nil {
		t.Error("a turn with no Speech must not ask for a stream")
	}
	if _, err := h.loop.ProcessEphemeral(channel.WithSpeech(context.Background(), &recordedSpeech{}), "check"); err != nil {
		t.Fatal(err)
	}
	if h.chat.requests[1].Stream != nil {
		t.Error("a heartbeat must not stream")
	}
}

func TestLiveCallRetracesAFailedAttemptSilently(t *testing.T) {
	speech := &recordedSpeech{}
	spoke := 0
	c := newLiveCall(speech, func() { spoke++ })
	c.delta(provider.TextDelta{Text: "The weather in "})
	// The call failed and is asked again: the new attempt retraces the
	// words already said, and only what goes beyond them is passed on.
	c.delta(provider.TextDelta{Text: "The weather", Attempt: 1})
	c.delta(provider.TextDelta{Text: "  in Madrid", Attempt: 1})
	c.delta(provider.TextDelta{Text: " is sunny.", Attempt: 1})
	c.finish("The weather in Madrid is sunny.")
	stretches, _, _ := speech.snapshot()
	if len(stretches) != 1 || stretches[0] != "The weather in Madrid is sunny." {
		t.Errorf("stretches %q", stretches)
	}
	if spoke != 3 {
		t.Errorf("spoke %d times", spoke)
	}
}

func TestLiveCallThatDivergesSaysTheReplyFromTheTop(t *testing.T) {
	speech := &recordedSpeech{}
	c := newLiveCall(speech, nil)
	c.delta(provider.TextDelta{Text: "Sure, the "})
	c.delta(provider.TextDelta{Text: "Okay. ", Attempt: 1})
	c.delta(provider.TextDelta{Text: "Here it is.", Attempt: 1})
	if !c.streamed() {
		t.Error("the first attempt's words were passed on")
	}
	c.finish("Okay. Here it is.")
	stretches, _, _ := speech.snapshot()
	if len(stretches) != 1 || stretches[0] != "Sure, the \nOkay. Here it is." {
		t.Errorf("stretches %q", stretches)
	}
}

func TestLiveCallSaysAReplyTheStreamNeverCarried(t *testing.T) {
	speech := &recordedSpeech{}
	c := newLiveCall(speech, nil)
	c.delta(provider.TextDelta{Text: "\n\n  "})
	if c.streamed() {
		t.Error("whitespace is not speech")
	}
	c.finish("Answered from the reasoning field.")
	stretches, _, _ := speech.snapshot()
	if len(stretches) != 1 || stretches[0] != "Answered from the reasoning field." {
		t.Errorf("stretches %q", stretches)
	}
}

func TestContinuation(t *testing.T) {
	cases := []struct {
		said, text, rest string
		ok               bool
	}{
		{"", "Hello", "Hello", true},
		{"Hello", "Hello world", " world", true},
		{"Hel", "Hello", "lo", true},
		{"Hello world", "Hello", "", true},
		{"Hello\nworld", "Hello world!", "!", true},
		{"Hello ", "Hello", "", true},
		{"Hello ", "Hello  world", "world", true},
		{"Hola", "Hello", "", false},
		{"¿Qué", "¿Qué tal?", " tal?", true},
		{"¿Qué", "¿Que tal?", "", false},
	}
	for _, c := range cases {
		rest, ok := continuation(c.said, c.text)
		if rest != c.rest || ok != c.ok {
			t.Errorf("continuation(%q, %q) = %q, %v; want %q, %v", c.said, c.text, rest, ok, c.rest, c.ok)
		}
	}
}

// heldEngine never answers a recall before its turn gives up on it.
type heldEngine struct{ *fakeEngine }

func (heldEngine) Recall(ctx context.Context, _ string, _ int, _ float64, _ memory.Scope) ([]memory.Memory, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Whoever asked out loud hears a slow memory as silence, so the turn starts
// without it. A written turn waits.
func TestASpokenTurnStartsWithoutASlowMemory(t *testing.T) {
	h := newHarness(t)
	ambient := memory.NewAmbient(heldEngine{h.engine}, 5, 0.3, 5, 500, 500, nil, memory.SpacePolicy{})
	ambient.RecallTimeout = 3 * time.Second
	builder := NewContextBuilder(h.loop.cfg, skills.NewLoader(t.TempDir()), ambient)

	spoken := channel.WithSpeech(context.Background(), &recordedSpeech{})
	started := time.Now()
	if got := builder.TurnContext(spoken, nil, "hola", 0); !strings.Contains(got, "still being looked up") {
		t.Errorf("a spoken turn was told %q", got)
	}
	if waited := time.Since(started); waited >= ambient.RecallTimeout {
		t.Errorf("a spoken turn waited %v", waited)
	}
	if got := builder.TurnContext(context.Background(), nil, "hola", 0); !strings.Contains(got, "could not be consulted") {
		t.Errorf("a written turn was told %q", got)
	}
}

// goodbye answers for the whole turn, as the phone's hang-up tool does.
type goodbye struct{ ended int }

func (*goodbye) Name() string               { return "goodbye" }
func (*goodbye) Description() string        { return "ends the turn" }
func (*goodbye) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (g *goodbye) Execute(context.Context, map[string]any) *tools.Result {
	return &tools.Result{ForLLM: "Said.", Reply: "Chau.", Ended: func() { g.ended++ }}
}

func TestAToolThatAnswersEndsTheTurn(t *testing.T) {
	leave := provider.ToolCall{ID: "c1", Name: "goodbye"}
	for name, c := range map[string]struct {
		beside    string
		calls     []provider.ToolCall
		reply     string
		ended     int
		delivered int
		recorded  string
	}{
		"alone":                {"", []provider.ToolCall{leave}, "Chau.", 1, 0, "assistant tool assistant"},
		"said beside the call": {"¡Chau, que descanses!", []provider.ToolCall{leave}, "¡Chau, que descanses!", 1, 1, "assistant tool"},
		"after something else": {"Lo anoto.", []provider.ToolCall{{ID: "c0", Name: "probe", Args: map[string]any{"value": "x"}}, leave}, "Chau.", 1, 0, "assistant tool tool assistant"},
		"beside a failed call": {"", []provider.ToolCall{{ID: "c0", Name: "missing"}, leave}, "No pude.", 0, 1, "assistant tool tool assistant"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, streaming(&provider.Response{Content: c.beside, ToolCalls: c.calls}, c.beside), final("No pude."))
			tool := &goodbye{}
			h.registry.Register(tool)
			speech := &recordedSpeech{}
			reply, err := h.loop.ProcessDirectNotice(channel.WithSpeech(context.Background(), speech), "chau", "phone:+15550001111", "", "", nil)
			if err != nil || reply != c.reply {
				t.Fatalf("reply %q, err %v, want %q", reply, err, c.reply)
			}
			if _, _, delivered := speech.snapshot(); delivered != c.delivered || tool.ended != c.ended {
				t.Errorf("delivered %d and ended %d, want %d and %d", delivered, tool.ended, c.delivered, c.ended)
			}
			history, err := h.store.History("phone:+15550001111")
			if err != nil {
				t.Fatal(err)
			}
			var roles []string
			for _, msg := range history[1:] {
				roles = append(roles, msg.Role)
			}
			if got := strings.Join(roles, " "); got != c.recorded {
				t.Errorf("recorded %q, want %q", got, c.recorded)
			}
		})
	}
}
