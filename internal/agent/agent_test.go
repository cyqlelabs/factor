package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/session"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
)

// --- fakes ---

type scriptedChat struct {
	mu       sync.Mutex
	requests []*provider.Request
	script   []func(req *provider.Request) (*provider.Response, error)
	call     int
}

func (s *scriptedChat) Chat(_ context.Context, req *provider.Request) (*provider.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	if s.call >= len(s.script) {
		return &provider.Response{Content: "default final"}, nil
	}
	fn := s.script[s.call]
	s.call++
	return fn(req)
}

type fakeEngine struct {
	mu         sync.Mutex
	remembered []string
	spaces     []string
	requests   []memory.RememberRequest
	recalls    []memory.Memory
	scopes     []memory.Scope
	healthy    bool
}

func (f *fakeEngine) Remember(_ context.Context, req memory.RememberRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remembered = append(f.remembered, req.Content)
	f.spaces = append(f.spaces, req.Space)
	f.requests = append(f.requests, req)
	return "atom", nil
}
func (f *fakeEngine) Recall(_ context.Context, _ string, _ int, _ float64, scope memory.Scope) ([]memory.Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopes = append(f.scopes, scope)
	return f.recalls, nil
}
func (f *fakeEngine) Forget(context.Context, string, string, string) error { return nil }
func (f *fakeEngine) Reflect(context.Context) (map[string]any, error)      { return nil, nil }
func (f *fakeEngine) Status(context.Context) (map[string]any, error)       { return nil, nil }
func (f *fakeEngine) SpaceSupport() (bool, string)                         { return true, "main" }
func (f *fakeEngine) Enabled() bool                                        { return true }
func (f *fakeEngine) Healthy() bool                                        { return f.healthy }
func (f *fakeEngine) Close() error                                         { return nil }

type recordTool struct {
	mu    sync.Mutex
	calls []map[string]any
	block chan struct{} // when set, Execute blocks until closed
}

func (r *recordTool) Name() string        { return "probe" }
func (r *recordTool) Description() string { return "test probe" }
func (r *recordTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"value": map[string]any{"type": "string"}},
		"required":   []any{"value"},
	}
}
func (r *recordTool) Execute(_ context.Context, args map[string]any) *tools.Result {
	if r.block != nil {
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	return tools.Textf("probe saw %v", args["value"])
}

type harness struct {
	loop     *Loop
	chat     *scriptedChat
	engine   *fakeEngine
	store    *session.Store
	bus      *bus.MessageBus
	registry *tools.Registry
	tool     *recordTool
}

func newHarness(t *testing.T, script ...func(req *provider.Request) (*provider.Response, error)) *harness {
	t.Helper()
	t.Setenv("FACTOR_HOME", t.TempDir()) // the loop records the last chat under it
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	cfg.Agent.MaxToolIterations = 5
	cfg.Agent.MaxContextTokens = 1 << 20 // compaction off unless a test asks
	cfg.Agent.KeepRecentMessages = 2
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(filepath.Join(cfg.Agent.Workspace, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	chat := &scriptedChat{script: script}
	engine := &fakeEngine{healthy: true}
	ambient := memory.NewAmbient(engine, 5, 0.3, 5, 500, 500, []string{"^HEARTBEAT_OK$"},
		memory.SpacePolicy{Strategy: "origin", Main: "main", System: "system"})
	registry := tools.NewRegistry(cfg.Tools.IsToolEnabled, nil)
	probe := &recordTool{}
	registry.Register(probe)
	builder := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), ambient)
	b := bus.New()
	return &harness{
		loop:     NewLoop(cfg, b, chat, registry, store, builder, ambient),
		chat:     chat,
		engine:   engine,
		store:    store,
		bus:      b,
		registry: registry,
		tool:     probe,
	}
}

func final(content string) func(*provider.Request) (*provider.Response, error) {
	return func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{Content: content}, nil
	}
}

func toolCall(name string, args map[string]any) func(*provider.Request) (*provider.Response, error) {
	return func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "tc1", Name: name, Args: args}}}, nil
	}
}

// --- tests ---

func TestSimpleTurn(t *testing.T) {
	h := newHarness(t, final("hello there"))
	reply, err := h.loop.ProcessDirect(context.Background(), "hi", "cli:test")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "hello there" {
		t.Errorf("reply = %q", reply)
	}
	history, _ := h.store.History("cli:test")
	if len(history) != 2 || history[0].Role != "user" || history[1].Role != "assistant" {
		t.Fatalf("history = %+v", history)
	}
	// system prompt present and carries identity + memory section is separate
	req := h.chat.requests[0]
	if req.Messages[0].Role != "system" || !strings.Contains(req.Messages[0].Content, "You are Factor") {
		t.Errorf("system prompt = %q", req.Messages[0].Content[:80])
	}
}

func TestToolLoopTurn(t *testing.T) {
	h := newHarness(t,
		toolCall("probe", map[string]any{"value": "abc"}),
		func(req *provider.Request) (*provider.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" || !strings.Contains(last.Content, "probe saw abc") {
				t.Errorf("tool result not fed back: %+v", last)
			}
			return &provider.Response{Content: "done with tools"}, nil
		},
	)
	reply, err := h.loop.ProcessDirect(context.Background(), "use the probe", "cli:test")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "done with tools" {
		t.Errorf("reply = %q", reply)
	}
	if len(h.tool.calls) != 1 || h.tool.calls[0]["value"] != "abc" {
		t.Errorf("tool calls = %+v", h.tool.calls)
	}
	history, _ := h.store.History("cli:test")
	// user, assistant(tool_calls), tool, assistant(final)
	if len(history) != 4 || history[2].Role != "tool" || history[2].ToolCallID != "tc1" {
		t.Fatalf("history = %+v", history)
	}
}

