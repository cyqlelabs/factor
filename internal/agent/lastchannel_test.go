package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
)

// restarted builds the Loop the next process would build: same FACTOR_HOME,
// nothing carried over in memory.
func restarted(t *testing.T, h *harness) *Loop {
	t.Helper()
	return NewLoop(h.loop.cfg, bus.New(), h.chat, h.registry, h.store, nil, nil)
}

func TestLastChannelSurvivesARestart(t *testing.T) {
	h := newHarness(t)
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})

	// Heartbeat results, cron replies and the restart notice all go here, and
	// all of them can happen before the user's first message of a run.
	ch, chat, ok := restarted(t, h).LastChannel()
	if !ok || ch != "telegram" || chat != "42" {
		t.Errorf("LastChannel after a restart = %q %q %v", ch, chat, ok)
	}
}

func TestLastChannelIgnoresLocalConversations(t *testing.T) {
	h := newHarness(t)
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "cli", ChatID: "main"})
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "system", ChatID: "heartbeat"})

	if _, err := os.Stat(lastChannelPath()); !os.IsNotExist(err) {
		t.Errorf("a local conversation was recorded as a delivery address: %v", err)
	}
	if _, _, ok := restarted(t, h).LastChannel(); ok {
		t.Error("a restarted loop claimed an address it was never given")
	}
}

// A call Factor placed for the user is a conversation with somebody else, and
// what is meant for the user must not follow it there.
func TestSomebodyFactorCalledIsNotTheUser(t *testing.T) {
	h := newHarness(t)
	for name, body := range map[string]string{"SOUL.md": "speak warmly", "USER.md": "secret appointment", "AGENT.md": "secret habits"} {
		if err := os.WriteFile(filepath.Join(h.loop.cfg.Agent.Workspace, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})
	if _, err := h.loop.ProcessDirectNotice(context.Background(), "hello?", "phone:+15550003333", "",
		tools.AudienceGuest, nil); err != nil {
		t.Fatal(err)
	}
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "telegram" || chat != "42" {
		t.Errorf("LastChannel after calling somebody = %q %q %v", ch, chat, ok)
	}
	// Nor do they get what the user wrote about themselves.
	head := h.chat.requests[0].Messages[0].Content
	if strings.Contains(head, "secret") || !strings.Contains(head, "speak warmly") {
		t.Errorf("the prompt of a call to somebody else: %q", head)
	}
	if !strings.Contains(h.loop.builder.SystemPrompt(), "secret appointment") {
		t.Error("the user's own turns lost USER.md")
	}
}

// A call or a job a scheduled task started ends after the task has reported,
// and its outcome was composed and then dropped: a schedule is no chat.
func TestWhatAScheduledTaskStartedReportsToTheLastChat(t *testing.T) {
	h := newHarness(t)
	h.loop.SetAudience(func(channel, _ string) string {
		if channel == "voice" {
			return tools.AudienceShared
		}
		return ""
	})
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "voice", ChatID: "local"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.loop.Run(ctx)

	h.bus.PublishInbound(bus.InboundMessage{Channel: "cron", ChatID: "cron-1", Content: "[system] Outbound call finished", System: true})
	if out := awaitOutbound(t, h); out.Channel != "voice" || out.ChatID != "local" {
		t.Errorf("the outcome went to %s:%s, want the last chat", out.Channel, out.ChatID)
	}
	brief := h.chat.requests[0].Messages
	if !slices.ContainsFunc(brief, func(m provider.Message) bool { return strings.Contains(m.Content, "besides the user is in the room") }) {
		t.Error("the outcome was not composed for the room it is heard in")
	}
}

func TestLastChannelIgnoresAnUnusableRecord(t *testing.T) {
	h := newHarness(t)
	for _, bad := range []string{"{not json", `{"channel":"cli","chat_id":"main"}`, `{"chat_id":"42"}`} {
		if err := os.WriteFile(lastChannelPath(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if ch, chat, ok := restarted(t, h).LastChannel(); ok {
			t.Errorf("record %q was used as a delivery address (%q %q)", bad, ch, chat)
		}
	}
}

func TestLastChannelKeptInMemoryWhenTheDiskRefuses(t *testing.T) {
	h := newHarness(t)
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTOR_HOME", filepath.Join(blocker, "home"))

	// A home that cannot be written is a lost address after the next restart,
	// never a lost message in this one.
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "telegram" || chat != "42" {
		t.Errorf("LastChannel = %q %q %v after a failed write", ch, chat, ok)
	}
}

// The address the user last wrote from is only an address while a connector
// is running for it. A gateway started with that channel switched off must
// not hand it out: everything downstream would report a delivery that the
// outbound pump then drops.
func TestLastChannelWithholdsAChannelNothingServes(t *testing.T) {
	h := newHarness(t)
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})

	running := map[string]bool{"voice": true}
	h.loop.SetUnprompted(func(name string) bool { return running[name] })
	if ch, chat, ok := h.loop.LastChannel(); ok {
		t.Errorf("LastChannel = %q %q while no connector serves it", ch, chat)
	}

	running["telegram"] = true
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "telegram" || chat != "42" {
		t.Errorf("LastChannel = %q %q %v once its connector is up", ch, chat, ok)
	}
}

// A phone told never to speak first drops what nobody asked for, so after a
// call a heartbeat's warning goes where the user last wrote.
func TestLastChannelPassesOverAChannelThatOnlyAnswers(t *testing.T) {
	h := newHarness(t)
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "phone", ChatID: "+15550001111"})
	h.loop.SetUnprompted(func(name string) bool { return name != "phone" })
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "telegram" || chat != "42" {
		t.Errorf("LastChannel = %q %q %v, want telegram 42", ch, chat, ok)
	}
}

