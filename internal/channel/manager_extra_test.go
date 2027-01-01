package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/tools"
)

// scriptedChannel records every Send attempt (failed ones included) and can be
// scripted to fail Start, Stop, or every Send.
type scriptedChannel struct {
	name     string
	maxLen   int
	startErr error
	stopErr  error
	sendErr  error         // non-nil means every Send fails
	sendGate chan struct{} // non-nil holds every Send open until it closes

	mu       sync.Mutex
	attempts []string
	sent     []string
	starts   int
	stops    int
}

func (s *scriptedChannel) Name() string          { return s.name }
func (s *scriptedChannel) MaxMessageLength() int { return s.maxLen }

func (s *scriptedChannel) Start(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
	return s.startErr
}

func (s *scriptedChannel) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops++
	return s.stopErr
}

func (s *scriptedChannel) Send(_ context.Context, msg bus.OutboundMessage) error {
	if s.sendGate != nil {
		<-s.sendGate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, msg.Content)
	if s.sendErr != nil {
		return s.sendErr
	}
	s.sent = append(s.sent, msg.Content)
	return nil
}

func (s *scriptedChannel) snapshot() (attempts, sent []string, starts, stops int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.attempts...), append([]string(nil), s.sent...), s.starts, s.stops
}

func TestManagerNamesListsEveryChannel(t *testing.T) {
	m := NewManager(bus.New(), []Channel{
		&scriptedChannel{name: "beta"},
		&scriptedChannel{name: "alpha"},
	})
	got := m.Names()
	sort.Strings(got)
	if len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Errorf("Names() = %v, want [alpha beta]", got)
	}
	if names := NewManager(bus.New(), nil).Names(); len(names) != 0 {
		t.Errorf("Names() with no channels = %v, want empty", names)
	}

	// Serves answers the question a proactive sender has to ask before
	// addressing a message: is anyone running who can deliver this? A
	// configured channel is not one until it has actually started.
	if m.Serves("alpha") {
		t.Error("Serves claimed a channel that has not been started")
	}
	m.Start(t.Context())
	if !m.Serves("alpha") {
		t.Error("Serves said no to a running channel")
	}
	if m.Serves("cron") || m.Serves("") {
		t.Error("Serves claimed a channel it never started")
	}
}

// answersOnly is a connector told never to speak first.
type answersOnly struct{ *scriptedChannel }

func (answersOnly) AcceptsUnprompted() bool { return false }

func TestTakesUnpromptedAsksTheConnectorAndWhetherItRuns(t *testing.T) {
	m := NewManager(bus.New(), []Channel{
		&scriptedChannel{name: "alpha"},
		answersOnly{&scriptedChannel{name: "quiet"}},
	})
	if m.TakesUnprompted("alpha") {
		t.Error("a channel that is not running took a message")
	}
	m.Start(t.Context())
	for name, want := range map[string]bool{"alpha": true, "quiet": false, "nobody": false} {
		if got := m.TakesUnprompted(name); got != want {
			t.Errorf("TakesUnprompted(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestManagerStopStopsEveryChannelDespiteAnError(t *testing.T) {
	failing := &scriptedChannel{name: "failing", stopErr: errors.New("stop refused")}
	healthy := &scriptedChannel{name: "healthy"}
	m := NewManager(bus.New(), []Channel{failing, healthy})

	m.Stop()

	for _, ch := range []*scriptedChannel{failing, healthy} {
		if _, _, _, stops := ch.snapshot(); stops != 1 {
			t.Errorf("channel %s stopped %d times, want 1", ch.name, stops)
		}
	}
}

func TestManagerStartStartsHealthyChannelsWhenOneFails(t *testing.T) {
	failing := &scriptedChannel{name: "failing", startErr: errors.New("start refused")}
	healthy := &scriptedChannel{name: "healthy"}
	m := NewManager(bus.New(), []Channel{failing, healthy})

	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	cancel()
	m.Stop()

	for _, ch := range []*scriptedChannel{failing, healthy} {
		if _, _, starts, _ := ch.snapshot(); starts != 1 {
			t.Errorf("channel %s started %d times, want 1", ch.name, starts)
		}
	}
}

// typingChannel is a scriptedChannel that can also show a typing indicator.
type typingChannel struct {
	scriptedChannel
	mu    sync.Mutex
	calls []string // "chatID:on" / "chatID:off"
}

func (c *typingChannel) SetTyping(chatID string, on bool) {
	state := "off"
	if on {
		state = "on"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, chatID+":"+state)
}

func (c *typingChannel) typingCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// interimChannel is a scriptedChannel that remembers whether each delivery
// was flagged as an in-progress note.
type interimChannel struct {
	scriptedChannel
	mu    sync.Mutex
	flags []bool
}

func (c *interimChannel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	c.mu.Lock()
	c.flags = append(c.flags, msg.Interim)
	c.mu.Unlock()
	return c.scriptedChannel.Send(ctx, msg)
}

func (c *interimChannel) interimFlags() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]bool(nil), c.flags...)
}