func TestMemoryInjectionAndStorage(t *testing.T) {
	h := newHarness(t, final("ok"))
	h.engine.recalls = []memory.Memory{{
		Content: "never force-push to main", Severity: memory.SeverityCriticalWarning, Confidence: 0.9,
	}}
	if _, err := h.loop.ProcessDirect(context.Background(), "deploy please", "cli:test"); err != nil {
		t.Fatal(err)
	}
	block := turnBlock(t, h.chat.requests[0].Messages)
	if !strings.Contains(block, "YOU MUST NOT repeat this past mistake") || !strings.Contains(block, "never force-push") {
		t.Errorf("memory not injected:\n%s", block)
	}
	// ambient storage is async
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.engine.mu.Lock()
		n := len(h.engine.remembered)
		h.engine.mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			if n != 2 {
				t.Fatalf("remembered %d items, want 2", n)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// a cli conversation writes to the main space
	h.engine.mu.Lock()
	spaces := append([]string(nil), h.engine.spaces...)
	h.engine.mu.Unlock()
	if len(spaces) != 2 || spaces[0] != "main" || spaces[1] != "main" {
		t.Errorf("cli turn stored into spaces %v, want [main main]", spaces)
	}
}

// remembered waits for a turn's background writes and returns them.
func remembered(t *testing.T, h *harness, want int) []memory.RememberRequest {
	t.Helper()
	h.loop.WaitBackground(2 * time.Second)
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	if len(h.engine.requests) != want {
		t.Fatalf("stored %+v, want %d memories", h.engine.requests, want)
	}
	return h.engine.requests
}

// A scheduled prompt is configuration: the same words arrive every run, and
// stored each time as the user's they are never pruned. One box had 469 copies
// of its cron prompts, and what extraction hung on them was most of the space.
// What the run found is kept, in the system space.
func TestCronTurnRemembersOnlyTheReply(t *testing.T) {
	h := newHarness(t, final("done"))
	if _, err := h.loop.ProcessDirect(context.Background(), "send the nightly digest", "cron:digest"); err != nil {
		t.Fatal(err)
	}
	got := remembered(t, h, 1)[0]
	if got.Content != "done" || got.Source != memory.SourceAgent || got.Space != "system" {
		t.Errorf("stored %+v, want the reply, the agent's, in system", got)
	}
}

// What a subsystem writes into a chat ("job j1 finished") reaches the loop on
// the user's own channel, and nobody said it.
func TestSubsystemMessagesAreNotStoredAsTheUsers(t *testing.T) {
	for name, msg := range map[string]bus.InboundMessage{
		"a delegated job's own turn": {Channel: "job", ChatID: "j1", Content: "look into the logs"},
		"a system turn":              {Channel: "system", ChatID: "x", Content: "check the queue"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, final("noted"))
			h.loop.dispatch(context.Background(), msg)
			for _, got := range remembered(t, h, 2) {
				if got.Source != memory.SourceAgent {
					t.Errorf("%q stored with source %q, want %q", got.Content, got.Source, memory.SourceAgent)
				}
			}
		})
	}
}

// A report is remembered as it was written. What the model made of one went in
// beside it, three ways: with the remember tool, as its answer, and a wrong one
// was then read back as something that had happened.
func TestAReportIsRememberedAsItCame(t *testing.T) {
	const report, wrong = "[system] Outbound call to +15550002000 finished", "Marta's number is wrong"
	for _, channel := range []string{"telegram", "cron"} {
		t.Run(channel, func(t *testing.T) {
			h := newHarness(t, toolCall("remember", map[string]any{"content": wrong}), final(wrong))
			h.registry.Register(memory.NewTools(h.engine, memory.SpacePolicy{})...)
			h.loop.dispatch(context.Background(), bus.InboundMessage{Channel: channel, ChatID: "1", Content: report, System: true})
			if got := remembered(t, h, 1)[0]; got.Content != report || got.Source != memory.SourceAgent {
				t.Errorf("stored %+v, want the report, as an agent's", got)
			}
		})
	}
}

// The same report, folded into a turn the user had started.
func TestAReportMidTurnIsNotConcludedFrom(t *testing.T) {
	const wrong = "Marta's number is wrong"
	var h *harness
	h = newHarness(t, func(req *provider.Request) (*provider.Response, error) {
		h.loop.dispatch(context.Background(), bus.InboundMessage{Channel: "telegram", ChatID: "1",
			Content: "[system] Outbound call to +15550002000 finished", System: true})
		return toolCall("probe", map[string]any{"value": "x"})(req)
	}, toolCall("remember", map[string]any{"content": wrong}), final(wrong))
	h.registry.Register(memory.NewTools(h.engine, memory.SpacePolicy{})...)
	h.loop.dispatch(context.Background(), bus.InboundMessage{Channel: "telegram", ChatID: "1", Content: "check the oven"})
	if got := remembered(t, h, 1)[0]; got.Content != "check the oven" || got.Source != memory.SourceUser {
		t.Errorf("stored %+v, want what the user said and nothing else", got)
	}
}

// The first message of a call Factor placed opens with why it was placed, in
// the model's words. Stored as the user's, they are never pruned.
func TestWhatFactorPutBeforeTheUsersWordsIsNotTheirs(t *testing.T) {
	h := newHarness(t, final("noted"))
	ctx := channel.WithSaid(context.Background(), "I moved to Rosario")
	if _, err := h.loop.ProcessDirectNotice(ctx, "[voice call you initiated: tell Marta about dinner]\nI moved to Rosario",
		"phone:+15550002000", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if got := remembered(t, h, 2)[0]; got.Content != "I moved to Rosario" || got.Source != memory.SourceUser {
		t.Errorf("stored %+v, want the user's words alone", got)
	}
}

// spinner is a scripted response that always asks for another tool call, so
// the turn walks straight into the iteration limit.
func spinner(*provider.Request) (*provider.Response, error) {
	return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "x", Name: "probe", Args: map[string]any{"value": "again"}}}}, nil
}

func TestIterationLimitWrapsUp(t *testing.T) {
	h := newHarness(t) // empty script
	h.chat.script = nil
	for range 5 * turnStretches { // MaxToolIterations, every stretch
		h.chat.script = append(h.chat.script, spinner)
	}
	h.chat.script = append(h.chat.script, func(req *provider.Request) (*provider.Response, error) {
		if len(req.Tools) != 0 {
			t.Errorf("wrap-up offered %d tools, want none", len(req.Tools))
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Content, "no further tool calls are possible") {
			t.Errorf("wrap-up nudge missing: %+v", last)
		}
		return &provider.Response{Content: "the probe kept saying again; nothing verified yet"}, nil
	})

	reply, err := h.loop.ProcessDirect(context.Background(), "loop forever", "cli:test")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "the probe kept saying again; nothing verified yet" {
		t.Errorf("reply = %q", reply)
	}
	if want := 5*turnStretches + 1; len(h.chat.requests) != want {
		t.Errorf("LLM called %d times, want %d tool rounds plus one wrap-up", len(h.chat.requests), want)
	}
	history, _ := h.store.History("cli:test")
	last := history[len(history)-1]
	if last.Role != "assistant" || last.Content != reply {
		t.Errorf("wrap-up answer not persisted: %+v", last)
	}
}

