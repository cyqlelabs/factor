package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/decision"
	"github.com/cyqlelabs/factor/internal/ledger"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/session"
	"github.com/cyqlelabs/factor/internal/tools"
	"github.com/cyqlelabs/factor/internal/trace"
)

// ChatProvider is what the loop needs from the provider layer (satisfied by
// *provider.Chain; tests use scripted fakes).
type ChatProvider interface {
	Chat(ctx context.Context, req *provider.Request) (*provider.Response, error)
}

const steeringBuffer = 8

// errEmptyAnswer is a turn that finished with no tool call and nothing to
// say, twice in a row. It is a provider fault rather than anything the user
// did — see the reasoning-field case in provider.answerOf — and it is the one
// failure that looks like working software: the channel has nothing to send,
// so it sends nothing, and a spoken conversation ends without anyone knowing
// it ended. So it is reported as a failure, and the channel says something.
var errEmptyAnswer = errors.New("the model returned an empty reply")

// claimRetry is how often a synchronous turn that must own its session
// re-checks whether the live one has ended.
const claimRetry = 200 * time.Millisecond

// interruptedTool stands in for a tool result a cancelled turn never got. It
// says the turn was interrupted and says nothing about the tool, because the
// next turn reads this line as fact — and a bare "context canceled" reads as
// the tool being broken when all that happened is that the user spoke again.
const interruptedTool = "This tool call was cut short: the turn was interrupted before it finished. " +
	"That says nothing about whether the tool works — do not report it as a failure. " +
	"Where it sends or changes something, check whether it already has before doing it again."

// cutShort follows the answer of a tool that had finished when its turn was
// cancelled. People talk over a turn while it works, and what it had done by
// then stays done: with the answer thrown away, the next turn sent the same
// message a second time.
const cutShort = "\n\n[The turn was interrupted just as this call finished, so nobody has been told of it.]"

// turn tracks one in-flight session turn; extra inbound messages for the
// same session land in the steering queue and are injected between
// iterations instead of queuing a second turn.
type turn struct {
	steering chan bus.InboundMessage
	// audience is who could hear the turn when it was claimed. Steering is
	// refused across a widening of it: a message somebody else can hear must
	// not be answered by a turn whose recall was scoped to a private one.
	audience string
	// busDriven marks a turn dispatched off the inbound bus, whose reply
	// leaves on the outbound one — a chat, as opposed to a connector running
	// its own turn (voice, the phone) or a caller waiting synchronously
	// (cron, jobs). Only such a turn may ask a question on its own channel:
	// the answer has to be able to arrive the same way the question left.
	busDriven bool
	// ask, when non-nil, is a question ask_user has standing on this turn's
	// chat: the next inbound message the user writes there is its answer,
	// not steering. Guarded by Loop.mu, like the map this turn lives in.
	ask chan bus.InboundMessage
	// heard is what the user last said to this turn, and when.
	heard tools.Heard
}

type Loop struct {
	cfg  *config.Config
	bus  *bus.MessageBus
	chat ChatProvider
	// utility is the chain for calls the user never reads. Nil means they
	// share the conversation's chain.
	utility ChatProvider
	// light is the chain for the line said while a turn is still working.
	// Nil turns the filler off, which is what a Factor with no provider at
	// all has.
	light ChatProvider
	// How long a turn may run in silence before the filler speaks, and how
	// often it speaks after that: one pair for a spoken turn and one for a
	// written chat. See fillerGrace.
	fillGrace        time.Duration
	fillEvery        time.Duration
	fillGraceWritten time.Duration
	fillEveryWritten time.Duration
	// lightFault reports the filler chain failing once rather than on every
	// turn. A model name that does not exist on this account fails the same
	// way a timeout does and is the far likelier of the two, so a dead
	// filler has to be findable — and a line per turn for a feature nobody
	// is waiting on is how a log stops being read.
	lightFault sync.Once
	registry   *tools.Registry
	sessions   *session.Store
	builder    *ContextBuilder
	ambient    *memory.Ambient

	// open is the messages being answered, on disk for the process after this
	// one, and reloading says that it starts as soon as this one is gone. See
	// KeepTurns.
	open      *ledger.Ledger[openTurn]
	waiting   atomic.Int64 // numbers the messages kept while they wait for a turn
	reloading atomic.Bool
	left      []ledger.Entry[openTurn]

	mu        sync.Mutex
	active    map[string]*turn
	awaiting  map[string][]*awaited // session → the numbers asked for there
	sem       chan struct{}
	wg        sync.WaitGroup
	compactMu sync.Mutex

	watchMu sync.RWMutex
	watcher func(Activity)

	lastMu         sync.Mutex
	lastChats      []chatAddr // the last chat on each channel, most recent first
	reachable      func(channel string) bool
	unprompted     func(channel string) bool
	scheduled      func(taskID string) (channel, chatID string, ok bool)
	conversational func(channel string) bool
	languageOf     func(channel string) string
	audienceOf     func(channel, chatID string) string

	// seen is every session this process has run a turn for, with the tool
	// context it ran under. Idle compaction works from it rather than from
	// the session directory because the store names files by a sanitized key
	// it cannot invert — and compacting under a key that is nearly right
	// bills the cost to a session that does not exist.
	seenMu sync.Mutex
	seen   map[string]tools.ToolContext

	// pendingInduce is the last skill-worthy turn per session, waiting for
	// the session to go quiet before it is distilled into the catalog.
	induceMu      sync.Mutex
	pendingInduce map[string]induceCandidate

	// skillUseMu serializes the read-modify-write of the record of how
	// learned skills fared in use, which turns in different sessions share.
	skillUseMu sync.Mutex
	learnMu    sync.Mutex // held while a skill is distilled and written

	windowFor func() int // context length of the models in play; 0 = unknown

	// tracer keeps the local record of what each turn did. Nil is tracing
	// switched off, and every call on it is nil-safe.
	tracer *trace.Recorder

	// versioner records a change the agent made to its own workspace. Nil
	// when the workspace is not under version control.
	versioner func(what string)

	// decider answers the typed judgements in policy.go — is this reply
	// backed by its trajectory, what kind of stall is this, is this turn
	// worth a skill. Nil leaves every policy on its deterministic half.
	decider  *decision.Decider
	policies Policies
}

func NewLoop(cfg *config.Config, b *bus.MessageBus, chat ChatProvider, registry *tools.Registry,
	sessions *session.Store, builder *ContextBuilder, ambient *memory.Ambient) *Loop {
	chats := loadLastChannel()
	return &Loop{
		cfg:              cfg,
		bus:              b,
		chat:             chat,
		registry:         registry,
		sessions:         sessions,
		builder:          builder,
		ambient:          ambient,
		active:           map[string]*turn{},
		awaiting:         map[string][]*awaited{},
		seen:             map[string]tools.ToolContext{},
		pendingInduce:    map[string]induceCandidate{},
		sem:              make(chan struct{}, cfg.Agent.MaxConcurrentTurns),
		lastChats:        chats,
		fillGrace:        fillerGrace,
		fillEvery:        fillerInterval,
		fillGraceWritten: fillerGraceWritten,
		fillEveryWritten: fillerIntervalWritten,
	}
}

// WithUtility points the housekeeping calls — the compaction summary and the
// induction verdict — at their own chain. Nil leaves them on the main one.
func (l *Loop) WithUtility(chat ChatProvider) *Loop {
	l.utility = chat
	return l
}

// WithLight points the filler — the line said while a turn is still working —
// at its own chain. Nil leaves a turn to say what it says for itself.
func (l *Loop) WithLight(chat ChatProvider) *Loop {
	l.light = chat
	return l
}

// NoteFeedback records a correction against whatever turn is running on a
// session, for connectors that know something the loop cannot see.
//
// The loop already recognizes the two corrections that reach it directly: a
// message steered into a live turn, and a turn the user cancelled — on voice,
// by talking over the answer, which lands as an interrupted outcome. This is
// for everything else a channel can tell that the loop cannot.
//
// It is deliberately a note and not a verdict. Nothing here changes an answer;
// it only makes the moments the user pushed back findable afterwards, which is
// the difference between a record of what Factor did and a record of how well
// it did it.
func (l *Loop) NoteFeedback(sessionKey, kind, detail string) {
	l.tracer.Event(sessionKey, kind, detail)
}