func TestSetTypingRoutesSessionKeysToTheirChannel(t *testing.T) {
	typer := &typingChannel{scriptedChannel: scriptedChannel{name: "telegram"}}
	plain := &scriptedChannel{name: "sms"} // no Typer: must be skipped, not panic
	m := NewManager(bus.New(), []Channel{typer, plain})

	m.SetTyping("telegram:42", true)
	m.SetTyping("telegram:42", false)
	m.SetTyping("sms:9", true)
	m.SetTyping("ghost:1", true) // a channel this manager does not own
	m.SetTyping("no-chat-id", true)

	got := typer.typingCalls()
	want := []string{"42:on", "42:off"}
	if len(got) != len(want) {
		t.Fatalf("typing calls = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("typing call %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSetTypingSplitsOnTheFirstColonOnly(t *testing.T) {
	typer := &typingChannel{scriptedChannel: scriptedChannel{name: "telegram"}}
	m := NewManager(bus.New(), []Channel{typer})

	m.SetTyping("telegram:-100:99", true) // supergroup ids carry their own colons

	if got := typer.typingCalls(); len(got) != 1 || got[0] != "-100:99:on" {
		t.Errorf("typing calls = %v, want the full chat id after the first colon", got)
	}
}

func TestInterimPublishesAnInProgressNoteToItsChannel(t *testing.T) {
	b := bus.New()
	m := NewManager(b, []Channel{&scriptedChannel{name: "telegram"}})

	m.Interim("telegram:-100:99", "Looking that up now.")
	m.Interim("ghost:1", "nobody owns this channel")
	m.Interim("no-chat-id", "no colon, no chat")

	select {
	case msg := <-b.Outbound():
		if msg.Channel != "telegram" || msg.ChatID != "-100:99" {
			t.Errorf("interim routed to %s:%s", msg.Channel, msg.ChatID)
		}
		if msg.Content != "Looking that up now." || !msg.Interim {
			t.Errorf("interim message = %+v, want the note flagged as interim", msg)
		}
	default:
		t.Fatal("nothing published for an owned channel")
	}
	select {
	case msg := <-b.Outbound():
		t.Errorf("published %+v for a session this manager does not own", msg)
	default:
	}
}

func TestDeliverKeepsChunksOfAnInterimNoteInterim(t *testing.T) {
	ch := &interimChannel{scriptedChannel: scriptedChannel{name: "telegram", maxLen: 6}}
	m := NewManager(bus.New(), []Channel{ch})

	m.deliver(context.Background(), bus.OutboundMessage{
		Channel: "telegram", ChatID: "1", Content: "checking the weather", Interim: true,
	})

	flags := ch.interimFlags()
	if len(flags) < 2 {
		t.Fatalf("interim flags = %v, want one per chunk", flags)
	}
	for i, interim := range flags {
		if !interim {
			t.Errorf("chunk %d lost the interim flag", i)
		}
	}
}

func TestDeliverDropsMessagesForUnknownChannels(t *testing.T) {
	known := &scriptedChannel{name: "known"}
	m := NewManager(bus.New(), []Channel{known})
	m.sleep = func(context.Context, time.Duration) { t.Error("unknown channel should not trigger a retry sleep") }

	m.deliver(context.Background(), bus.OutboundMessage{Channel: "ghost", ChatID: "1", Content: "hello"})

	if attempts, _, _, _ := known.snapshot(); len(attempts) != 0 {
		t.Errorf("known channel received %v for an unknown-channel message", attempts)
	}
}

func TestDeliverStopsSendingChunksOnceRetriesAreExhausted(t *testing.T) {
	ch := &scriptedChannel{name: "flaky", maxLen: 6, sendErr: errors.New("permanent failure")}
	m := NewManager(bus.New(), []Channel{ch})
	var slept []time.Duration
	m.sleep = func(_ context.Context, d time.Duration) { slept = append(slept, d) }

	m.deliver(context.Background(), bus.OutboundMessage{
		Channel: "flaky", ChatID: "1", Content: "aaaaa bbbbb ccccc",
	})

	attempts, sent, _, _ := ch.snapshot()
	if len(attempts) != 3 {
		t.Fatalf("attempts = %v, want 3 attempts at the first chunk only", attempts)
	}
	for i, a := range attempts {
		if a != "aaaaa" {
			t.Errorf("attempt %d = %q, want the first chunk %q (later chunks must not be sent)", i, a, "aaaaa")
		}
	}
	if len(sent) != 0 {
		t.Errorf("sent = %v, want nothing delivered", sent)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 6 * time.Second}
	if len(slept) != len(want) {
		t.Fatalf("backoff sleeps = %v, want %v", slept, want)
	}
	for i, d := range slept {
		if d != want[i] {
			t.Errorf("backoff sleep %d = %v, want %v", i, d, want[i])
		}
	}
}

func TestDeliverAbandonsRetriesWhenContextIsCancelled(t *testing.T) {
	ch := &scriptedChannel{name: "flaky", sendErr: errors.New("permanent failure")}
	m := NewManager(bus.New(), []Channel{ch})
	m.sleep = func(context.Context, time.Duration) { t.Error("slept after the context was cancelled") }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.deliver(ctx, bus.OutboundMessage{Channel: "flaky", ChatID: "1", Content: "hello"})

	if attempts, _, _, _ := ch.snapshot(); len(attempts) != 1 {
		t.Errorf("attempts = %v, want a single attempt before the cancelled context aborts the retry loop", attempts)
	}
}

func TestSleepCtxReturnsImmediatelyOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	sleepCtx(ctx, time.Hour)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("sleepCtx waited %v on a cancelled context, want an immediate return", elapsed)
	}
}

func TestSleepCtxReturnsWhenTheTimerFires(t *testing.T) {
	start := time.Now()
	sleepCtx(context.Background(), time.Millisecond)
	if elapsed := time.Since(start); elapsed < time.Millisecond {
		t.Errorf("sleepCtx returned after %v, want at least 1ms", elapsed)
	}
}

func TestSplitMessageEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		content string
		limit   int
		want    []string
	}{
		{"zero limit means unlimited", "any content at all", 0, []string{"any content at all"}},
		{"negative limit means unlimited", "any content at all", -10, []string{"any content at all"}},
		{"content exactly at the limit is one chunk", "12345", 5, []string{"12345"}},
		{"content one over the limit splits", "123456", 5, []string{"12345", "6"}},
		{"empty content is one empty chunk", "", 10, []string{""}},
		{"a single word longer than the limit is hard-cut", "abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitMessage(tc.content, tc.limit)
			if len(got) != len(tc.want) {
				t.Fatalf("SplitMessage(%q, %d) = %q, want %q", tc.content, tc.limit, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("chunk %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
			if joined := strings.Join(got, ""); tc.limit > 0 && !strings.Contains(tc.content, " ") && joined != tc.content {
				t.Errorf("rejoined = %q, want the original content %q", joined, tc.content)
			}
		})
	}
}

func TestBuildSkipsChannelsWhoseFactoryFails(t *testing.T) {
	Register("build-err", func(json.RawMessage, *bus.MessageBus) (Channel, error) {
		return nil, errors.New("missing credentials")
	})
	Register("build-ok", func(json.RawMessage, *bus.MessageBus) (Channel, error) {
		return &scriptedChannel{name: "build-ok"}, nil
	})

	built := Build(map[string]json.RawMessage{
		"build-err": json.RawMessage(`{}`),
		"build-ok":  json.RawMessage(`{}`),
	}, bus.New())

	if len(built) != 1 || built[0].Name() != "build-ok" {
		t.Errorf("Build() = %v, want only the channel whose factory succeeded", built)
	}
}

func TestBuildSkipsMalformedConfigSections(t *testing.T) {
	Register("build-strict", func(raw json.RawMessage, _ *bus.MessageBus) (Channel, error) {
		var cfg struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, err
		}
		return &scriptedChannel{name: "build-strict"}, nil
	})

	built := Build(map[string]json.RawMessage{
		"build-strict": json.RawMessage(`{"token":`),
	}, bus.New())

	if len(built) != 0 {
		t.Errorf("Build() = %v, want nothing built from a malformed config section", built)
	}
}