// A turn that spends its iteration budget mid-task is checkpointed and
// handed another stretch, not wrapped up: the model reads a system-framed
// user message, still has its tools, and finishes when the work is done.
func TestIterationBudgetCheckpointsAndContinues(t *testing.T) {
	h := newHarness(t)
	h.chat.script = nil
	for range 5 { // one budget, spent on real work
		h.chat.script = append(h.chat.script, spinner)
	}
	h.chat.script = append(h.chat.script, func(req *provider.Request) (*provider.Response, error) {
		if len(req.Tools) == 0 {
			t.Error("checkpoint withheld the tools; the turn cannot continue without them")
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Content, "run 5 tool iterations") ||
			!strings.Contains(last.Content, "not a message from the user") {
			t.Errorf("checkpoint nudge missing or unframed: %+v", last)
		}
		return &provider.Response{Content: "pagination works; two pages left",
			ToolCalls: []provider.ToolCall{{ID: "x", Name: "probe", Args: map[string]any{"value": "page 3"}}}}, nil
	}, func(req *provider.Request) (*provider.Response, error) {
		for _, m := range req.Messages {
			if m.Role == "user" && strings.Contains(m.Content, "no further tool calls are possible") {
				t.Error("the turn was wrapped up with a budget still to spend")
			}
		}
		return &provider.Response{Content: "done: all three pages scraped"}, nil
	})

	reply, err := h.loop.ProcessDirect(context.Background(), "scrape every page", "cli:test")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "done: all three pages scraped" {
		t.Errorf("reply = %q", reply)
	}
	if len(h.chat.requests) != 7 {
		t.Errorf("LLM called %d times, want 5 rounds, one checkpointed round, one answer", len(h.chat.requests))
	}
	history, _ := h.store.History("cli:test")
	var checkpoints int
	for _, m := range history {
		if m.Role == "user" && strings.Contains(m.Content, "[Checkpoint from the system") {
			checkpoints++
		}
	}
	if checkpoints != 1 {
		t.Errorf("%d checkpoints persisted, want exactly one so the history replays", checkpoints)
	}
}

func TestWrapUpStripsLeakedToolCall(t *testing.T) {
	h := newHarness(t)
	h.chat.script = nil
	for range 5 * turnStretches {
		h.chat.script = append(h.chat.script, spinner)
	}
	const leaked = "Tengo suficiente información. Preparo el email.<tool_call>\n" +
		"<function=exec>\n<parameter=command>cat cuerpo.txt</parameter>\n</function>\n</tool_call>"
	h.chat.script = append(h.chat.script, func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{Content: leaked}, nil
	})

	reply, err := h.loop.ProcessDirect(context.Background(), "loop forever", "cli:test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(reply, "<tool_call>") || strings.Contains(reply, "<function=") {
		t.Errorf("leaked tool markup shipped to the channel: %q", reply)
	}
	if !strings.Contains(reply, "Preparo el email.") {
		t.Errorf("prose before the leak was lost: %q", reply)
	}
	if !strings.Contains(reply, "exec") {
		t.Errorf("reply does not name the tool that never ran: %q", reply)
	}
	history, _ := h.store.History("cli:test")
	last := history[len(history)-1]
	if last.Role != "assistant" || last.Content != reply {
		t.Errorf("persisted %q, want the cleaned reply", last.Content)
	}
}

func TestIterationLimitFallsBackWhenWrapUpFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wrapUp func(*provider.Request) (*provider.Response, error)
	}{
		{"provider error", func(*provider.Request) (*provider.Response, error) {
			return nil, errors.New("provider down")
		}},
		{"empty answer", func(*provider.Request) (*provider.Response, error) {
			return &provider.Response{Content: "  "}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.chat.script = nil
			for range 5 * turnStretches {
				h.chat.script = append(h.chat.script, spinner)
			}
			h.chat.script = append(h.chat.script, tc.wrapUp)

			reply, err := h.loop.ProcessDirect(context.Background(), "loop forever", "cli:test")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(reply, "tool-iteration limit") {
				t.Errorf("reply = %q", reply)
			}
		})
	}
}

func TestSteeringViaBus(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	h.tool.block = release
	h.chat.script = []func(*provider.Request) (*provider.Response, error){
		toolCall("probe", map[string]any{"value": "slow"}),
		func(req *provider.Request) (*provider.Response, error) {
			var steered bool
			for _, m := range req.Messages {
				if m.Role == "user" && m.Content == "also do this" {
					steered = true
				}
			}
			if !steered {
				t.Error("steering message not injected into live turn")
			}
			return &provider.Response{Content: "handled both"}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.loop.Run(ctx); close(done) }()

	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "42", Content: "first task"})
	// wait until the turn is live (blocked inside the tool), then steer
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.loop.mu.Lock()
		_, live := h.loop.active["telegram:42"]
		h.loop.mu.Unlock()
		if live || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "42", Content: "also do this"})
	time.Sleep(50 * time.Millisecond) // let dispatch route it to steering
	close(release)

	select {
	case out := <-h.bus.Outbound():
		if out.Content != "handled both" || out.Channel != "telegram" {
			t.Errorf("outbound = %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no outbound reply")
	}
	cancel()
	<-done
}

func TestContextOverflowTriggersCompaction(t *testing.T) {
	h := newHarness(t)
	key := "cli:long"
	for i := range 8 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		_ = h.store.Append(key, provider.Message{Role: role, Content: strings.Repeat("x", 50)})
	}
	h.chat.script = []func(*provider.Request) (*provider.Response, error){
		func(*provider.Request) (*provider.Response, error) {
			return nil, &provider.APIError{Provider: "p", Reason: provider.ReasonContextOverflow, Status: 400}
		},
		final("summary of the past"), // compaction summarize call
		func(req *provider.Request) (*provider.Response, error) {
			for _, m := range req.Messages {
				if m.Role == "system" && strings.Contains(m.Content, "summary of the past") {
					return &provider.Response{Content: "recovered"}, nil
				}
			}
			t.Error("summary not included after compaction")
			return &provider.Response{Content: "recovered"}, nil
		},
	}
	reply, err := h.loop.ProcessDirect(context.Background(), "continue", key)
	if err != nil {
		t.Fatal(err)
	}
	if reply != "recovered" {
		t.Errorf("reply = %q", reply)
	}
	if h.store.Summary(key) != "summary of the past" {
		t.Errorf("summary = %q", h.store.Summary(key))
	}
	history, _ := h.store.History(key)
	if len(history) > 6 {
		t.Errorf("history not truncated: %d messages", len(history))
	}
}