// WithVersioner installs the hook that records a workspace change somewhere
// it can be read back. Nil leaves the workspace unversioned.
func (l *Loop) WithVersioner(commit func(what string)) *Loop {
	l.versioner = commit
	return l
}

func (l *Loop) noteWorkspaceChange(what string) {
	if l.versioner != nil {
		l.versioner(what)
	}
}

// WithTracer installs the turn recorder. Nil leaves tracing off.
func (l *Loop) WithTracer(r *trace.Recorder) *Loop {
	l.tracer = r
	return l
}

// utilityChat is the chain for work the user never reads. It falls back to the
// conversation's own chain, so an unconfigured Factor behaves exactly as it
// did before the split existed.
func (l *Loop) utilityChat() ChatProvider {
	if l.utility != nil {
		return l.utility
	}
	return l.chat
}

// lightChat is the chain the filler runs on. Unlike utilityChat it does not
// fall back to the conversation's own chain: that chain is the thing the user
// is already waiting on, at the reasoning effort and prompt size that made
// them wait, and asking it to explain itself would arrive after the answer.
func (l *Loop) lightChat() ChatProvider { return l.light }

// Run drains the inbound bus until ctx is cancelled. One live turn per
// session key; overflow becomes steering. It also sweeps for sessions that
// have gone quiet, which is when tidying them is free.
func (l *Loop) Run(ctx context.Context) {
	sweep := time.NewTicker(idleSweepEvery)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			l.keepQueued()
			l.wg.Wait()
			return
		case <-sweep.C:
			l.Sweep(ctx)
		case msg := <-l.bus.Inbound():
			l.dispatch(ctx, msg)
		}
	}
}

// Sweep does what waits for a session to go quiet: compacting it and learning
// from it. It starts the work and returns; WaitBackground waits for it.
func (l *Loop) Sweep(ctx context.Context) {
	l.compactIdleSessions(ctx)
	l.induceIdleSessions(ctx)
}

const (
	// idleSweepEvery is how often quiet sessions are looked for. Compaction
	// is not urgent — nobody is waiting on it — so the sweep is lazy.
	idleSweepEvery = 5 * time.Minute
	// idleCompactAfter is how long a session must sit untouched before it is
	// compacted unasked. Long enough that a pause for coffee does not spend
	// an LLM call, short enough that a conversation left in the morning is
	// tidy by the afternoon.
	idleCompactAfter = 20 * time.Minute
)

// compactIdleSessions compacts every session that has gone quiet and grown
// past the budget, so the summarizing call is paid while nobody is waiting
// rather than in front of the user's first message after they come back.
//
// It is the same compaction the end of a turn triggers, on a different clock.
// A session with a live turn is left alone: not because concurrent appends
// are unsafe — the cut offset is absolute against an append-only log for
// exactly that reason — but because a session being spoken to is not idle,
// and the turn that ends will consider it anyway.
func (l *Loop) compactIdleSessions(ctx context.Context) {
	for key, toolCtx := range l.idleSessions() {
		l.wg.Add(1)
		go func(key string, toolCtx tools.ToolContext) {
			defer l.wg.Done()
			slog.Info("compacting an idle session", "session", key)
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if err := l.compact(tools.WithToolContext(cctx, toolCtx), key); err != nil {
				slog.Warn("idle compaction failed", "session", key, "error", err)
			}
		}(key, toolCtx)
	}
}

// idleSessions returns the sessions worth compacting right now, resolved
// under the locks before any of the work starts.
func (l *Loop) idleSessions() map[string]tools.ToolContext {
	l.seenMu.Lock()
	candidates := make(map[string]tools.ToolContext, len(l.seen))
	for key, toolCtx := range l.seen {
		candidates[key] = toolCtx
	}
	l.seenMu.Unlock()

	l.mu.Lock()
	for key := range l.active {
		delete(candidates, key)
	}
	l.mu.Unlock()

	for key := range candidates {
		last, ok := l.sessions.LastActivity(key)
		if !ok || time.Since(last) < idleCompactAfter {
			delete(candidates, key)
			continue
		}
		history, err := l.sessions.History(key)
		if err != nil || !l.needsCompaction(history) {
			delete(candidates, key)
		}
	}
	return candidates
}

// noteSession records a session as one this process can tidy later.
func (l *Loop) noteSession(in turnInput) {
	l.seenMu.Lock()
	defer l.seenMu.Unlock()
	l.seen[in.sessionKey] = in.toolCtx
}

// claim registers a live turn for key, or steers msg into the existing one.
// The steering send happens under l.mu — the same lock release drains under —
// so a message can never slip into a turn that has already been released.
//
// steer says whether msg may be folded into a turn already running rather
// than becoming one of its own. It reports whether the caller owns the turn
// and, when it does not, whether msg was handed to the turn that is running.
// That second answer is what a synchronous caller needs: a message the live
// turn took is already on its way to an answer, and one it could not take
// must still be waited out rather than dropped on the floor.
func (l *Loop) claim(key string, msg *bus.InboundMessage, steer, busDriven bool) (t *turn, owned, steered bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if live, running := l.active[key]; running {
		if !steer {
			return nil, false, false
		}
		if widensAudience(msg.Audience, live.audience) {
			// The room filled up while this turn was running. Folding the new
			// message in would answer it out of a context recalled for a
			// private conversation, in front of whoever just arrived.
			slog.Info("not steering across a wider audience; waiting for the turn",
				"session", key, "turn_audience", live.audience, "message_audience", msg.Audience)
			return nil, false, false
		}
		if live.ask != nil && !msg.System && msg.Resume == "" {
			// The turn has a question standing on this chat, and this is the
			// user's next word there: it is the answer, not steering. A
			// subsystem's message never is — a job finishing while the user
			// is being asked something must not answer for them.
			select {
			case live.ask <- *msg:
				slog.Info("inbound message answers the turn's question", "session", key)
				return nil, false, true
			default:
				// The answer slot is already full; the rest is steering.
			}
		}
		if len(live.steering) == cap(live.steering) {
			slog.Warn("steering queue full", "session", key)
			return nil, false, false
		}
		waiting := *msg
		if busDriven {
			// On disk before the turn can read it, which is what closes the
			// entry. The turn may be in a tool call for minutes, and the chat
			// counts the message as delivered.
			waiting = l.keepUnheard(waiting)
		}
		live.steering <- waiting // there is room: only claim sends, under mu
		slog.Info("steering message into live turn", "session", key)
		return nil, false, true
	}
	t = &turn{steering: make(chan bus.InboundMessage, steeringBuffer), audience: msg.Audience, busDriven: busDriven}
	l.active[key] = t
	return t, true, false
}

// widensAudience reports whether a message reaches more people than the turn
// it would be folded into was claimed for. Only that direction is refused:
// the reverse — the guest left, and the message is private again — costs the
// turn nothing but the shared-only recall it already had.
func widensAudience(message, live string) bool {
	return message == tools.AudienceShared && live != tools.AudienceShared
}

// release removes the claim and returns any steering messages that arrived
// too late for the finished turn, so the caller can republish them as fresh
// inbound work instead of losing them.
func (l *Loop) release(key string, t *turn) []bus.InboundMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.active, key)
	var leftover []bus.InboundMessage
	for {
		select {
		case msg := <-t.steering:
			leftover = append(leftover, msg)
		default:
			return leftover
		}
	}
}