func TestRegisteredIncludesRegisteredFactories(t *testing.T) {
	Register("build-listed", func(json.RawMessage, *bus.MessageBus) (Channel, error) {
		return &scriptedChannel{name: "build-listed"}, nil
	})
	for _, n := range Registered() {
		if n == "build-listed" {
			return
		}
	}
	t.Errorf("Registered() = %v, want it to include build-listed", Registered())
}

// A question can only ride a channel whose conversation goes both ways over
// the bus: a plain chat qualifies, a connector that runs its own turns (the
// phone, voice) does not, and neither does a channel nothing serves.
func TestConversationalIsTheBusRidingChats(t *testing.T) {
	chat := &fakeChannel{name: "telegram"}
	caller := &turnRunner{fakeChannel: fakeChannel{name: "phone"}}
	m := NewManager(bus.New(), []Channel{chat, caller})
	if !m.Conversational("telegram") {
		t.Error("a bus-riding chat was not conversational")
	}
	if m.Conversational("phone") {
		t.Error("a connector that runs its own turns counted as conversational")
	}
	if m.Conversational("matrix") {
		t.Error("a channel nothing serves counted as conversational")
	}
}

// localizedChannel is a connector whose replies are heard in one language,
// the way a synthesized voice's are.
type localizedChannel struct {
	scriptedChannel
	language string
}