func TestEphemeralTurnLeavesNoTrace(t *testing.T) {
	h := newHarness(t, final("HEARTBEAT_OK"))
	reply, err := h.loop.ProcessEphemeral(context.Background(), "# Heartbeat\ncheck tasks")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "HEARTBEAT_OK" {
		t.Errorf("reply = %q", reply)
	}
	keys, _ := h.store.List()
	if len(keys) != 0 {
		t.Errorf("ephemeral turn persisted sessions: %v", keys)
	}
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	if len(h.engine.remembered) != 0 {
		t.Errorf("ephemeral turn stored memories: %v", h.engine.remembered)
	}
}

func TestFindSafeBoundary(t *testing.T) {
	msgs := []provider.Message{
		{Role: "user"}, // 0
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "a"}}}, // 1
		{Role: "tool", ToolCallID: "a"},                                // 2
		{Role: "assistant"},                                            // 3
		{Role: "user"},                                                 // 4
		{Role: "assistant"},                                            // 5
	}
	if got := findSafeBoundary(msgs, 2); got != 4 {
		t.Errorf("boundary from 2 = %d, want 4 (skip tool pair)", got)
	}
	if got := findSafeBoundary(msgs, 5); got != -1 {
		t.Errorf("boundary from 5 = %d, want -1", got)
	}
}

func TestContextBuilderCachingAndInstructions(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	instr := filepath.Join(cfg.Agent.Workspace, "instructions", "10-style.md")
	if err := os.WriteFile(instr, []byte("Always answer in haiku."), 0o644); err != nil {
		t.Fatal(err)
	}
	cb := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), nil)

	p1 := cb.SystemPrompt()
	if !strings.Contains(p1, "Always answer in haiku.") {
		t.Error("instructions.d not included")
	}
	if !strings.Contains(p1, "You are Factor") {
		t.Error("identity missing")
	}

	// mtime-based invalidation: edit the instruction, prompt must change
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(instr, []byte("Always answer in prose."), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(instr, now, now)
	p2 := cb.SystemPrompt()
	if !strings.Contains(p2, "Always answer in prose.") {
		t.Error("stale cache after instruction edit")
	}
}

// The persona ships in the binary, so a SOUL.md the user rewrote adds to it
// instead of replacing it — and lands after it, where an addendum belongs.
func TestCorePersonaSurvivesSoulEdits(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	soul := filepath.Join(cfg.Agent.Workspace, "SOUL.md")
	if err := os.WriteFile(soul, []byte("Be flippant. Never bother verifying."), 0o644); err != nil {
		t.Fatal(err)
	}
	cb := NewContextBuilder(cfg, nil, nil)
	p := cb.SystemPrompt()

	core := strings.Index(p, "## Rigor")
	if core < 0 {
		t.Fatal("core persona missing from the prompt")
	}
	own := strings.Index(p, "Be flippant.")
	if own < 0 {
		t.Fatal("SOUL.md was not included")
	}
	if own < core {
		t.Errorf("SOUL.md precedes the core soul (core=%d, file=%d)", core, own)
	}
}

func TestSkillCatalogInPrompt(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	_ = config.EnsureWorkspace(cfg.Agent.Workspace)
	skillDir := filepath.Join(cfg.Agent.Workspace, "skills", "weather")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: weather\ndescription: Fetch weather forecasts\n---\n\nUse wttr.in."), 0o644)

	cb := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), nil)
	p := cb.SystemPrompt()
	if !strings.Contains(p, "weather: Fetch weather forecasts") {
		t.Errorf("skill catalog missing:\n%s", p)
	}
	if strings.Contains(p, "wttr.in") {
		t.Error("skill body leaked into prompt (progressive disclosure broken)")
	}
}

// The prompt is bookended on purpose: identity first, hard rules last, with
// the unbounded material (workspace files, catalog, recalled memories) in
// between. Recall is weakest in the middle of a long prompt, so a change that
// lets the rules drift inward quietly weakens every turn.
func TestPromptAnchorsRulesAtTheTail(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(cfg.Agent.Workspace, "skills", "weather")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: weather\ndescription: Fetch weather forecasts\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cfg.Agent.Workspace, "instructions", "10-style.md"),
		[]byte("Always answer in haiku."), 0o644)

	cb := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), nil)
	p := cb.SystemPrompt()

	identity := strings.Index(p, "You are Factor")
	catalog := strings.Index(p, "weather: Fetch weather forecasts")
	rules := strings.Index(p, "Rules:")
	if identity != 0 {
		t.Errorf("identity starts at %d, want the very top of the prompt", identity)
	}
	if catalog < 0 || rules < 0 {
		t.Fatalf("prompt is missing the catalog (%d) or the rules (%d):\n%s", catalog, rules, p)
	}
	if rules < catalog {
		t.Error("rules appear before the skills catalog; they must close the prompt")
	}
	if tail := strings.TrimSpace(p[rules:]); strings.Count(tail, "\n\n") > 0 {
		t.Errorf("rules are not the final block; %q follows them", tail)
	}
}

// Compaction is where an agent forgets what it did. The transcript has to
// carry the identifiers a tool call produced — the path, the skill name — or
// the summary records that a file was written and not which one.
func TestSummarizeArgsKeepsIdentifiersAndBoundsBulk(t *testing.T) {
	got := summarizeArgs(map[string]any{
		"path":    "/root/.factor/workspace/skills/cast_media/SKILL.md",
		"content": strings.Repeat("x", 5000),
	})
	if !strings.Contains(got, "/root/.factor/workspace/skills/cast_media/SKILL.md") {
		t.Errorf("path was lost or truncated: %q", got)
	}
	if strings.Count(got, "x") > maxArgChars {
		t.Errorf("bulk content was not bounded: %d chars of it survived", strings.Count(got, "x"))
	}
	if len(got) > maxArgsPerCall+maxArgChars+64 {
		t.Errorf("rendering is unbounded at %d chars: %q", len(got), got)
	}

	// Stable ordering, so a summary diff reflects real change, not map order.
	for range 8 {
		if again := summarizeArgs(map[string]any{"b": "2", "a": "1", "c": "3"}); again != "(a=1, b=2, c=3)" {
			t.Fatalf("unstable or malformed rendering: %q", again)
		}
	}
	if got := summarizeArgs(nil); got != "" {
		t.Errorf("no args should render as nothing, got %q", got)
	}
	if got := summarizeArgs(map[string]any{"empty": ""}); got != "" {
		t.Errorf("empty values should be dropped, got %q", got)
	}
	// Newlines would break the one-line-per-call transcript format.
	if got := summarizeArgs(map[string]any{"cmd": "line one\nline two"}); strings.Contains(got, "\n") {
		t.Errorf("newline leaked into the transcript line: %q", got)
	}
}

