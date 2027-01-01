package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/ledger"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
)

// next is the process that comes after h: the same disk, and nothing of what
// was in memory.
func (h *harness) next(t *testing.T, path string, script ...func(*provider.Request) (*provider.Response, error)) *harness {
	t.Helper()
	n := *h
	n.chat = &scriptedChat{script: script}
	n.engine = &fakeEngine{healthy: true}
	n.bus = bus.New()
	ambient := memory.NewAmbient(n.engine, 5, 0.3, 5, 500, 500, nil,
		memory.SpacePolicy{Strategy: "origin", Main: "main", System: "system"})
	n.loop = NewLoop(h.loop.cfg, n.bus, n.chat, h.registry, h.store, h.loop.builder, ambient)
	n.loop.SetReachable(func(channel string) bool { return channel == "telegram" })
	n.loop.KeepTurns(path)
	return &n
}

// run starts the loop and returns what ends its process.
func (h *harness) run(t *testing.T) (end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.loop.Run(ctx); close(done) }()
	end = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the loop did not end")
		}
	}
	t.Cleanup(end)
	return end
}

func (h *harness) reply(t *testing.T) string {
	t.Helper()
	select {
	case out := <-h.bus.Outbound():
		return out.Content
	case <-time.After(5 * time.Second):
		t.Fatal("no reply")
		return ""
	}
}

func lastUser(req *provider.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			return req.Messages[i].Content
		}
	}
	return ""
}

func stillOpen(path string) []ledger.Entry[openTurn] {
	_, left := ledger.Open[openTurn](path)
	return left
}

// stuckTool runs until its turn is cancelled, which is what a page that never
// loads looks like from here.
type stuckTool struct{ started chan struct{} }

func (*stuckTool) Name() string               { return "stuck" }
func (*stuckTool) Description() string        { return "never ends by itself" }
func (*stuckTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (s *stuckTool) Execute(ctx context.Context, _ map[string]any) *tools.Result {
	s.started <- struct{}{}
	<-ctx.Done()
	return tools.Errorf("%v", ctx.Err())
}

var inbound = bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: "book the table and tell Ana"}

// cutOff runs a turn up to a tool that does not return and ends its process
// there, by a reload or otherwise.
func cutOff(t *testing.T, reload bool) (*harness, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "turns.json")
	stuck := &stuckTool{started: make(chan struct{}, 1)}
	h := newHarness(t)
	h.registry.Register(stuck)
	h = h.next(t, path, toolCall("stuck", map[string]any{}))
	end := h.run(t)
	h.bus.PublishInbound(inbound)
	<-stuck.started
	if left := stillOpen(path); len(left) != 1 || !left[0].Work.Begun || left[0].Work.Reload {
		t.Fatalf("while the turn runs the file says %+v", left)
	}
	if reload {
		h.loop.Reloading()
	}
	end()
	select {
	case out := <-h.bus.Outbound():
		t.Errorf("the process that was going answered %q", out.Content)
	default:
	}
	return h, path
}

// An edited setting reloads the gateway under a turn that takes longer than a
// reload waits. The next process goes on with it, and nobody has to ask.
func TestATurnCutOffByAReloadIsCarriedOnWith(t *testing.T) {
	h, path := cutOff(t, true)

	h = h.next(t, path, final("booked, and Ana knows"))
	h.loop.CarryOn()
	h.run(t)
	if got := h.reply(t); got != "booked, and Ana knows" {
		t.Errorf("reply = %q", got)
	}
	told := lastUser(h.chat.requests[0])
	for _, want := range []string{"Factor restarted while you were working", inbound.Content, "carry on from where", "cannot be undone"} {
		if !strings.Contains(told, want) {
			t.Errorf("the model is not told %q:\n%s", want, told)
		}
	}
	if faults := unanswered(h.chat.requests[0].Messages); len(faults) > 0 {
		t.Errorf("the request would be refused: %v", faults)
	}
	waitFor(t, func() bool { return len(stillOpen(path)) == 0 })

	// Memory gets what the user said, and none of Factor's words about it.
	h.loop.WaitBackground(5 * time.Second)
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	remembered := strings.Join(h.engine.remembered, "\n")
	if !strings.Contains(remembered, inbound.Content) || strings.Contains(remembered, "[system]") {
		t.Errorf("remembered: %q", h.engine.remembered)
	}
}

// Somebody may have stopped Factor because of what it was doing, so after a
// crash or a stop it asks before it goes on.
func TestATurnCutOffByACrashIsAskedAbout(t *testing.T) {
	h, path := cutOff(t, false)

	h = h.next(t, path, final("I was cut off before telling Ana. Go on?"))
	h.loop.CarryOn()
	h.run(t)
	h.reply(t)
	told := lastUser(h.chat.requests[0])
	for _, want := range []string{"Factor stopped", inbound.Content, "ask whether to go on"} {
		if !strings.Contains(told, want) {
			t.Errorf("the model is not told %q:\n%s", want, told)
		}
	}
	if strings.Contains(told, "carry on from where") {
		t.Errorf("the model is told to go on by itself:\n%s", told)
	}
}