// A spoken conversation is the user's last chat as much as a written one:
// the heartbeat and the cron results follow them there. The terminal is not,
// since nothing proactive can be delivered to a one-shot that has exited.
func TestDirectTurnsMoveTheLastChat(t *testing.T) {
	h := newHarness(t, final("hola"), final("hola"))
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "telegram", ChatID: "42"})

	if _, err := h.loop.ProcessDirectNotice(context.Background(), "hola", "voice:local", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "voice" || chat != "local" {
		t.Errorf("LastChannel after a spoken turn = %q %q %v, want voice local", ch, chat, ok)
	}
	if _, err := h.loop.ProcessDirect(context.Background(), "hola", "cli:main"); err != nil {
		t.Fatal(err)
	}
	if ch, chat, ok := h.loop.LastChannel(); !ok || ch != "voice" || chat != "local" {
		t.Errorf("LastChannel after a terminal turn = %q %q %v, want voice local still", ch, chat, ok)
	}
}

// The heartbeat has no user message to take the medium or the language from,
// so it is briefed for the chat its reply is delivered to: the last one the
// user used, in the language the voice there speaks. With no such chat there
// is nothing to brief for.
func TestEphemeralTurnIsBriefedForTheChatItLandsIn(t *testing.T) {
	spanish := func(name string) string {
		if name == "voice" {
			return "es"
		}
		return ""
	}

	h := newHarness(t, final("HEARTBEAT_OK"))
	h.loop.SetLanguage(spanish)
	if _, err := h.loop.ProcessEphemeral(context.Background(), "# Heartbeat\ncheck"); err != nil {
		t.Fatal(err)
	}
	if block := turnBlock(t, h.chat.requests[0].Messages); strings.Contains(block, "spoken aloud") {
		t.Errorf("a heartbeat with nowhere to go was briefed for the speakers: %q", block)
	}

	h = newHarness(t, final("HEARTBEAT_OK"))
	h.loop.SetLanguage(spanish)
	h.loop.recordLastChannel(bus.InboundMessage{Channel: "voice", ChatID: "local"})
	if _, err := h.loop.ProcessEphemeral(context.Background(), "# Heartbeat\ncheck"); err != nil {
		t.Fatal(err)
	}
	block := turnBlock(t, h.chat.requests[0].Messages)
	for _, want := range []string{"spoken aloud on the user's speakers", `code "es"`} {
		if !strings.Contains(block, want) {
			t.Errorf("the heartbeat headed for the speakers was not told %q: %q", want, block)
		}
	}
}

// A scheduled task runs under its own cron session and reports to a chat the
// user reads; the reply is composed for that chat.
func TestScheduledTurnIsBriefedForItsOutlet(t *testing.T) {
	h := newHarness(t, final("listo"))
	h.loop.SetLanguage(func(name string) string { return map[string]string{"voice": "es"}[name] })
	if _, err := h.loop.ProcessScheduled(context.Background(), "recordame la pastilla", "cron:j1", "voice"); err != nil {
		t.Fatal(err)
	}
	block := turnBlock(t, h.chat.requests[0].Messages)
	for _, want := range []string{"nobody watching", "spoken aloud", `code "es"`} {
		if !strings.Contains(block, want) {
			t.Errorf("the scheduled turn headed for the speakers was not told %q: %q", want, block)
		}
	}
}