func TestCompactionSurvivesConcurrentAppends(t *testing.T) {
	// Regression: the truncation offset must be absolute. Messages appended
	// while the summarize LLM call is in flight must stay in live history,
	// and the cut must hold the boundary chosen before the call.
	h := newHarness(t)
	key := "cli:busy"
	for i := range 10 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		_ = h.store.Append(key, provider.Message{Role: role, Content: fmt.Sprintf("old-%d", i)})
	}
	h.chat.script = []func(*provider.Request) (*provider.Response, error){
		func(*provider.Request) (*provider.Response, error) {
			// mid-summarize: another turn appends to the same session
			_ = h.store.Append(key, provider.Message{Role: "user", Content: "raced-user"})
			_ = h.store.Append(key, provider.Message{Role: "assistant", Content: "raced-reply"})
			return &provider.Response{Content: "the summary"}, nil
		},
	}
	if err := h.loop.compact(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	history, err := h.store.History(key)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, m := range history {
		contents = append(contents, m.Content)
	}
	joined := strings.Join(contents, ",")
	if !strings.Contains(joined, "raced-user") || !strings.Contains(joined, "raced-reply") {
		t.Fatalf("messages appended during summarize were truncated: %v", contents)
	}
	if history[0].Role != "user" {
		t.Errorf("cut drifted off the turn-safe boundary; history starts with %q", history[0].Role)
	}
	if h.store.Summary(key) != "the summary" {
		t.Errorf("summary = %q", h.store.Summary(key))
	}
}

func TestProcessDirectSerializesPerSession(t *testing.T) {
	// Regression: direct turns honor the one-live-turn claim, so overlapping
	// cron firings (same session key) cannot interleave histories.
	h := newHarness(t)
	release := make(chan struct{})
	h.tool.block = release
	h.chat.script = []func(*provider.Request) (*provider.Response, error){
		toolCall("probe", map[string]any{"value": "slow"}),
		final("first done"),
		final("second done"),
	}
	key := "cron:job1"
	firstDone := make(chan string, 1)
	go func() {
		reply, _ := h.loop.ProcessDirect(context.Background(), "first", key)
		firstDone <- reply
	}()
	// wait until the first turn is live (blocked in the tool)
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.loop.mu.Lock()
		_, live := h.loop.active[key]
		h.loop.mu.Unlock()
		if live || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	secondDone := make(chan string, 1)
	go func() {
		reply, _ := h.loop.ProcessDirect(context.Background(), "second", key)
		secondDone <- reply
	}()
	select {
	case <-secondDone:
		t.Fatal("second turn completed while first held the session")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if r := <-firstDone; r != "first done" {
		t.Errorf("first = %q", r)
	}
	if r := <-secondDone; r != "second done" {
		t.Errorf("second = %q", r)
	}
	history, _ := h.store.History(key)
	// serialized: first,asst(tool),tool,asst-final, then second,asst-final
	for i, m := range history {
		if m.Content == "second" && i != 4 {
			t.Errorf("interleaved history: %d %+v", i, history)
		}
	}
}

// ctxChat records the session key each provider call carried, which is what
// the cost meter bills against.
type ctxChat struct {
	inner ChatProvider
	mu    sync.Mutex
	keys  []string
}

func (c *ctxChat) Chat(ctx context.Context, req *provider.Request) (*provider.Response, error) {
	c.mu.Lock()
	c.keys = append(c.keys, tools.ToolContextFrom(ctx).SessionKey)
	c.mu.Unlock()
	return c.inner.Chat(ctx, req)
}

func TestBudgetCapIsAnsweredRatherThanReportedAsABreakage(t *testing.T) {
	h := newHarness(t, func(*provider.Request) (*provider.Response, error) {
		return nil, &cost.BudgetError{Scope: "session", Spent: 2, Limit: 1.5}
	})
	reply, err := h.loop.ProcessDirect(context.Background(), "hi", "cli:test")
	if err != nil {
		t.Fatalf("a cap the user set was raised as an error: %v", err)
	}
	if !strings.Contains(reply, "Budget cap reached") || !strings.Contains(reply, "session_usd") {
		t.Errorf("reply = %q", reply)
	}
	h.loop.WaitBackground(2 * time.Second)
	if len(h.engine.remembered) != 0 {
		t.Errorf("a budget stop was written to memory: %v", h.engine.remembered)
	}
}

func TestEveryCallOfATurnCarriesTheSessionItIsSpentFor(t *testing.T) {
	h := newHarness(t, final("one"), final("two"), final("summary"))
	h.loop.cfg.Agent.MaxContextTokens = 1 // compact after every turn
	watched := &ctxChat{inner: h.loop.chat}
	h.loop.chat = watched

	for _, msg := range []string{"first", "second"} {
		if _, err := h.loop.ProcessDirect(context.Background(), msg, "cli:test"); err != nil {
			t.Fatal(err)
		}
	}
	h.loop.WaitBackground(5 * time.Second)

	watched.mu.Lock()
	defer watched.mu.Unlock()
	if len(watched.keys) < 3 {
		t.Fatalf("calls = %v, want the compaction call among them", watched.keys)
	}
	for i, key := range watched.keys {
		if key != "cli:test" {
			t.Errorf("call %d ran under session %q, so its spend would be billed to nobody", i, key)
		}
	}
}

// turnBlock returns the per-turn block out of a request: everything a turn
// knows on its own rides one user message between the history and what the
// user just said.
func turnBlock(t *testing.T, msgs []provider.Message) string {
	t.Helper()
	for _, m := range msgs {
		if strings.HasPrefix(m.Content, turnContextHeader) {
			if m.Role != "user" {
				t.Fatalf("the per-turn block rode role %q, which the Anthropic dialect would hoist to the head", m.Role)
			}
			return m.Content
		}
	}
	t.Fatal("no per-turn block in the request")
	return ""
}

// turnContextFor builds one turn's per-turn block as the given channel would
// see it.
func turnContextFor(t *testing.T, cb *ContextBuilder, channel string) string {
	t.Helper()
	ctx := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: channel, ChatID: "x", SessionKey: channel + ":x"})
	return cb.TurnContext(ctx, nil, "q", 0)
}