// A message that ends the process each time it is taken up must not end it
// for ever.
func TestAMessageTwoProcessesEndedOnIsLeftAlone(t *testing.T) {
	h, path := cutOff(t, false)

	h = h.next(t, path, toolCall("stuck", map[string]any{}))
	h.loop.CarryOn()
	end := h.run(t)
	<-h.registryTool(t, "stuck").(*stuckTool).started
	end()

	h = h.next(t, path, final("never asked"))
	h.loop.CarryOn()
	h.run(t)
	if got := h.reply(t); !strings.Contains(got, "stopped twice") || !strings.Contains(got, inbound.Content) {
		t.Errorf("the user is told %q", got)
	}
	if len(h.chat.requests) != 0 {
		t.Error("the model was given it a third time")
	}
	if left := stillOpen(path); len(left) != 0 {
		t.Errorf("still open: %+v", left)
	}
}

// A reload is no sign that the message ends the process, so it does not count.
func TestAReloadDoesNotCountTowardsGivingUp(t *testing.T) {
	h, path := cutOff(t, true)
	for _, last := range []string{"Factor restarted", "Factor stopped"} {
		h = h.next(t, path, toolCall("stuck", map[string]any{}))
		h.loop.CarryOn()
		end := h.run(t)
		select {
		case <-h.registryTool(t, "stuck").(*stuckTool).started:
		case out := <-h.bus.Outbound():
			t.Fatalf("given up on: %q", out.Content)
		}
		end()
		if told := lastUser(h.chat.requests[0]); !strings.Contains(told, last) {
			t.Errorf("the model is told %q, want %q", told, last)
		}
	}

	h = h.next(t, path, final("never asked"))
	h.loop.CarryOn()
	h.run(t)
	if got := h.reply(t); !strings.Contains(got, "stopped twice") {
		t.Errorf("after two stops the user is told %q", got)
	}
}

func (h *harness) registryTool(t *testing.T, name string) tools.Tool {
	t.Helper()
	tool, ok := h.registry.Get(name)
	if !ok {
		t.Fatalf("no tool %s", name)
	}
	return tool
}

// What was said while the turn ran and what was still in the queue were both
// taken from the chat already, so nobody would send them again.
func TestMessagesNoTurnReadAreAnsweredByTheNextProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "turns.json")
	stuck := &stuckTool{started: make(chan struct{}, 1)}
	h := newHarness(t)
	h.registry.Register(stuck)
	h = h.next(t, path, toolCall("stuck", map[string]any{}))
	end := h.run(t)
	h.bus.PublishInbound(inbound)
	<-stuck.started
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: "for four people"})
	waitFor(t, func() bool { return len(h.bus.Inbound()) == 0 })
	h.loop.Reloading()
	end()
	h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "8", Content: "hello?"})
	h.loop.keepQueued()

	n := h.next(t, path)
	n.loop.CarryOn()
	got := map[string]string{}
	for len(n.bus.Inbound()) > 0 {
		msg := <-n.bus.Inbound()
		got[msg.Content] = msg.Resume
	}
	if len(got) != 3 || got[inbound.Content] == "" || got["for four people"] != "" || got["hello?"] != "" {
		t.Errorf("taken up: %q", got)
	}
}

// A message read off the queue as the process stops finds the turn before it
// gone. Starting a turn of its own put it on record in place of that one, and
// what the user had asked for first was never heard of again.
func TestAMessageReadAsTheProcessStopsLeavesTheCutTurnOnRecord(t *testing.T) {
	h, path := cutOff(t, true)
	stopped, stop := context.WithCancel(context.Background())
	stop()
	h.loop.dispatch(stopped, bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: "for four people"})
	h.loop.wg.Wait()

	n := h.next(t, path)
	n.loop.CarryOn()
	got := map[string]string{}
	for len(n.bus.Inbound()) > 0 {
		msg := <-n.bus.Inbound()
		got[msg.Content] = msg.Resume
	}
	if resume, kept := got["for four people"]; len(got) != 2 || got[inbound.Content] == "" || !kept || resume != "" {
		t.Errorf("taken up: %q", got)
	}
}