func (l *localizedChannel) Language() string { return l.language }

func TestManagerLanguageIsTheConnectorsWhereItFixesOne(t *testing.T) {
	m := NewManager(bus.New(), []Channel{
		&localizedChannel{scriptedChannel: scriptedChannel{name: "voice"}, language: "es"},
		&scriptedChannel{name: "telegram"},
	})
	if got := m.Language("voice"); got != "es" {
		t.Errorf("Language(voice) = %q, want es", got)
	}
	// A written chat has no fixed language, and neither does a channel
	// nothing serves: both mean "match the user's own".
	for _, name := range []string{"telegram", "cron", ""} {
		if got := m.Language(name); got != "" {
			t.Errorf("Language(%q) = %q, want blank", name, got)
		}
	}
}

// The audit's sixth probe: a connector whose Start failed still reported as
// reachable, so the heartbeat, a cron result and the restart notice were all
// addressed to a channel that would drop them. Configured, started and running
// are three different states.
func TestAFailedConnectorIsNotAnAddress(t *testing.T) {
	failing := &scriptedChannel{name: "voice", startErr: errors.New("no microphone")}
	healthy := &scriptedChannel{name: "telegram"}
	m := NewManager(bus.New(), []Channel{failing, healthy})
	m.Start(t.Context())

	if m.Serves("voice") {
		t.Error("a connector that refused to start still reports as reachable")
	}
	if !m.Serves("telegram") {
		t.Error("a connector that started does not report as reachable")
	}
	if got := m.Running(); len(got) != 1 || got[0] != "telegram" {
		t.Errorf("Running() = %v, want only the connector that came up", got)
	}
	// Names is what is configured, which is a different question and still
	// answered: a channel that failed has to be visible somewhere.
	if len(m.Names()) != 2 {
		t.Errorf("Names() = %v, want both configured channels", m.Names())
	}
	if failed := m.Failed(); failed["voice"] != "no microphone" {
		t.Errorf("Failed() = %v, want the reason voice did not come up", failed)
	}
}