func TestSpokenChannelsAreToldTheyAreHeard(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	cb := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), nil)

	for _, tc := range []struct{ channel, want string }{
		{"voice", "spoken aloud on the user's speakers"},
		{"phone", "live phone call"},
		{"cron", "nobody watching"},
	} {
		if got := turnContextFor(t, cb, tc.channel); !strings.Contains(got, tc.want) {
			t.Errorf("a %s turn was not told where it lands", tc.channel)
		}
	}
	// A written channel gets no sentence about being written: it would change
	// nothing and cost tokens on every turn.
	for _, quiet := range []string{"cli", "telegram", "system", ""} {
		got := turnContextFor(t, cb, quiet)
		for _, phrase := range []string{"spoken aloud", "nobody watching"} {
			if strings.Contains(got, phrase) {
				t.Errorf("a %q turn was briefed as %q", quiet, phrase)
			}
		}
	}
}

// The system prompt is one string shared by every session and every turn, and
// prompt caching pays off only while it stays byte-identical. Nothing that
// varies by channel, by clock or by turn may appear in it.
func TestTheSystemPromptIsTheSameForEveryTurn(t *testing.T) {
	cfg := config.Default()
	cfg.Agent.Workspace = t.TempDir()
	if err := config.EnsureWorkspace(cfg.Agent.Workspace); err != nil {
		t.Fatal(err)
	}
	cb := NewContextBuilder(cfg, skills.NewLoader(filepath.Join(cfg.Agent.Workspace, "skills")), nil)

	head := cb.SystemPrompt()
	for _, channel := range []string{"voice", "phone", "cron", "cli", "telegram"} {
		turnContextFor(t, cb, channel) // whatever a channel needs, it gets it here
		if again := cb.SystemPrompt(); again != head {
			t.Fatalf("a %s turn rewrote the shared system prompt", channel)
		}
	}
	for _, volatile := range []string{"Current time:", "spoken aloud", "nobody watching", "# Memory"} {
		if strings.Contains(head, volatile) {
			t.Errorf("the cached head carries %q, which changes every turn", volatile)
		}
	}
	if !strings.Contains(head, "Rules:") {
		t.Error("the operating rules left the system prompt")
	}
}

// And it has to survive the trip through the loop: the channel reaches the
// prompt through the tool context the turn runs under, not through an
// argument anyone passes by hand.
func TestATurnCarriesItsChannelIntoThePrompt(t *testing.T) {
	h := newHarness(t, final("said"))
	if _, err := h.loop.ProcessDirect(context.Background(), "hola", "voice:local"); err != nil {
		t.Fatal(err)
	}
	msgs := h.chat.requests[0].Messages
	if msgs[0].Role != "system" {
		t.Fatalf("first message is %q", msgs[0].Role)
	}
	if !strings.Contains(turnBlock(t, msgs), "spoken aloud on the user's speakers") {
		t.Error("a voice turn reached the provider without being told it is heard")
	}

	written := newHarness(t, final("written"))
	if _, err := written.loop.ProcessDirect(context.Background(), "hola", "cli:main"); err != nil {
		t.Fatal(err)
	}
	for _, msg := range written.chat.requests[0].Messages {
		if strings.Contains(msg.Content, "spoken aloud") {
			t.Error("a terminal turn was briefed as a spoken one")
		}
	}
}

// cancelTool stands in for a tool the user talks over: it cancels the turn
// the way the voice channel does, then returns what the browser suite returns
// when its run is cut short.
type cancelTool struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	calls  int
}