// A crash gives no chance to write anything down. What was said while a tool ran
// was in memory until the tool returned, and went with it.
func TestAMessageSentDuringATurnOutlivesACrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "turns.json")
	stuck := &stuckTool{started: make(chan struct{}, 1)}
	h := newHarness(t)
	h.registry.Register(stuck)
	h = h.next(t, path, toolCall("stuck", map[string]any{}))
	h.run(t)
	h.bus.PublishInbound(inbound)
	<-stuck.started
	for _, said := range []string{"for four people", "at nine"} {
		h.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: said})
	}
	waitFor(t, func() bool { return len(stillOpen(path)) == 3 })
	crashed := filepath.Join(t.TempDir(), "turns.json")
	data, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(crashed, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}

	n := h.next(t, crashed)
	n.loop.CarryOn()
	var got []string
	for len(n.bus.Inbound()) > 0 {
		msg := <-n.bus.Inbound()
		got = append(got, msg.Content)
		if (msg.Resume != "") != (msg.Content == inbound.Content) {
			t.Errorf("%q is taken up with %q", msg.Content, msg.Resume)
		}
	}
	if want := []string{inbound.Content, "for four people", "at nine"}; !slices.Equal(got, want) {
		t.Errorf("taken up %q, want %q", got, want)
	}
}

// Once a turn has read it, the history has it, and the next process must not
// answer it again. That holds for one the turn read and for one it was too late
// for, which has a turn of its own.
func TestAMessageSentDuringATurnIsLetGoOnceItIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "turns.json")
	h := newHarness(t)
	var n *harness
	say := func(content string) {
		n.bus.PublishInbound(bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: content})
		waitFor(t, func() bool { return len(stillOpen(path)) == 2 })
	}
	n = h.next(t, path,
		func(*provider.Request) (*provider.Response, error) {
			say("for four people")
			return toolCall("probe", map[string]any{})(nil)
		},
		func(req *provider.Request) (*provider.Response, error) {
			if left := stillOpen(path); len(left) != 1 || lastUser(req) != "for four people" {
				t.Errorf("the turn read %q and the file says %+v", lastUser(req), left)
			}
			say("at nine")
			return nil, errors.New("the provider is down")
		},
		final("nine it is"))
	n.run(t)
	n.bus.PublishInbound(inbound)
	if got := n.reply(t); !strings.Contains(got, "the provider is down") {
		t.Errorf("reply = %q", got)
	}
	if got := n.reply(t); got != "nine it is" {
		t.Errorf("reply = %q", got)
	}
	waitFor(t, func() bool { return len(stillOpen(path)) == 0 })
}

func TestCarryOnSortsWhatWasLeft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "turns.json")
	left, _ := ledger.Open[openTurn](path)
	put := func(id, channel string, age time.Duration, begun bool) {
		left.Put(id, openTurn{Message: bus.InboundMessage{Channel: channel, ChatID: id, Content: id},
			At: time.Now().Add(-age), Begun: begun})
	}
	put("fresh", "telegram", time.Minute, false)
	put("waited too long", "telegram", time.Hour, false)
	put("schedule", "cron", time.Minute, true)
	put("switched off", "phone", time.Minute, true)
	put("last month", "telegram", 30*24*time.Hour, true)

	h := newHarness(t).next(t, path)
	h.loop.CarryOn()
	got := map[string]string{}
	for len(h.bus.Inbound()) > 0 {
		msg := <-h.bus.Inbound()
		got[msg.Content] = msg.Resume
	}
	if len(got) != 3 || got["fresh"] != "" {
		t.Errorf("taken up: %q", got)
	}
	if !strings.Contains(got["waited too long"], "60 minutes ago") || got["schedule"] == "" {
		t.Errorf("taken up: %q", got)
	}
	if open := stillOpen(path); len(open) != 0 {
		t.Errorf("still open: %+v", open)
	}
}

// The history has the whole of a message the turn had written down, so only
// its beginning is repeated. One it does not have is given whole.
func TestALongMessageIsRepeatedOnlyWhereItIsNeeded(t *testing.T) {
	h := newHarness(t).next(t, filepath.Join(t.TempDir(), "turns.json"))
	long := strings.Repeat("word ", 200) + "the end"
	msg := bus.InboundMessage{Channel: "telegram", ChatID: "7", Content: long}
	if h.loop.inHistory(msg) {
		t.Error("an empty session holds the message")
	}
	if got := resumption(openTurn{Message: msg}, false, time.Minute); !strings.Contains(got, "the end") {
		t.Error("a message nobody has is cut short")
	}
	if err := h.store.Append("telegram:7", provider.Message{Role: "user", Content: long}); err != nil {
		t.Fatal(err)
	}
	if !h.loop.inHistory(msg) {
		t.Error("the message was not found in the history")
	}
	if got := resumption(openTurn{Message: msg}, true, time.Minute); strings.Contains(got, "the end") {
		t.Error("the history is repeated to the model")
	}
	if got := gaveUp(long); strings.Contains(got, "the end") {
		t.Error("the user is sent the whole of their message back")
	}
}

// Without a ledger — a terminal session — the loop is what it was.
func TestALoopThatKeepsNothingCarriesNothingOn(t *testing.T) {
	h := newHarness(t, final("hi"))
	h.loop.CarryOn()
	h.loop.keepQueued()
	h.run(t)
	h.bus.PublishInbound(inbound)
	if got := h.reply(t); got != "hi" {
		t.Errorf("reply = %q", got)
	}
}