func (l *Loop) dispatch(ctx context.Context, msg bus.InboundMessage) {
	key := msg.SessionKey()
	// A remote agent's turn only ever runs through ProcessRemote, which
	// applies its grant; one off the bus would run with nothing withheld.
	if msg.Channel == remoteChannel {
		slog.Warn("dropped a bus message for another agent's session", "session", key)
		return
	}
	// What a scheduled task started — a call, a job — ends after the task has
	// reported, and a schedule is no chat to answer in: it goes where the task
	// itself reports.
	to, outlet := chatAddr{Channel: msg.Channel, ChatID: msg.ChatID}, ""
	if msg.Channel == "cron" {
		if ch, chat, ok := l.scheduledChat(msg.ChatID); ok {
			to, outlet = chatAddr{Channel: ch, ChatID: chat}, ch
		}
	}
	// Who can hear this is asked again here rather than trusted from the
	// publisher. A background job's completion was queued when the work
	// started and a channel's own reading of the room is current, so a
	// result composed for an empty room is rescoped before it is composed
	// rather than withheld after.
	if now := l.audienceAt(to.Channel, to.ChatID); widensAudience(now, msg.Audience) {
		slog.Info("widening a message's audience to the room it will be answered in",
			"session", key, "was", msg.Audience, "now", now)
		msg.Audience = now
	}
	if l.numberTyped(key, msg) {
		l.open.Close(msg.Kept)
		l.recordLastChannel(msg)
		return
	}
	t, ok, steered := l.claim(key, &msg, true, true)
	if !ok {
		if !steered {
			l.open.Close(msg.Kept)
		}
		return
	}

	l.recordLastChannel(msg)
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer func() {
			for _, missed := range l.release(key, t) {
				if ctx.Err() != nil {
					l.keepUnheard(missed)
					continue
				}
				l.bus.PublishInbound(missed)
			}
		}()
		if ctx.Err() != nil {
			// The turn this one waited behind may have been cut off just now,
			// and its record is under the same key.
			l.keepUnheard(msg)
			return
		}
		select {
		case l.sem <- struct{}{}:
		default:
			// Behind other turns, so nothing has been done for it yet.
			l.open.Put(key, openTurn{Message: msg, At: time.Now()})
			l.open.Close(msg.Kept)
			select {
			case l.sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
		defer func() { <-l.sem }()

		l.open.Put(key, openTurn{Message: msg, At: time.Now(), Begun: true})
		l.open.Close(msg.Kept)
		reply, err := l.runTurn(ctx, msg, t, outlet, nil)
		if ctx.Err() != nil && l.open != nil {
			// The process is going, and nothing said now would be delivered.
			// The next one goes on from here.
			l.open.Put(key, openTurn{Message: msg, At: time.Now(), Begun: true, Reload: l.reloading.Load()})
			return
		}
		defer l.open.Close(key)
		if err != nil {
			slog.Error("turn failed", "session", key, "error", err)
			reply = fmt.Sprintf("Something went wrong: %v", err)
		}
		if strings.TrimSpace(reply) != "" {
			l.bus.PublishOutbound(bus.OutboundMessage{Channel: to.Channel, ChatID: to.ChatID, Content: reply})
		}
	}()
}

// ProcessDirect runs a synchronous turn outside the bus (CLI one-shot) with
// nobody listening for progress.
func (l *Loop) ProcessDirect(ctx context.Context, content, sessionKey string) (string, error) {
	return l.processDirect(ctx, false, content, sessionKey, "", "", "", nil)
}

// ProcessDelegated is ProcessDirect for a background job's sub-turn. It takes
// the audience the job was started under, because the work outlives the turn
// that asked for it: research delegated from a room with company in it is
// answered back into that room, and a sub-turn that ran with a blank audience
// recalled the private graph to do it.
func (l *Loop) ProcessDelegated(ctx context.Context, content, sessionKey, audience string) (string, error) {
	return l.processDirect(ctx, false, content, sessionKey, "", audience, "", nil)
}

// ProcessScheduled is ProcessDirect for a turn nobody asked for whose reply
// is delivered somewhere other than the session it runs in — a cron job
// reporting to the chat the user last used. outlet names that chat's
// channel, so the reply is composed for where it comes out: spoken where it
// is spoken, in the language the voice there speaks.
func (l *Loop) ProcessScheduled(ctx context.Context, content, sessionKey, outlet string) (string, error) {
	// A scheduled turn is composed for a chat it did not come from, so the
	// room it lands in is the one that governs it — and that room is whatever
	// it is now, hours after the schedule was written.
	return l.processDirect(ctx, false, content, sessionKey, "", l.audienceAt(outlet, ""), outlet, nil)
}

// ProcessDirectNotice runs a synchronous turn outside the bus and reports
// what the agent says on its way to the answer to notice, as it says it —
// the connector running the turn is the only place that line can arrive
// while it is still news. It honors the one-live-turn-per-session invariant:
// if the session is busy (e.g. an overlapping cron firing), it waits for
// the claim instead of interleaving histories.
//
// Waiting is right where the reply has to come back on the medium the
// request arrived on — a phone call is held open by the caller, and an
// answer published to the bus would be dialled as a second one. Where the
// connector is also served by the outbound pump, ProcessDirectSteering is
// the entry point that does not make the user wait in silence.
func (l *Loop) ProcessDirectNotice(ctx context.Context, content, sessionKey, speaker, audience string,
	notice func(string)) (string, error) {
	return l.processDirect(ctx, false, content, sessionKey, speaker, audience, "", notice)
}

// ProcessDirectSteering is ProcessDirectNotice for a connector whose replies
// also reach the user through its own Send. Where the session already has a
// turn running — a finished background job reporting back, a cron result —
// the message is folded into that turn as steering instead of queuing behind
// it, and this call returns nothing to say: the answer arrives with the
// running turn's reply, on the same channel.
//
// Queuing was the alternative, and it is worse than it looks. The user gets
// no acknowledgement, nothing is logged, and the next thing they say cancels
// the turn still waiting for its claim — so the question is not answered
// late, it is answered never. Steering also puts their words in front of the
// model while they are still what the conversation is about.
func (l *Loop) ProcessDirectSteering(ctx context.Context, content, sessionKey, speaker, audience string,
	notice func(string)) (string, error) {
	return l.processDirect(ctx, true, content, sessionKey, speaker, audience, "", notice)
}

func (l *Loop) processDirect(ctx context.Context, steer bool, content, sessionKey, speaker, audience, outlet string,
	notice func(string)) (string, error) {
	msg := bus.InboundMessage{Channel: "cli", ChatID: strings.TrimPrefix(sessionKey, "cli:"),
		Content: content, Speaker: speaker, Audience: audience}
	if idx := strings.IndexByte(sessionKey, ':'); idx > 0 {
		msg.Channel, msg.ChatID = sessionKey[:idx], sessionKey[idx+1:]
	}
	var t *turn
	for {
		t2, owned, steered := l.claim(sessionKey, &msg, steer, false)
		if owned {
			t = t2
			break
		}
		if steered {
			return "", nil // the live turn has it; its reply is the answer
		}
		// Not steered: either this caller must own its turn, or the live one
		// could not take the message. Both mean waiting, and losing it is
		// not an option.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(claimRetry):
		}
	}
	defer func() {
		for _, missed := range l.release(sessionKey, t) {
			l.bus.PublishInbound(missed)
		}
	}()
	// A spoken conversation is the user's last chat as much as a written
	// one: the heartbeat and the cron results follow them here, and
	// message_user already knows to look past it for a written chat.
	l.recordLastChannel(msg)
	return l.runTurn(ctx, msg, t, outlet, notice)
}

// ProcessEphemeral runs a history-less, memory-less turn (heartbeat). Its
// reply goes to the last chat the user used, so the turn is briefed for that
// chat: with no user message to take the medium or the language from, a
// check composed for nowhere comes out as a written page in English, read by
// a Spanish voice.
func (l *Loop) ProcessEphemeral(ctx context.Context, content string) (string, error) {
	tc := tools.ToolContext{Channel: "system", ChatID: "heartbeat", SessionKey: "system:heartbeat"}
	if ch, chat, ok := l.LastChannel(); ok {
		tc.Outlet = ch
		tc.Language = l.language(ch)
		// A check nobody asked for is still read out loud wherever the user
		// last was, so it is scoped to whoever is in that room now — the
		// same question a job's completion has to ask, for the same reason.
		tc.Audience = l.audienceAt(ch, chat)
	}
	return l.execute(ctx, turnInput{
		sessionKey: "system:heartbeat",
		content:    content,
		trigger:    "heartbeat",
		ephemeral:  true,
		toolCtx:    tc,
	}, &turn{steering: make(chan bus.InboundMessage, 1)})
}