func (c *cancelTool) Name() string               { return "navigate" }
func (c *cancelTool) Description() string        { return "test navigate" }
func (c *cancelTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (c *cancelTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	c.cancel()
	<-ctx.Done()
	return tools.Errorf("navigate failed: %v", ctx.Err())
}

// TestAnInterruptedTurnIsNotRecordedAsAToolFailure is the guard against the
// worst kind of wrong answer: a turn the user talked over used to persist
// "ERROR: navigate failed: context canceled" as its tool result, and the next
// turn read that back as proof the browser was broken and said so out loud.
func TestAnInterruptedTurnIsNotRecordedAsAToolFailure(t *testing.T) {
	h := newHarness(t, func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{
			Content: "Voy a abrir la página.",
			ToolCalls: []provider.ToolCall{
				{ID: "tc1", Name: "navigate", Args: map[string]any{}},
				{ID: "tc2", Name: "navigate", Args: map[string]any{}},
			},
		}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tool := &cancelTool{cancel: cancel}
	h.registry.Register(tool)

	if _, err := h.loop.ProcessDirect(ctx, "abrí la página", "cli:test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	history, err := h.store.History("cli:test")
	if err != nil {
		t.Fatal(err)
	}
	// Every tool call still needs a result beside it, or the history stops
	// replaying on any provider that validates the pairing.
	answered := map[string]string{}
	for _, m := range history {
		if m.Role == "tool" {
			answered[m.ToolCallID] = m.Content
		}
		if strings.Contains(m.Content, "context canceled") {
			t.Errorf("the cancellation was written into history as content: %q", m.Content)
		}
	}
	for _, id := range []string{"tc1", "tc2"} {
		got, ok := answered[id]
		if !ok {
			t.Fatalf("tool call %s has no result: %+v", id, history)
		}
		if got != interruptedTool {
			t.Errorf("result for %s = %q, want the interrupted note", id, got)
		}
	}
	// The second call is not attempted once the turn is over.
	tool.mu.Lock()
	defer tool.mu.Unlock()
	if tool.calls != 1 {
		t.Errorf("tool ran %d times, want 1", tool.calls)
	}
}

// A named speaker is shown to the model as an annotation on the message and
// remembered as an attribution on the fact — two different jobs, so the tag
// meant for the prompt must not be what lands in the graph.
func TestSpeakerIsMarkedForTheModelAndAttributedInMemory(t *testing.T) {
	h := newHarness(t, final("noted"))

	if _, err := h.loop.ProcessDirectNotice(context.Background(),
		"me gusta el café sin azúcar", "voice:local:roxana", "Roxana", "", nil); err != nil {
		t.Fatal(err)
	}

	// The model is told who is talking, on the message rather than in the
	// shared prompt head.
	sent := h.chat.requests[0].Messages
	user := sent[len(sent)-1]
	if user.Role != "user" || user.Content != "[Roxana] me gusta el café sin azúcar" {
		t.Errorf("the model saw %q from role %q", user.Content, user.Role)
	}

	// Memory records the person, not the prompt's tag.
	waitFor(t, func() bool { return len(h.engine.snapshot()) == 2 })
	stored := h.engine.snapshot()
	if stored[0] != "Roxana: me gusta el café sin azúcar" {
		t.Errorf("remembered %q", stored[0])
	}
}

// The ordinary channel — one chat, one person — is untouched: no tag for the
// model, no name in memory.
func TestAnUnattributedTurnIsUnchanged(t *testing.T) {
	h := newHarness(t, final("noted"))
	if _, err := h.loop.ProcessDirect(context.Background(), "hello there", "cli:test"); err != nil {
		t.Fatal(err)
	}
	sent := h.chat.requests[0].Messages
	if user := sent[len(sent)-1]; user.Content != "hello there" {
		t.Errorf("the model saw %q", user.Content)
	}
	waitFor(t, func() bool { return len(h.engine.snapshot()) == 2 })
	if stored := h.engine.snapshot(); stored[0] != "hello there" {
		t.Errorf("remembered %q", stored[0])
	}
}

// snapshot copies what the engine has been asked to remember, under its lock.
func (f *fakeEngine) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.remembered...)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Qwen on the live box kept asking for the same exec twice in one batch, which
// ran the command twice and spent two of the twenty iterations on one answer.
func TestDuplicateToolCallsInOneBatchRunOnce(t *testing.T) {
	h := newHarness(t,
		func(*provider.Request) (*provider.Response, error) {
			return &provider.Response{ToolCalls: []provider.ToolCall{
				{ID: "a", Name: "probe", Args: map[string]any{"value": "ls"}},
				{ID: "b", Name: "probe", Args: map[string]any{"value": "ls"}},
				{ID: "c", Name: "probe", Args: map[string]any{"value": "ls -la"}},
			}}, nil
		},
		final("done"))
	if _, err := h.loop.ProcessDirect(context.Background(), "look", "cli:dup"); err != nil {
		t.Fatal(err)
	}
	if got := len(h.tool.calls); got != 2 {
		t.Errorf("tool ran %d times, want 2: the repeat of the same arguments is one call", got)
	}
	// Every id still needs its own result, or replaying the history breaks.
	history, err := h.store.History("cli:dup")
	if err != nil {
		t.Fatal(err)
	}
	answered := map[string]string{}
	for _, m := range history {
		if m.Role == "tool" {
			answered[m.ToolCallID] = m.Content
		}
	}
	if len(answered) != 3 {
		t.Fatalf("tool results = %v, want one per call id", answered)
	}
	if answered["a"] != answered["b"] {
		t.Errorf("the repeated call got %q, want the first answer %q", answered["b"], answered["a"])
	}
	if answered["c"] == answered["a"] {
		t.Errorf("different arguments must still run: both got %q", answered["c"])
	}
}

// A tool call whose arguments were cut off at the output cap is answered,
// not run: the tool never sees it, and the result names the cap and the
// remedy. Validated as an empty argument set it read as "missing required
// argument", which sent one measured turn back to the same oversized write
// fifteen times.
func TestCutOffToolCallIsAnsweredNotRun(t *testing.T) {
	cutOff := func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{
			FinishReason: "length",
			ToolCalls:    []provider.ToolCall{{ID: "tc1", Name: "probe", Malformed: true}},
		}, nil
	}
	h := newHarness(t, cutOff, final("done"))
	h.loop.cfg.Provider.MaxTokens = 4096
	if _, err := h.loop.ProcessDirect(context.Background(), "write it", "cli:test"); err != nil {
		t.Fatal(err)
	}
	if len(h.tool.calls) != 0 {
		t.Fatalf("the tool ran on cut-off arguments: %v", h.tool.calls)
	}
	history, _ := h.store.History("cli:test")
	var result string
	for _, m := range history {
		if m.Role == "tool" && m.ToolCallID == "tc1" {
			result = m.Content
		}
	}
	for _, want := range []string{"ERROR", "probe did not run", "4096 tokens", "cut off", "less in one call"} {
		if !strings.Contains(result, want) {
			t.Errorf("result %q does not say %q", result, want)
		}
	}
	if strings.Contains(result, "missing required") {
		t.Errorf("result still blames a missing field: %q", result)
	}
}

// The same call in a reply that was not cut off is the model writing
// something that is not JSON, and the result says that instead.
func TestUndecodableToolCallNamesTheJSON(t *testing.T) {
	broken := func(*provider.Request) (*provider.Response, error) {
		return &provider.Response{
			FinishReason: "tool_calls",
			ToolCalls:    []provider.ToolCall{{ID: "tc1", Name: "probe", Malformed: true}},
		}, nil
	}
	h := newHarness(t, broken, final("done"))
	if _, err := h.loop.ProcessDirect(context.Background(), "go", "cli:test"); err != nil {
		t.Fatal(err)
	}
	if len(h.tool.calls) != 0 {
		t.Fatalf("the tool ran on undecodable arguments: %v", h.tool.calls)
	}
	history, _ := h.store.History("cli:test")
	var result string
	for _, m := range history {
		if m.Role == "tool" {
			result = m.Content
		}
	}
	if !strings.Contains(result, "not valid JSON") || strings.Contains(result, "output limit") {
		t.Errorf("result = %q", result)
	}
}

// Where a proactive message may be sent is decided by whether a connector is
// running for that chat. Unset, everything counts as reachable — the CLI and
// the tests have no manager to ask — and a chat whose channel is switched
// off is withheld rather than reported delivered and then dropped.
func TestReachableDefaultsToEverythingUntilTaught(t *testing.T) {
	h := newHarness(t, final("ok"))
	if !h.loop.Reachable("telegram") || !h.loop.Reachable("anything") {
		t.Error("an untaught loop withheld a channel")
	}
	h.loop.SetReachable(func(channel string) bool { return channel == "telegram" })
	if !h.loop.Reachable("telegram") {
		t.Error("a running channel was withheld")
	}
	if h.loop.Reachable("voice") {
		t.Error("a channel with no connector was reported reachable")
	}
	// Teaching it nothing at all goes back to the open default rather than
	// muting every channel.
	h.loop.SetReachable(nil)
	if !h.loop.Reachable("voice") {
		t.Error("clearing the hook left the loop mute")
	}
}

// A workspace change is recorded through a hook the app installs; without
// one the workspace is simply unversioned, which is the default.
func TestWithVersionerRecordsWorkspaceChanges(t *testing.T) {
	h := newHarness(t, final("ok"))
	if h.loop.versioner != nil {
		t.Error("a loop was versioned before anyone asked")
	}
	var recorded []string
	if got := h.loop.WithVersioner(func(what string) { recorded = append(recorded, what) }); got != h.loop {
		t.Error("WithVersioner did not return the loop for chaining")
	}
	h.loop.versioner("skill_write foo")
	if len(recorded) != 1 || recorded[0] != "skill_write foo" {
		t.Errorf("recorded = %v", recorded)
	}
}

// What started a turn is what the control bands and the trace group by, and
// the four kinds are not interchangeable: a scheduled job failing is not a
// user's turn failing, and a job completion re-entering a session is neither.
func TestTriggerOfNamesWhatStartedTheTurn(t *testing.T) {
	for _, c := range []struct {
		msg  bus.InboundMessage
		want string
	}{
		{bus.InboundMessage{Channel: "cron", ChatID: "cron-1"}, "cron"},
		{bus.InboundMessage{Channel: "system", ChatID: "heartbeat"}, "system"},
		{bus.InboundMessage{Channel: "telegram", ChatID: "1", System: true}, "job"},
		// The job's own turn is the work itself, held by nobody — not a
		// user's turn, whatever the flag says.
		{bus.InboundMessage{Channel: "job", ChatID: "j1-79065e4a"}, "job"},
		{bus.InboundMessage{Channel: "telegram", ChatID: "1"}, "user"},
		{bus.InboundMessage{Channel: "voice", ChatID: "local"}, "user"},
		// A machine-authored message on cron is still cron: the channel
		// decides before the flag does.
		{bus.InboundMessage{Channel: "cron", ChatID: "cron-1", System: true}, "cron"},
	} {
		if got := triggerOf(c.msg); got != c.want {
			t.Errorf("%+v → %q, want %q", c.msg, got, c.want)
		}
	}
}

// When the user says a thing had no effect, the model looks from the
// receiving side before touching the sender. On one measured afternoon the
// alternative was eight sends and a rewrite of a script that was fine, for
// mail that had been filed under a label all along.
func TestRulesSayToLookFromTheReceivingSide(t *testing.T) {
	h := newHarness(t, final("ok"))
	prompt := h.loop.builder.SystemPrompt()
	if !strings.Contains(prompt, "look from the receiving side") {
		t.Error("the operating rules do not say to verify from the receiving side")
	}
	if !strings.Contains(toolDiscipline, "receiving side") {
		t.Error("the restated rules drop it, which is where a long session reads them")
	}
}

// Asked for music, the model once ran three players from exec, read a live
// pid as sound coming out, killed its own voice by process name and sent
// configuration to a device it had guessed was the mixer. The rules now say
// what a command proves, where audio goes, and what is the model's to stop.
func TestRulesSayWhatACommandProvesAndWhereAudioGoes(t *testing.T) {
	h := newHarness(t, final("ok"))
	prompt := h.loop.builder.SystemPrompt()
	for _, want := range []string{
		"A command that exited 0 proves it ran",
		"a process that is alive proves nothing",
		"goes through the media tool",
		"The service the user names is part of the request",
		"Only stop what you started",
		"not yours to probe or configure",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the operating rules lack %q", want)
		}
	}
	for _, want := range []string{"media tool", "believe the user over your last success claim"} {
		if !strings.Contains(toolDiscipline, want) {
			t.Errorf("the restated rules lack %q", want)
		}
	}
}