// A message that has left the queue is not delivered — it is being delivered,
// possibly through two retries and a backoff. The reload waits on both counts,
// and the queue length alone cannot see the second.
func TestInFlightCountsAMessageThePumpIsStillDelivering(t *testing.T) {
	held := make(chan struct{})
	ch := &scriptedChannel{name: "slow", sendGate: held}
	b := bus.New()
	m := NewManager(b, []Channel{ch})
	m.Start(t.Context())

	if got := m.InFlight(); got != 0 {
		t.Fatalf("InFlight() = %d before anything was published", got)
	}
	b.PublishOutbound(bus.OutboundMessage{Channel: "slow", ChatID: "1", Content: "hello"})

	deadline := time.Now().Add(2 * time.Second)
	for m.InFlight() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a message being delivered was never counted as in flight")
		}
		time.Sleep(time.Millisecond)
	}
	if got := b.PendingOutbound(); got != 0 {
		t.Errorf("PendingOutbound() = %d, want the queue empty while the send is running", got)
	}
	close(held)

	for m.InFlight() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the delivered message is still counted as in flight")
		}
		time.Sleep(time.Millisecond)
	}
}

// audibleChannel knows who is in the room, the way the microphone does.
type audibleChannel struct {
	scriptedChannel
	audience string
}

func (a *audibleChannel) Audience(string) string { return a.audience }

// The manager is where a delayed answer asks who can hear it. Only a
// connector that can tell answers; every other one leaves the question alone
// rather than guessing an empty room.
func TestManagerAsksAConnectorWhoCanHearTheReply(t *testing.T) {
	ears := &audibleChannel{scriptedChannel: scriptedChannel{name: "voice"}}
	deaf := &scriptedChannel{name: "telegram"}
	m := NewManager(bus.New(), []Channel{ears, deaf})

	if got := m.Audience("voice", "local"); got != "" {
		t.Errorf("Audience() on an empty room = %q, want blank", got)
	}
	ears.audience = tools.AudienceShared
	if got := m.Audience("voice", "local"); got != tools.AudienceShared {
		t.Errorf("Audience() with company present = %q, want shared", got)
	}
	if got := m.Audience("telegram", "7"); got != "" {
		t.Errorf("a connector that cannot tell answered %q", got)
	}
	if got := m.Audience("nosuch", "1"); got != "" {
		t.Errorf("an unknown channel answered %q", got)
	}
}

// A text whose carrier was slow to answer went out three times.
func TestDeliverDoesNotRepeatWhatMayHaveArrived(t *testing.T) {
	ch := &scriptedChannel{name: "sms", maxLen: 6, sendErr: fmt.Errorf("the carrier: %w", ErrUnconfirmed)}
	m := NewManager(bus.New(), []Channel{ch})
	m.sleep = func(context.Context, time.Duration) { t.Error("waited to send it again") }

	m.deliver(context.Background(), bus.OutboundMessage{Channel: "sms", ChatID: "1", Content: "aaaaa bbbbb"})
	if attempts, _, _, _ := ch.snapshot(); len(attempts) != 2 || attempts[0] != "aaaaa" || attempts[1] != "bbbbb" {
		t.Errorf("sent %v, want each part once", attempts)
	}
}