type turnInput struct {
	sessionKey string
	content    string
	// resume is what the model reads in place of content, for a message whose
	// first turn was cut off by a restart.
	resume string
	// speaker names who said content, where the channel can tell. Blank is
	// the ordinary case: the chat is one person.
	speaker string
	// trigger names what started this turn — a person, cron, a job, the
	// heartbeat — because a trace has to tell an answer somebody is waiting
	// for from work nobody asked for.
	trigger   string
	ephemeral bool
	// notice hands the line the agent says on its way to an answer straight
	// back to whoever is running this turn, while it is still true. Nil for
	// turns nobody is waiting on synchronously; those are watched instead.
	notice  func(string)
	toolCtx tools.ToolContext
	// heard is what the turn has been told so far, and by whom.
	heard *tools.Heard
}

func (l *Loop) runTurn(ctx context.Context, msg bus.InboundMessage, t *turn, outlet string, notice func(string)) (string, error) {
	heardOn := msg.Channel
	if outlet != "" {
		heardOn = outlet
	}
	if msg.System {
		t.heard.Report()
	}
	reply, err := l.execute(ctx, turnInput{
		sessionKey: msg.SessionKey(),
		content:    msg.Content,
		resume:     msg.Resume,
		speaker:    msg.Speaker,
		trigger:    triggerOf(msg),
		notice:     notice,
		toolCtx: tools.ToolContext{Channel: msg.Channel, ChatID: msg.ChatID,
			SessionKey: msg.SessionKey(), Audience: msg.Audience,
			Outlet: outlet, Language: l.language(heardOn)},
	}, t)
	// A budget cap is a decision the user made, so it is answered rather
	// than reported as a breakage — and left out of memory, since "you ran
	// out of budget" is not a fact about the user worth recalling. Another
	// agent's task is the exception: its caller fails the task with the
	// reason, and needs the error to know there is one.
	if stop := cost.BudgetStop(err); stop != "" && msg.Channel != remoteChannel {
		return stop, nil
	}
	if err == nil && l.ambient != nil {
		// What the model made of a report is not a memory until the user has
		// spoken: a wrong account of a call was read back as what happened.
		account := reply
		if t.heard.Reported() {
			account = ""
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			// The speaker goes to memory as who said it, not as part of what
			// was said: the graph decides how to record a person, and a tag
			// meant for the prompt has no business becoming remembered text.
			switch trigger := triggerOf(msg); {
			case trigger == "user":
				// Their own words: a call Factor placed opens with why it was
				// placed, which the model wrote.
				l.ambient.StoreExchange(msg.Channel, msg.ChatID, msg.Audience, msg.Speaker, channel.Said(ctx, msg.Content), account)
			case trigger == "cron" && !msg.System:
				// A scheduled prompt is configuration, the same words every
				// run. Only what the run found is worth remembering.
				l.ambient.StoreAgentExchange(msg.Channel, msg.ChatID, msg.Audience, msg.Speaker, "", account)
			default:
				// Another agent's words, or a subsystem's, carry none of the
				// standing a person's do: the engine never prunes a person's.
				l.ambient.StoreAgentExchange(msg.Channel, msg.ChatID, msg.Audience, msg.Speaker, msg.Content, account)
			}
		}()
	}
	return reply, err
}

// markSpeaker tags a message with who said it, for the model's benefit. A
// bracketed name reads as an annotation rather than as something the user
// typed, which "Roxana: …" would not — that is a line a person could
// plausibly have spoken. Blank speaker, blank tag: the ordinary case where
// the conversation is one person and saying so every turn is noise.
func markSpeaker(speaker, content string) string {
	if speaker == "" {
		return content
	}
	return "[" + speaker + "] " + content
}

// Idle reports whether every session has finished its turn. The gateway
// asks before restarting itself: a reload mid-turn is an answer the user
// never gets.
func (l *Loop) Idle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.active) == 0
}