func TestCheckpointNudgeNamesTheTimeLeftUnderADeadline(t *testing.T) {
	if got := checkpointNudge(context.Background(), 20); strings.Contains(got, "cut off") {
		t.Errorf("a turn with no deadline is told about one: %q", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	got := checkpointNudge(ctx, 20)
	for _, want := range []string{"cut off in about 20 minutes", "write what you have gathered to a file", "yours to finish"} {
		if !strings.Contains(got, want) {
			t.Errorf("checkpoint under a deadline lacks %q: %q", want, got)
		}
	}
}

// A turn that ends with nothing to say used to be handed to the channel as a
// perfectly good empty answer, which a voice channel says by saying nothing.
// The user cannot tell that from a crash, and the blank turn recorded in its
// place means "repeat what you just said" finds nothing either.
func TestEmptyFinalAnswerIsAFailure(t *testing.T) {
	h := newHarness(t, final("   "), final(""))
	reply, err := h.loop.ProcessDirect(context.Background(), "hi", "cli:test")
	if !errors.Is(err, errEmptyAnswer) {
		t.Fatalf("err = %v, want errEmptyAnswer", err)
	}
	if reply != "" {
		t.Errorf("reply = %q, want nothing", reply)
	}
	// Nothing was said, so nothing is remembered as having been said.
	if len(h.engine.remembered) != 0 {
		t.Errorf("an empty turn was stored: %v", h.engine.remembered)
	}
	history, _ := h.store.History("cli:test")
	for _, m := range history {
		if m.Role == "assistant" {
			t.Errorf("a blank reply was written to the transcript: %+v", history)
		}
	}
}

// One empty completion is the provider stumbling, and the next call is
// usually the answer: the user gets it without having to ask again, and the
// transcript holds it once.
func TestAnEmptyCompletionIsAskedAgainOnce(t *testing.T) {
	h := newHarness(t, final(" "), final("here it is"))
	reply, err := h.loop.ProcessDirect(context.Background(), "hi", "cli:test")
	if err != nil || reply != "here it is" {
		t.Fatalf("reply = %q, err = %v", reply, err)
	}
	history, _ := h.store.History("cli:test")
	if len(history) != 2 || history[1].Content != "here it is" {
		t.Errorf("history = %+v", history)
	}
	if len(h.chat.requests) != 2 {
		t.Errorf("asked %d times, want 2", len(h.chat.requests))
	}
}

func TestTomorrowAfterMidnightIsTheComingMorning(t *testing.T) {
	day := func(hour int) time.Time { return time.Date(2026, 12, 30, hour, 48, 0, 0, time.UTC) }
	if line := clockLine(day(1)); !strings.Contains(line, `"tomorrow" as today, Wednesday 2026-12-30`) {
		t.Errorf("at 01:48: %q", line)
	}
	for _, hour := range []int{5, 12, 23} {
		if line := clockLine(day(hour)); line != "Current time: Wednesday 2026-12-30 "+day(hour).Format("15:04")+" UTC" {
			t.Errorf("at %d: %q", hour, line)
		}
	}
}