// WaitBackground blocks until async work (memory stores, compaction) drains,
// or the timeout passes. One-shot mode calls this so memory writes are not
// lost to process exit.
func (l *Loop) WaitBackground(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		l.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// execute is the turn state machine: assemble → chat → tools → steer → repeat.
func (l *Loop) execute(ctx context.Context, in turnInput, t *turn) (reply string, err error) {
	in.toolCtx.Trigger = in.trigger
	ctx = tools.WithToolContext(ctx, in.toolCtx)
	// A tool that runs many steps of its own asks this between them, so a
	// message the user sends mid-call ends the call rather than waiting it
	// out. The queue is read, not drained: the steering itself is folded in
	// where it always was, after the batch returns.
	ctx = tools.WithInterrupt(ctx, func() bool { return len(t.steering) > 0 })
	// And one that does what cannot be undone asks whether the user has had a
	// say since they were told of it.
	if in.toolCtx.ByPerson() {
		t.heard.Mark(channel.Said(ctx, in.content))
	}
	in.heard = &t.heard
	ctx = tools.WithHeard(ctx, in.heard)
	l.emit(in.sessionKey, PhaseContext, "")
	defer l.emit(in.sessionKey, PhaseDone, "")

	// The record of what this turn did outlives the turn, which is the whole
	// point: the phase watcher above is a live status line that nobody can
	// read afterwards.
	tr := l.tracer.Begin(in.sessionKey, in.trigger, in.speaker)
	if rt, ok := remoteFrom(ctx); ok {
		tr.Remote(rt.Peer, rt.Task)
	}
	defer func() { tr.End(turnOutcome(ctx, err), err) }()
	ctx = trace.WithTurn(ctx, tr)

	// Whatever the turn does not say for itself, the filler says. It is armed
	// before the history is loaded because the wait starts when the user
	// stops talking, not when the first provider call leaves.
	fill := l.fill(ctx, in)
	defer fill.stop()
	ctx = withFiller(ctx, fill)

	// Where the connector running this turn can say words as they come, the
	// turn's calls are streamed to it. See liveCall.
	var speech channel.Speech
	if !in.ephemeral {
		speech = channel.SpeechFrom(ctx)
	}

	var history []provider.Message
	if !in.ephemeral {
		// A call to somebody who is not the user starts from nothing. After one
		// that had ended on their "I have to go", the model answered the next
		// "hello" with a goodbye twelve times out of twelve. Somebody else
		// may pick up, too, and whoever asked for the call has the transcripts
		// of the others.
		if channel.NewCall(ctx) && withSomebodyCalled(in.toolCtx) {
			if err = l.sessions.SetSummary(in.sessionKey, "", 0); err != nil {
				return "", fmt.Errorf("start a new call: %w", err)
			}
		}
		if history, err = l.sessions.History(in.sessionKey); err != nil {
			return "", fmt.Errorf("load history: %w", err)
		}
		l.noteSession(in)
		fill.learn(history)
	}

	systemPrompt := l.builder.SystemPrompt()
	if in.toolCtx.Audience == tools.AudienceGuest {
		systemPrompt = l.builder.guestPrompt()
	}
	// The gap is read before the turn's own message is written, since writing
	// it is what makes the session recent again.
	gap := l.gapSince(in)
	if in.resume != "" {
		gap = 0 // the message says itself how long ago it was, and that it is not over
	}
	turnContext := l.builder.TurnContext(ctx, history, in.content, gap)
	// The speaker is marked on the message rather than in the prompt head:
	// the head is shared by every session and cached, and a name that
	// changes per utterance would fork it for the price of one line.
	told := in.content
	if in.resume != "" {
		told = in.resume
	}
	userMsg := provider.Message{Role: "user", Content: markSpeaker(in.speaker, told)}

	// The per-turn block sits between the conversation so far and this turn,
	// and a mid-turn rebuild has to put it back in the same seam. Counting
	// what the turn has written is what finds it again: the log is append-only,
	// so this turn is always its last thisTurn messages.
	thisTurn := 0
	record := func(msg provider.Message) error {
		if err := l.persist(in, msg); err != nil {
			return err
		}
		thisTurn++
		return nil
	}
	if err := record(userMsg); err != nil {
		return "", err
	}

	messages := l.assemble(systemPrompt, turnContext, in.sessionKey, in.ephemeral,
		history, []provider.Message{userMsg})
	overflowRecoveries := 0
	// How often the user corrected this turn while it ran. It decides
	// nothing about the answer and everything about whether the trajectory
	// is worth learning from.
	steered := 0
	// The learned skills this turn read, judged by how the turn went once it
	// is over: a correction after the read counts against the skill.
	reads := map[string]skillRead{}
	if !in.ephemeral {
		defer func() { l.judgeSkillUses(reads, steered, turnOutcome(ctx, err)) }()
	}

	// What the policies watch: the same call coming back the same way, how
	// many tools the turn has used, and whether its answer has already been
	// checked once — a second check is a loop of its own.
	stalls := newStallTracker()
	toolCalls := 0
	verified := false
	// An empty completion is asked again once per turn, not once per call.
	retriedEmpty := false
	// Answers that were overtaken by another message, where nothing but the
	// turn's reply reaches whoever is waiting.
	var unsent []string
	defer func() {
		if err == nil && len(unsent) > 0 {
			reply = strings.Join(append(unsent, reply), "\n\n")
		}
	}()

	budget := l.cfg.Agent.MaxToolIterations
	checkpointed := 0
	for iteration := 0; iteration < budget*turnStretches; iteration++ {
		// The budget is spent and the model is still working. A checkpoint
		// asks where things stand and hands it another stretch rather than
		// the wrap-up: see turnStretches.
		if stretch := iteration / budget; stretch > checkpointed {
			checkpointed = stretch
			tr.Event(trace.EventCheckpoint, "")
			slog.Info("tool-iteration budget spent; checkpointing and continuing",
				"session", in.sessionKey, "iterations", iteration, "stretch", stretch+1, "stretches", turnStretches)
			checkpoint := provider.Message{Role: "user", Content: checkpointNudge(ctx, iteration)}
			if err := record(checkpoint); err != nil {
				return "", err
			}
			messages = append(messages, checkpoint)
		}
		messages = l.trimInFlight(messages)
		markTail(messages)
		l.emit(in.sessionKey, PhaseThinking, "")
		req := &provider.Request{
			Messages:    messages,
			Tools:       l.registry.DefinitionsFor(ctx),
			MaxTokens:   l.cfg.Provider.MaxTokens,
			Temperature: l.cfg.Provider.Temperature,
		}
		// A connector with a voice hears the call as it is written. The one
		// call held back is the one whose reply is about to be checked: a
		// claim the check may send back for rework cannot already have been
		// said out loud.
		var live *liveCall
		checked := l.verifies() && toolCalls > 0 && !verified
		if speech != nil && !checked {
			live = newLiveCall(speech, fill.spoke)
			req.Stream = live.delta
		}
		resp, err := l.chat.Chat(ctx, req)
		if err == nil && live != nil {
			live.finish(resp.Content)
		}
		if err != nil {
			if provider.IsContextOverflow(err) && !in.ephemeral && overflowRecoveries < 2 {
				overflowRecoveries++
				tr.Event(trace.EventOverflow, "")
				l.emit(in.sessionKey, PhaseCompacting, "")
				slog.Warn("context overflow; compacting session", "session", in.sessionKey)
				if cerr := l.compact(ctx, in.sessionKey); cerr != nil {
					return "", fmt.Errorf("compact after overflow: %w (original: %v)", cerr, err)
				}
				fresh, herr := l.sessions.History(in.sessionKey)
				if herr != nil {
					return "", herr
				}
				seam := max(len(fresh)-thisTurn, 0)
				messages = l.assemble(systemPrompt, turnContext, in.sessionKey, in.ephemeral,
					fresh[:seam], fresh[seam:])
				iteration--
				continue
			}
			return "", err
		}

		// A completion with no tool call and nothing to say is the provider
		// failing, not the model answering, and it is asked once more
		// before it is reported: measured on one box, a flash model answered
		// a failed exec with two tokens of nothing, and the user was left to
		// type "y?" to get the reply the next call gave. It is never written
		// down, because what the transcript would keep is a blank turn that
		// "what did you just say" reads back.
		if len(resp.ToolCalls) == 0 && strings.TrimSpace(resp.Content) == "" {
			if injected, corrects := l.drainSteering(in, t, record); len(injected) > 0 {
				steered += corrects
				tr.Event(trace.EventSteering, "")
				messages = append(messages, injected...)
				continue
			}
			if !retriedEmpty {
				retriedEmpty = true
				iteration--
				continue
			}
			fill.stop()
			return "", errEmptyAnswer
		}

		assistantMsg := provider.Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls}
		if err := record(assistantMsg); err != nil {
			return "", err
		}
		messages = append(messages, assistantMsg)

		if len(resp.ToolCalls) == 0 {
			// Final answer — unless steering arrived mid-turn; then keep going.
			injected, corrects := l.drainSteering(in, t, record)
			if len(injected) == 0 {
				// The turn has its answer; anything the filler adds now
				// arrives after the user has stopped waiting.
				fill.stop()
				// A reply after tool use is a claim about what those tools
				// did, and it is checked against them once before it stands.
				if toolCalls > 0 && !verified && !in.ephemeral {
					verified = true
					if nudge := l.verifyCompletion(ctx, tr, in.content, messages[len(messages)-thisTurn:], resp.Content); nudge != "" {
						held := provider.Message{Role: "user", Content: nudge}
						if err := record(held); err != nil {
							return "", err
						}
						messages = append(messages, held)
						continue
					}
				}
				l.noteInduceCandidate(in, messages, thisTurn, resp.Content, steered > 0)
				l.maybeCompactAsync(in)
				if live != nil {
					speech.Delivered()
				}
				return resp.Content, nil
			}
			// The answer is written and stands, whatever came in behind it.
			// It is in the history as said, so it has to be said: unsent, the
			// model went on to what came next believing that it had been read.
			switch {
			case live != nil:
				// Said as it was written.
			case in.notice != nil:
				in.notice(resp.Content)
			case t.busDriven && l.channelConverses(in.toolCtx.Channel):
				l.emit(in.sessionKey, PhaseNotice, resp.Content)
			default:
				unsent = append(unsent, resp.Content)
			}
			steered += corrects
			tr.Event(trace.EventSteering, "")
			messages = append(messages, injected...)
			continue
		}

		// Text alongside tool calls is the agent saying what it is about to
		// do. It reaches the user now, while the tools run, instead of after
		// the whole turn — on a chat channel that is the difference between a
		// silent minute and a conversation.
		if notice := strings.TrimSpace(resp.Content); notice != "" && !in.ephemeral {
			fill.spoke()
			// Whoever is running this turn hears the line from the turn
			// itself, which is the one place it arrives in time to be worth
			// saying. Only a turn nobody is holding sends it the long way,
			// off the bus — otherwise the connector says it twice. A line
			// that streamed has been heard already.
			switch {
			case live != nil:
				// Said as it was written.
			case in.notice != nil:
				in.notice(notice)
			default:
				l.emit(in.sessionKey, PhaseNotice, notice)
			}
		}

		// The batch is answered before any of it is written down, so the
		// calls can run in whatever order suits them and still be recorded
		// in the order the model asked for.
		fill.running(toolNames(resp.ToolCalls)...)
		outcomes := l.runTools(ctx, in.sessionKey, tr, resp.ToolCalls, summaryTruncated(resp.FinishReason))
		fill.finished()
		toolCalls += len(resp.ToolCalls)
		if !in.ephemeral {
			l.noteSkillReads(tr, reads, resp.ToolCalls, outcomes, steered)
		}
		closing := closingTool(outcomes)
		// A call that has come back the same way for the third time is a
		// stall, and the turn is told so after this batch's results — with
		// what kind of stall it is, where something can judge that.
		var nudges []string
		for i, call := range resp.ToolCalls {
			if ctx.Err() == nil && stalls.note(call, outcomes[i].content) {
				nudges = append(nudges, l.recoveryNudge(ctx, tr, in.content, call, outcomes[i].content))
			}
		}
		for i, call := range resp.ToolCalls {
			toolMsg := provider.Message{Role: "tool", ToolCallID: call.ID, Content: outcomes[i].content}
			if err := record(toolMsg); err != nil {
				return "", err
			}
			messages = append(messages, toolMsg)
		}
		// A tool result carrying images (screen_view's annotated screenshot)
		// rides a follow-up user message — the one placement every vision
		// dialect accepts, and only once the whole batch has been answered,
		// since none accepts anything between two results. Only the
		// placeholder is persisted: session files stay small, replay stays
		// valid on any model, and a stale frame is worthless next turn anyway.
		for i, call := range resp.ToolCalls {
			if len(outcomes[i].images) == 0 {
				continue
			}
			if err := record(provider.Message{Role: "user", Content: imagePruned(call.Name)}); err != nil {
				return "", err
			}
			messages = append(messages, provider.Message{
				Role:    "user",
				Content: fmt.Sprintf("[Attached: image output of the %s tool. This is tool output, not a message from the user.]", call.Name),
				Images:  outcomes[i].images,
			})
			pruneImages(messages)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if closing != nil {
			fill.stop()
			reply := closing.reply
			if speech != nil && len(resp.ToolCalls) == 1 && strings.TrimSpace(resp.Content) != "" {
				// The model said it beside the call as well, and was heard.
				reply = resp.Content
				speech.Delivered()
			} else {
				last := provider.Message{Role: "assistant", Content: reply}
				if err := record(last); err != nil {
					return "", err
				}
				messages = append(messages, last)
			}
			l.noteInduceCandidate(in, messages, thisTurn, reply, steered > 0)
			l.maybeCompactAsync(in)
			if closing.ended != nil {
				closing.ended()
			}
			return reply, nil
		}
		for _, nudge := range nudges {
			note := provider.Message{Role: "user", Content: nudge}
			if err := record(note); err != nil {
				return "", err
			}
			messages = append(messages, note)
		}
		if injected, corrects := l.drainSteering(in, t, record); len(injected) > 0 {
			steered += corrects
			tr.Event(trace.EventSteering, "")
			messages = append(messages, injected...)
		}
	}

	fill.stop()
	reply = l.wrapUp(ctx, in, messages)
	l.maybeCompactAsync(in)
	return reply, nil
}

// triggerOf names what started a turn.
func triggerOf(msg bus.InboundMessage) string {
	switch {
	case msg.Channel == "cron":
		return "cron"
	case msg.Channel == "system":
		return "system"
	// A job's own turn — the work, running under job:<id> — and the
	// completion re-entering the chat that asked are both work nobody is
	// holding the line for. The first used to read as "user" because the
	// channel is "job" and the flag is unset, which is how a delegated task
	// spent half an hour paying a filler to talk to an empty room.
	case msg.Channel == "job", msg.System:
		return "job"
	// Another agent's task. Nobody is holding a line for it, so it gets no
	// filler, and the trace keeps it apart from the user's own turns.
	case msg.Channel == "a2a":
		return "a2a"
	}
	return "user"
}

// turnOutcome names how a turn ended, in the few words the control bands
// count. A budget refusal is its own outcome rather than an error: it is a
// decision the user made, and counting it as a failure would have the bands
// reporting a cap doing its job as something going wrong.
func turnOutcome(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return "ok"
	case cost.BudgetStop(err) != "":
		return "budget"
	case ctx.Err() != nil:
		return "interrupted"
	}
	return "error"
}

// maxParallelTools bounds how much of one batch runs at once. A batch is
// normally two or three calls, so the ceiling exists for the pathological one
// — thirty fetches asked for in a single breath — where the limit protects the
// hosts on the other end rather than this process.
const maxParallelTools = 6

// toolOutcome is one call's answer, resolved before anything is written down.
type toolOutcome struct {
	content string
	images  []provider.ImagePart
	// reply is the answer the tool gave for the whole turn, and ended what it
	// is told once the turn ends on it.
	reply string
	ended func()
}

// closingTool is the outcome that answered for the whole turn, or nil. Where a
// call beside it failed the turn is not over, and the tool's result says so.
func closingTool(outcomes []toolOutcome) *toolOutcome {
	var closing *toolOutcome
	failed := false
	for i := range outcomes {
		failed = failed || strings.HasPrefix(outcomes[i].content, "ERROR: ")
		if outcomes[i].reply != "" {
			closing = &outcomes[i]
		}
	}
	if closing != nil && failed {
		closing.content = "ERROR: not done, because another call in the same reply failed. Deal with that first."
		return nil
	}
	return closing
}

// runTools answers one batch of tool calls, in the order they were asked.
//
// A model that asks for the same tool with the same arguments twice in one
// batch is repeating itself, not asking for a second reading. Both ids still
// need a result beside them or the history stops replaying, so the first
// answer serves both — which spares the second run of whatever the call does,
// and the iteration it would have cost.
//
// The distinct calls run at the same time when every one of them has declared
// itself safe to (tools.Parallel). That is the difference between a batch
// costing the sum of its round trips and costing the longest of them, and
// nearly every tool here spends its time waiting on something else. Most
// batches are not eligible and run exactly as they always have: order is
// load-bearing for a pointer, a browser and a file write, and a tool that has
// not declared itself is assumed to be one of those.
//
// cutOff says the reply these calls came in hit the output cap, which is what
// a call whose arguments never decoded (provider.ToolCall.Malformed) is
// answered with instead of being run.
func (l *Loop) runTools(ctx context.Context, sessionKey string, tr *trace.Turn, calls []provider.ToolCall, cutOff bool) []toolOutcome {
	outcomes := make([]toolOutcome, len(calls))

	firstOf := map[string]int{}
	sameAs := make([]int, len(calls))
	var distinct []int
	for i, call := range calls {
		sig := callSignature(call)
		if j, repeat := firstOf[sig]; repeat {
			sameAs[i] = j
			continue
		}
		firstOf[sig] = i
		sameAs[i] = i
		distinct = append(distinct, i)
	}

	run := func(i int) {
		call := calls[i]
		if ctx.Err() != nil {
			// The turn is over — on voice, because the user talked over it.
			// The result must not read as the tool having failed: the next
			// turn treats what it finds here as evidence, and a "context
			// canceled" left by an interruption has been read back as a
			// broken browser.
			outcomes[i] = toolOutcome{content: interruptedTool}
			return
		}
		if call.Malformed {
			content := "ERROR: " + undecodedCall(call.Name, cutOff, l.cfg.Provider.MaxTokens)
			tr.Tool(call.Name, nil, 0, len(content), true, content)
			outcomes[i] = toolOutcome{content: content}
			return
		}
		// A tool reached through another is the one to name to whoever is
		// watching and in the trace.
		name, args := l.registry.Target(call.Name, call.Args)
		l.emit(sessionKey, PhaseTool, name)
		started := time.Now()
		result := l.registry.Execute(ctx, call.Name, call.Args)
		content := result.ForLLM
		if result.IsError {
			content = "ERROR: " + content
		}
		tr.Tool(name, args, time.Since(started), len(content), result.IsError, result.ForLLM)
		noteRemoteTool(ctx, name)
		if ctx.Err() != nil {
			// Cancelled while the tool was running: an error is then the
			// cancellation, not a verdict on the tool. Anything else is what
			// it did.
			outcomes[i] = toolOutcome{content: interruptedTool}
			if !result.IsError {
				outcomes[i].content = content + cutShort
			}
			return
		}
		outcomes[i] = toolOutcome{content: content, images: result.Images,
			reply: result.Reply, ended: result.Ended}
	}

	if l.batchRunsInParallel(calls, distinct) {
		var wg sync.WaitGroup
		gate := make(chan struct{}, maxParallelTools)
		for _, i := range distinct {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				gate <- struct{}{}
				defer func() { <-gate }()
				run(i)
			}(i)
		}
		wg.Wait()
	} else {
		for _, i := range distinct {
			run(i)
		}
	}

	for i := range calls {
		if j := sameAs[i]; j != i {
			// The repeat gets the answer but not a second copy of the
			// picture: one frame of a screen is the frame.
			outcomes[i] = toolOutcome{content: outcomes[j].content}
		}
	}
	return outcomes
}

// undecodedCall says why a call did not run when its arguments never decoded.
// Cut off at the output cap, the JSON is incomplete and the remedy is to ask
// for less in one call; otherwise the model wrote something that is not JSON.
func undecodedCall(name string, cutOff bool, maxTokens int) string {
	if !cutOff {
		return fmt.Sprintf("%s did not run: its arguments were not valid JSON.", name)
	}
	limit := "the output limit"
	if maxTokens > 0 {
		limit = fmt.Sprintf("the output limit of %d tokens", maxTokens)
	}
	return fmt.Sprintf("%s did not run: the reply hit %s while its arguments were still being written, "+
		"so they arrived cut off. Ask for less in one call, such as writing a file in smaller pieces "+
		"or passing a shorter command, and try again.", name, limit)
}

// batchRunsInParallel reports whether a whole batch may run at once. One
// undeclared call makes the whole batch sequential, because the guarantee is
// about the batch and not about a tool: a file read running beside a mouse
// click is still a read racing a click.
func (l *Loop) batchRunsInParallel(calls []provider.ToolCall, distinct []int) bool {
	if len(distinct) < 2 {
		return false
	}
	for _, i := range distinct {
		if !l.registry.ParallelSafe(calls[i].Name, calls[i].Args) {
			return false
		}
	}
	return true
}

// callSignature identifies a call by what it would do: the tool and the
// arguments, rendered canonically (json.Marshal sorts map keys).
func callSignature(call provider.ToolCall) string {
	args, err := json.Marshal(call.Args)
	if err != nil {
		return ""
	}
	return call.Name + string(args)
}

// turnStretches is how many tool-iteration budgets one turn may spend before
// it is wrapped up. The budget (agent.max_tool_iterations) was written as a
// guard against a model going in circles, and it is a fair one for that. But
// a task that has to be tried, checked and fixed — a scraper against a site
// that paginates in JavaScript, a report that has to land in a mailbox —
// spends twenty iterations on the ordinary way to the answer, and ending it
// there handed the user a summary and "ask me to continue". On the live box
// that happened three times in one afternoon on one task, and each time the
// user had to type "keep going" for the work they had asked for to resume.
// So the budget is a checkpoint rather than a cliff: the model is asked where
// things stand and handed another stretch, and only the last exhaustion wraps
// up. The ceiling still exists — a model that really is in circles gets three
// budgets rather than one — and the cost caps sit under all of it.
const turnStretches = 3

// checkpointNudge is what the model reads at a stretch boundary. It rides a
// user message for the reason TurnContext does, and names itself as machinery
// so it is not read as the user speaking. It says both halves — finish if
// finished, go on if not — because without the second the model reads the
// boundary as a request to stop and report, which is the behaviour this
// exists to remove.
//
// A turn that runs under a deadline — a scheduled task — is told how much of
// it is left, in the same breath. Without that the two halves of the system
// contradict each other: the checkpoint says the task is the model's to
// finish, and the clock cuts it off minutes later with nothing written, and
// the model never had a reason to save what it had.
func checkpointNudge(ctx context.Context, iterations int) string {
	text := fmt.Sprintf("[Checkpoint from the system, not a message from the user.] You have run %d tool iterations this turn. ", iterations)
	if deadline, ok := ctx.Deadline(); ok {
		left := int(time.Until(deadline).Round(time.Minute).Minutes())
		if left < 1 {
			left = 1
		}
		text += fmt.Sprintf("This task is cut off in about %d minutes, so write what you have gathered to a file before going on. ", left)
	}
	return text + "If the task is finished, answer the user now. If it is not, say in one line what has worked and what is left, " +
		"then carry on with the tool calls it needs: this task is yours to finish, so do not stop to ask whether to continue."
}

// wrapUp buys back a turn that ran out of tool iterations. Those iterations
// hold real findings, and spending them to arrive at an apology is the worst
// answer available: one more pass with the tools withheld turns the work into
// something the user can act on. If even that fails, say what happened.
func (l *Loop) wrapUp(ctx context.Context, in turnInput, messages []provider.Message) string {
	const stalled = "I hit the tool-iteration limit for this turn without reaching a final answer. Ask me to continue if you want me to keep going."
	slog.Warn("tool-iteration limit reached; asking for a final answer with no tools", "session", in.sessionKey)

	nudge := provider.Message{Role: "user", Content: "You have used every tool iteration this turn allows, so no further tool calls are possible. " +
		"Answer now from what you already gathered: your best conclusion, what is still unverified, and the next step you would take."}
	if err := l.persist(in, nudge); err != nil {
		return stalled
	}
	l.emit(in.sessionKey, PhaseThinking, "")
	resp, err := l.chat.Chat(ctx, &provider.Request{
		Messages:    l.trimInFlight(append(messages, nudge)),
		MaxTokens:   l.cfg.Provider.MaxTokens,
		Temperature: l.cfg.Provider.Temperature,
	})
	if err != nil {
		slog.Error("wrap-up call failed", "session", in.sessionKey, "error", err)
		return stalled
	}
	if strings.TrimSpace(resp.Content) == "" {
		return stalled
	}
	answer := resp.Content
	if prose, tool, leaked := leakedToolCall(answer); leaked {
		slog.Warn("wrap-up answer wrote a tool call as text; stripped it", "session", in.sessionKey, "tool", tool)
		step := "the last step"
		if tool != "" {
			step = tool
		}
		note := "I ran out of tool iterations before I could run " + step + ", so that has not happened. Ask me to continue and I'll pick it up from there."
		if prose == "" {
			answer = note
		} else {
			answer = prose + "\n\n" + note
		}
	}
	if err := l.persist(in, provider.Message{Role: "assistant", Content: answer}); err != nil {
		slog.Error("persist wrap-up answer", "session", in.sessionKey, "error", err)
	}
	return answer
}

// maxImagesInContext bounds how many attached images ride one in-flight turn.
// Screenshots are the token heavyweight of a desktop session; only the newest
// frames still inform the next action, so older ones collapse to a note.
const maxImagesInContext = 2

func imagePruned(toolName string) string {
	return fmt.Sprintf("[An image from the %s tool was attached here and has been dropped to save space. Re-run the tool for a fresh view.]", toolName)
}

// pruneImages strips image payloads from all but the newest
// maxImagesInContext image-bearing messages, in place.
func pruneImages(messages []provider.Message) {
	withImages := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if len(messages[i].Images) == 0 {
			continue
		}
		withImages++
		if withImages <= maxImagesInContext {
			continue
		}
		name := "screen_view"
		if _, after, ok := strings.Cut(messages[i].Content, "image output of the "); ok {
			name, _, _ = strings.Cut(after, " ")
		}
		messages[i].Images = nil
		messages[i].Content = imagePruned(name)
	}
}

// assemble builds the request message list: the stable prefix first — system
// prompt, rolling summary, the conversation so far with its older tool
// results masked — then the per-turn block, then what this turn has said.
//
// The order is the point. Everything a prompt cache can reuse comes first and
// byte-identical, so the divergence between one turn's request and the next
// falls at the per-turn block instead of a few hundred tokens into the system
// prompt, where it used to leave the whole history uncacheable. The turn's own
// messages sit past it so the last thing the model reads is still what the
// user actually said.
func (l *Loop) assemble(systemPrompt, turnContext, sessionKey string, ephemeral bool,
	prior, current []provider.Message) []provider.Message {
	prior, current = settleCalls(prior), settleCalls(current)
	// Masked over both halves at once: how recent a tool result is depends on
	// the whole request, not on which side of the block it fell.
	masked := maskOldToolResults(append(append(make([]provider.Message, 0, len(prior)+len(current)), prior...), current...))

	messages := make([]provider.Message, 0, len(masked)+3)
	messages = append(messages, provider.Message{Role: "system", Content: systemPrompt})
	if !ephemeral {
		if summary := l.sessions.Summary(sessionKey); summary != "" {
			messages = append(messages, provider.Message{Role: "system", Content: "Summary of earlier conversation:\n" + summary})
		}
	}
	// Each system message ends a stretch worth caching on its own. The prompt
	// is invariant by construction; the summary under it is not, and is
	// rewritten every time compaction runs. Marking both means a new summary
	// costs its own entry and not the tool schemas and system prompt in front
	// of it, which are the largest fixed block in the request.
	for i := range messages {
		if messages[i].Role == "system" {
			messages[i].CacheMark = true
		}
	}

	messages = append(messages, masked[:len(prior)]...)
	// Everything to here is what the session's next turn repeats verbatim.
	// turnContext is where two consecutive turns first differ, so the mark
	// belongs in front of it rather than after.
	if n := len(messages) - 1; n >= 0 {
		messages[n].CacheMark = true
	}

	if turnContext != "" {
		messages = append(messages, provider.Message{Role: "user", Content: turnContext})
	}
	return append(messages, masked[len(prior):]...)
}

// markTail puts a cache breakpoint at the end of the request as it stands.
//
// The marks assemble places are fixed for the whole turn, which leaves the
// part that actually grows — up to twenty iterations of tool calls and the
// results they return — reprocessed from scratch on every one of those
// iterations. A mark at the tail before each call gives the next iteration
// something to read instead.
//
// Marks accumulate rather than move, and the dialect thins them to the few it
// may send: the fixed head every iteration re-reads, and the most recent
// tails, which is where this request diverges from the last one. An older tail
// mark is stale by then anyway. Marking has to keep pace with the appends
// because a breakpoint searches back only a bounded number of content blocks
// for an earlier entry — an iteration adds two or three, so one mark per
// iteration stays well inside that window, and no mark at all falls out of it
// within a few tool calls.
func markTail(messages []provider.Message) {
	if n := len(messages) - 1; n >= 0 {
		messages[n].CacheMark = true
	}
}

// gapSince reports how long the session has been untouched, for the notice
// that tells a returning user's turn it is not a continuation. Zero for a
// session with no history to be away from, and for an ephemeral turn, which
// has no session to return to.
func (l *Loop) gapSince(in turnInput) time.Duration {
	if in.ephemeral {
		return 0
	}
	last, ok := l.sessions.LastActivity(in.sessionKey)
	if !ok {
		return 0
	}
	return time.Since(last)
}

func (l *Loop) persist(in turnInput, msg provider.Message) error {
	if in.ephemeral {
		return nil
	}
	return l.sessions.Append(in.sessionKey, msg)
}

// drainSteering takes what was said while the turn ran, and counts what of it may
// be a correction: "y?", "thanks" and a job reporting in are not.
func (l *Loop) drainSteering(in turnInput, t *turn, record func(provider.Message) error) (out []provider.Message, corrects int) {
	for {
		select {
		case msg := <-t.steering:
			// Who said it travels with a steered message too: on voice the
			// turn's own speaker is whoever opened it, and the person who
			// spoke over it may not be the same one.
			userMsg := provider.Message{Role: "user", Content: markSpeaker(msg.Speaker, msg.ForModel())}
			if err := record(userMsg); err != nil {
				slog.Error("persist steering message", "error", err)
			}
			l.open.Close(msg.Kept)
			out = append(out, userMsg)
			if msg.System {
				t.heard.Report()
			} else {
				t.heard.Mark(msg.Content)
				if msg.Resume == "" && tools.Corrects(msg.Content) {
					corrects++
				}
			}
		default:
			if len(out) > 0 {
				l.emit(in.sessionKey, PhaseSteering, "")
			}
			return out, corrects
		}
	}
}

func (l *Loop) recordLastChannel(msg bus.InboundMessage) {
	// Nor is somebody Factor telephoned the user, who the last chat is for.
	if !bus.External(msg.Channel) || msg.Audience == tools.AudienceGuest {
		return
	}
	l.lastMu.Lock()
	chat := chatAddr{Channel: msg.Channel, ChatID: msg.ChatID}
	moved := len(l.lastChats) == 0 || l.lastChats[0] != chat
	if moved {
		l.lastChats = withFirst(l.lastChats, chat)
	}
	chats := l.lastChats
	l.lastMu.Unlock()
	if moved {
		saveLastChannel(chats)
	}
}

// SetContextWindow teaches the loop how much context the models in play
// carry, so compaction triggers against the real window instead of an
// assumption. fn answers 0 when nothing knows — the loop then falls back to
// config, and past that to a fixed default. It is consulted on every check:
// the answer can improve after startup, once the model catalog arrives.
func (l *Loop) SetContextWindow(fn func() int) {
	l.windowFor = fn
}

// SetUnprompted teaches the loop which channels take a message nobody asked
// for, so LastChannel never hands out an address that would drop it. Unset —
// the CLI, tests — every channel does.
func (l *Loop) SetUnprompted(fn func(channel string) bool) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.unprompted = fn
}

// SetReachable teaches the loop which channels have a connector behind them
// right now. Unset — the CLI, tests — every channel counts as reachable.
func (l *Loop) SetReachable(fn func(channel string) bool) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.reachable = fn
}

// SetLanguage teaches the loop which language a channel's replies are heard
// in, where the channel fixes one — a synthesized voice speaks the language
// it was built for, whatever it is handed. Unset — a terminal without voice,
// tests — no channel fixes one, and the user's own language is matched.
func (l *Loop) SetLanguage(fn func(channel string) string) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.languageOf = fn
}

func (l *Loop) language(channel string) string {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	if l.languageOf == nil {
		return ""
	}
	return l.languageOf(channel)
}

// SetScheduledChat tells the loop which chat a scheduled task reports to, by the
// task's id. Unset, that is the last chat the user used.
func (l *Loop) SetScheduledChat(fn func(taskID string) (channel, chatID string, ok bool)) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.scheduled = fn
}

func (l *Loop) scheduledChat(taskID string) (channel, chatID string, ok bool) {
	l.lastMu.Lock()
	fn := l.scheduled
	l.lastMu.Unlock()
	if fn == nil {
		return l.LastChannel()
	}
	return fn(taskID)
}

// SetAudience teaches the loop how to ask a channel who can hear a reply
// right now. It is what a delayed answer is rescoped against: a background
// job or a scheduled task composes its report long after the turn that asked
// for it, and the room it lands in is whatever the room is at that moment,
// not what it was when the work started. Unset — the CLI, a written chat,
// tests — nothing widens and the message's own audience stands.
func (l *Loop) SetAudience(fn func(channel, chatID string) string) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.audienceOf = fn
}

// audienceAt asks who can hear a reply on this channel now, and answers blank
// where nothing can tell. Callers that already hold an audience only ever
// widen to it (see widensAudience); a turn with none of its own — a scheduled
// task, a heartbeat — takes it as the answer. Widening is the safe direction:
// the wrong call costs a coy answer one way and a secret said in front of a
// guest the other.
func (l *Loop) audienceAt(channel, chatID string) string {
	l.lastMu.Lock()
	fn := l.audienceOf
	l.lastMu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(channel, chatID)
}

// SetConversational teaches the loop which channels are running chats whose
// conversation rides the bus both ways — where a question published outbound
// lands as a message and the user's reply comes back inbound. A connector
// that runs its own turns (voice, the phone) is not one, whatever else it
// publishes: text pushed onto the bus for it is spoken or dialled, not
// threaded into a chat. Unset — the CLI, tests — every channel counts.
func (l *Loop) SetConversational(fn func(channel string) bool) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	l.conversational = fn
}

// Reachable reports whether a connector is running for this channel right
// now. Unset — the CLI, tests — every channel counts as reachable.
func (l *Loop) Reachable(channel string) bool {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	return l.reachable == nil || l.reachable(channel)
}

// LastChannel returns the last chat the user used that takes a message nobody
// asked for, for heartbeat and cron delivery. It survives a restart — the
// address is on disk — so ok is false until the user's first ever message, and
// again whenever no chat they used can deliver one: a caller handed a channel
// that was switched off would report a delivery that never happened.
func (l *Loop) LastChannel() (channel, chatID string, ok bool) {
	l.lastMu.Lock()
	defer l.lastMu.Unlock()
	for _, chat := range l.lastChats {
		if l.unprompted == nil || l.unprompted(chat.Channel) {
			return chat.Channel, chat.ChatID, true
		}
	}
	return "", "", false
}
