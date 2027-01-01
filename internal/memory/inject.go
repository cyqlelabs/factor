package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
	"github.com/cyqlelabs/factor/internal/trace"
)

// BuildRecallQuery assembles the recall query from recent conversation
// context (not just the last message), keeping the most recent tail when
// truncating — mirrors smrti's own proxy semantics.
func BuildRecallQuery(history []provider.Message, current string, contextMsgs, maxChars int) string {
	if contextMsgs <= 0 {
		contextMsgs = 5
	}
	if maxChars <= 0 {
		maxChars = 500
	}
	var parts []string
	for _, m := range history {
		if (m.Role == "user" || m.Role == "assistant") && strings.TrimSpace(m.Content) != "" {
			parts = append(parts, strings.TrimSpace(m.Content))
		}
	}
	if len(parts) > contextMsgs {
		parts = parts[len(parts)-contextMsgs:]
	}
	if strings.TrimSpace(current) != "" {
		parts = append(parts, strings.TrimSpace(current))
	}
	query := strings.Join(parts, "\n")
	if len(query) > maxChars {
		query = query[len(query)-maxChars:]
	}
	return query
}

// FormatMemories renders recalled memories for the system prompt: severe
// memories become behavioral constraints, the rest background notes, each
// with a confidence qualifier.
func FormatMemories(mems []Memory, maxCharsEach int) string {
	if len(mems) == 0 {
		return ""
	}
	if maxCharsEach <= 0 {
		maxCharsEach = 500
	}
	clip := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) > maxCharsEach {
			s = s[:maxCharsEach] + "…"
		}
		return s
	}
	var constraints, background []string
	for _, m := range mems {
		if !shown(m) {
			continue
		}
		conf := int(m.Confidence*100 + 0.5)
		switch m.Severity {
		case SeverityCriticalWarning:
			constraints = append(constraints,
				fmt.Sprintf("- YOU MUST NOT repeat this past mistake (%d%% confidence): %s", conf, clip(m.Content)))
		case SeverityKnownAntipattern:
			constraints = append(constraints,
				fmt.Sprintf("- AVOID this known antipattern (%d%% confidence): %s", conf, clip(m.Content)))
		default:
			background = append(background,
				fmt.Sprintf("- Note (%d%% confidence): %s", conf, clip(m.Content)))
		}
	}
	var b strings.Builder
	b.WriteString("# Memory\n\nRecalled from long-term memory (smrti):\n")
	if len(constraints) > 0 {
		b.WriteString("\nBehavioral constraints:\n")
		b.WriteString(strings.Join(constraints, "\n"))
		b.WriteString("\n")
	}
	if len(background) > 0 {
		b.WriteString("\nBackground:\n")
		b.WriteString(strings.Join(background, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

// shown reports whether FormatMemories puts m in front of the model. A
// concept atom with no content is a bare label — "email", "send_email.py" —
// and a line saying "Note: email" tells the model nothing while spending the
// budget that the episode behind it would have used. Measured on one box,
// four of the six atoms recalled for a question about sending mail were these.
func shown(m Memory) bool { return strings.TrimSpace(m.Content) != "" }

// shownIDs is the ids of the memories FormatMemories renders, in order.
func shownIDs(mems []Memory) []string {
	var ids []string
	for _, m := range mems {
		if shown(m) {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// Ambient stores conversation exchanges and recalls context for each turn.
type Ambient struct {
	Engine         Engine
	TopK           int
	MinConfidence  float64
	QueryMsgs      int
	QueryMaxChars  int
	InjectMaxChars int
	Spaces         SpacePolicy
	// RecallTimeout bounds the recall a turn waits on before going ahead
	// without its memory. Zero means defaultRecallTimeout.
	RecallTimeout time.Duration
	ignore        []*regexp.Regexp
	skewOnce      sync.Once
	// sharedOnce keeps the "cannot isolate this audience" warning to one
	// line: it would otherwise repeat on every turn a guest is present for.
	sharedOnce sync.Once

	// audienceMu guards lastAudience, which is the audience of the most
	// recent stored turn per channel — the only state needed to recognize a
	// gathering ending. bridgeNow carries that moment to WatchBridges;
	// buffered by one, because two gatherings ending before either merge
	// runs still only need one merge.
	audienceMu   sync.Mutex
	lastAudience map[string]string
	bridgeNow    chan struct{}

	// spokenMu guards spoken, the last lookup of each spoken conversation, kept
	// until a question has used it. spokenSlow says the last one took longer
	// than a question waits.
	spokenMu   sync.Mutex
	spoken     map[string]*lookup
	spokenSlow atomic.Bool
}

func NewAmbient(engine Engine, topK int, minConfidence float64, queryMsgs, queryMaxChars, injectMaxChars int, ignorePatterns []string, spaces SpacePolicy) *Ambient {
	a := &Ambient{
		Engine:         engine,
		TopK:           topK,
		MinConfidence:  minConfidence,
		QueryMsgs:      queryMsgs,
		QueryMaxChars:  queryMaxChars,
		InjectMaxChars: injectMaxChars,
		Spaces:         spaces,
		lastAudience:   map[string]string{},
		bridgeNow:      make(chan struct{}, 1),
		spoken:         map[string]*lookup{},
	}
	for _, p := range ignorePatterns {
		if re, err := regexp.Compile(p); err == nil {
			a.ignore = append(a.ignore, re)
		} else {
			slog.Warn("bad memory ignore pattern", "pattern", p, "error", err)
		}
	}
	return a
}

// scope resolves the turn's space scope, saying once why routing is off when
// the engine writes somewhere other than the configured space — otherwise the
// split silently does nothing and the config looks like it took effect.
//
// The second return is whether this turn may recall at all. It is false only
// for a turn somebody else can hear that the policy cannot isolate, and that
// refusal is the point: recall exists to be spoken out loud, so a shared turn
// served from the one space holding everything would read the user's private
// graph into a room with a guest in it. Losing recall for that turn is the
// cheap failure; the other one cannot be taken back.
func (a *Ambient) scope(channel, chat, audience string) (Scope, bool) {
	scope, recall := scopeFor(a.Engine, a.Spaces, channel, chat, audience)
	if scope.Space == "" && a.Spaces.Strategy != "single" && a.Spaces.Main != "" {
		if ok, engineSpace := a.Engine.SpaceSupport(); ok && engineSpace != a.Spaces.Main {
			a.skewOnce.Do(func() {
				slog.Warn("memory space routing disabled: the engine writes to a different space",
					"engine_space", engineSpace, "configured", a.Spaces.Main,
					"fix", "set memory.space to the engine's space")
			})
		}
	}
	if !recall && audience != tools.AudienceGuest {
		a.sharedOnce.Do(func() {
			slog.Warn("recall skipped while somebody else is present: this memory cannot be isolated by audience",
				"fix", "set memory.shared_space and run a smrti that routes spaces")
		})
	}
	return scope, recall
}

func (a *Ambient) ignored(content string) bool {
	for _, re := range a.ignore {
		if re.MatchString(content) {
			return true
		}
	}
	return false
}

// MemoryPrompt recalls context for the upcoming turn. Best-effort: failures
// log and never block a reply — but a turn that runs without its memory is
// told so, since an empty recall reads as an empty past.
func (a *Ambient) MemoryPrompt(ctx context.Context, history []provider.Message, current string) string {
	l := a.startLookup(ctx, history, current)
	if l == nil {
		return ""
	}
	<-l.done
	return a.present(ctx, l)
}

// spokenWait is how long a spoken question waits for its memory. The person
// asking hears every bit of it as silence, and on a machine where a lookup
// takes several seconds they heard that silence before every answer.
const spokenWait = 500 * time.Millisecond

// SpokenMemoryPrompt is MemoryPrompt for a turn whose reply is being listened
// for. What is not found in time counts for the next question in the same
// conversation instead of delaying this one, and a machine that was late the
// last time is not waited for at all. A conversation has one lookup running at
// a time, or a slow machine would only fall further behind.
func (a *Ambient) SpokenMemoryPrompt(ctx context.Context, history []provider.Message, current string) string {
	if a == nil {
		return ""
	}
	tc := tools.ToolContextFrom(ctx)
	// The audience is part of the conversation: what was found for somebody
	// alone is not for the room that walked in since.
	key := tc.SessionKey + "\x00" + tc.Audience
	a.spokenMu.Lock()
	last := a.spoken[key]
	a.spokenMu.Unlock()
	now := last
	if last == nil || last.finished() {
		started := time.Now()
		// It outlives a question that is talked over.
		now = a.startLookup(context.WithoutCancel(ctx), history, current)
		if now == nil {
			return ""
		}
		a.keepSpoken(key, now)
		go func() {
			<-now.done
			a.spokenSlow.Store(time.Since(started) > spokenWait)
		}()
	}
	if !a.spokenSlow.Load() {
		select {
		case <-now.done:
		case <-ctx.Done():
		case <-time.After(spokenWait):
		}
	}
	if now.finished() {
		a.keepSpoken(key, nil)
		return a.present(ctx, now)
	}
	if last != nil && last.finished() && last.err == nil {
		return a.present(ctx, last)
	}
	return memoryLate
}

// keepSpoken holds a conversation's last lookup, or drops it when l is nil.
func (a *Ambient) keepSpoken(key string, l *lookup) {
	a.spokenMu.Lock()
	defer a.spokenMu.Unlock()
	if l == nil {
		delete(a.spoken, key)
		return
	}
	a.spoken[key] = l
}

// lookup is one search of memory for one question. mems and err are only read
// once done is closed.
type lookup struct {
	done  chan struct{}
	scope Scope
	mems  []Memory
	err   error
}

func (l *lookup) finished() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// startLookup begins the search a question calls for, or returns nil where it
// calls for none.
func (a *Ambient) startLookup(ctx context.Context, history []provider.Message, current string) *lookup {
	// Memory that is off says nothing; memory that is down says so below.
	if a == nil || a.Engine == nil || (!a.Engine.Healthy() && !a.Engine.Enabled()) {
		return nil
	}
	query := BuildRecallQuery(history, current, a.QueryMsgs, a.QueryMaxChars)
	if query == "" {
		return nil
	}
	// The loop stamps the turn's ToolContext on ctx before building the
	// system prompt, so the channel is already here — no signature change.
	tc := tools.ToolContextFrom(ctx)
	scope, recall := a.scope(tc.Channel, tc.ChatID, tc.Audience)
	if !recall {
		return nil
	}
	l := &lookup{done: make(chan struct{}), scope: scope, err: errors.New("the memory engine is not healthy")}
	go func() {
		defer close(l.done)
		ctx, cancel := context.WithTimeout(ctx, a.recallTimeout())
		defer cancel()
		if a.Engine.Healthy() {
			l.mems, l.err = a.recall(ctx, a.attender(), query, strings.TrimSpace(current), scope)
		}
	}()
	return l
}

// present writes what a lookup found for the model to read, and records on the
// turn that it was shown.
func (a *Ambient) present(ctx context.Context, l *lookup) string {
	if l.err != nil {
		// The turn goes on without its memory, which is the right call —
		// but it has to know. Silent, the model reads an empty recall as
		// "nothing was ever saved" and rebuilds what it learned last week,
		// and nobody finds out the engine was down until the pattern
		// repeats. The record on the turn is what the drift bands count.
		trace.TurnFrom(ctx).Event(trace.EventRecallFailed, l.err.Error())
		return memoryUnavailable
	}
	if ids := shownIDs(l.mems); len(ids) > 0 {
		// The turn's record names what it was shown, so the record can
		// later say which memories a use-based /reinforce would have
		// credited: the shown ids on a turn nobody corrected.
		trace.TurnFrom(ctx).Event(trace.EventMemoryShown, strings.Join(ids, ","))
		// A heartbeat is the machine reading its own memory to check on
		// itself, not the user returning to a subject, so it raises
		// nobody's attention. Scheduled tasks and jobs do: the user asked
		// for them.
		if quiet := a.attender(); quiet != nil && tools.ToolContextFrom(ctx).Channel != "system" {
			go a.attend(quiet, ids, l.scope.Space)
		}
	}
	return FormatMemories(l.mems, a.InjectMaxChars)
}

// attender is the engine's quiet-recall half when the engine can honour it,
// and nil when recall has to boost as it always has.
func (a *Ambient) attender() Attender {
	if at, ok := a.Engine.(Attender); ok && at.Attends() {
		return at
	}
	return nil
}

// attendTimeout bounds the boost that follows a turn's recall. Nobody waits
// on it, so it only has to end.
const attendTimeout = 30 * time.Second

// attend boosts the memories a turn was shown. It runs beside the turn and a
// failure costs those memories one boost, never the reply.
func (a *Ambient) attend(at Attender, ids []string, space string) {
	ctx, cancel := context.WithTimeout(context.Background(), attendTimeout)
	defer cancel()
	if err := at.Attend(ctx, ids, space); err != nil {
		slog.Warn("memory attend failed", "error", err)
	}
}

// defaultRecallTimeout is how long a turn waits for its memory. It is short
// on purpose: the reply is what the user is waiting for, and a turn that
// runs without its memory says so (see memoryUnavailable) rather than
// pretending nothing was ever learned. An engine that cannot answer inside
// it is the thing to fix — raising this spends the difference on every turn.
const defaultRecallTimeout = 10 * time.Second

func (a *Ambient) recallTimeout() time.Duration {
	if a.RecallTimeout > 0 {
		return a.RecallTimeout
	}
	return defaultRecallTimeout
}

// memoryUnavailable is what the turn is told when the engine did not answer.
// It names the absence so the model does not read it as an empty past, and
// it points at the two places that still hold what was learned.
const memoryUnavailable = "# Memory\n\nLong-term memory could not be consulted this turn: the memory engine did not answer. " +
	"Nothing from past sessions is available right now, so an empty recall is not evidence that something was never learned. " +
	"Check the skills catalog and the workspace files before assuming you are starting from scratch."

// memoryLate is what a spoken turn is told when its memory is still being
// looked up as it starts.
const memoryLate = "# Memory\n\nWhat past sessions hold on this is still being looked up, so nothing from them is here. " +
	"Answer without it. Use the recall tool only if the user is asking about something from the past."

// recall asks twice and interleaves the answers: once with the turn's own
// message, once with the conversation tail behind it. Neither query serves
// both shapes of turn on its own. A message that changes the subject is a few
// words inside a tail about something else — 5% of the text on the turn that
// exposed this — so the tail's embedding buries it, and a question about a
// person returns nothing about them while the fact sits in the graph. A
// message that only refers back ("and her?", "look again") names no subject at
// all, and the tail is the only thing that says what it is about. Capping how
// much tail rides along cannot separate the two: measured against both, every
// cap that rescued one lost the other. Asking twice serves both, and the
// second query costs one more call to a sidecar on loopback.
//
// The two run concurrently because this sits on the turn's critical path,
// before the model is called.
//
// The error is the engine not answering at all: one query of the two failing
// while the other answers is still a recall, and the turn gets what came
// back.
//
// quiet, when set, makes both recalls leave no trace; the caller boosts what
// the turn was actually shown.
func (a *Ambient) recall(ctx context.Context, quiet Attender, query, current string, scope Scope) ([]Memory, error) {
	if current == "" || current == query {
		return a.recallOne(ctx, quiet, query, scope)
	}
	var direct, contextual []Memory
	var directErr, contextualErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); direct, directErr = a.recallOne(ctx, quiet, current, scope) }()
	go func() { defer wg.Done(); contextual, contextualErr = a.recallOne(ctx, quiet, query, scope) }()
	wg.Wait()
	if directErr != nil && contextualErr != nil {
		return nil, directErr
	}
	return interleave(direct, contextual, a.TopK), nil
}

// recallOne is best-effort like everything else on this path: a failed recall
// costs the turn its memory, never its reply. The error comes back so the
// caller can say so.
func (a *Ambient) recallOne(ctx context.Context, quiet Attender, query string, scope Scope) ([]Memory, error) {
	recall := a.Engine.Recall
	if quiet != nil {
		recall = quiet.RecallQuiet
	}
	mems, err := recall(ctx, query, a.TopK, a.MinConfidence, scope)
	if err != nil {
		slog.Warn("memory recall failed", "error", err)
		return nil, err
	}
	// Dropped before the places are shared out: a bare label is never shown,
	// and one that held a place cost the turn a memory that would have been.
	var worth []Memory
	for _, m := range mems {
		if shown(m) {
			worth = append(worth, m)
		}
	}
	return worth, nil
}

// interleave merges two recalls, taking from the first list first so the
// turn's own words always hold the top slot, and dropping what both queries
// agreed on so a duplicate never costs a slot.
func interleave(first, second []Memory, limit int) []Memory {
	if limit <= 0 {
		limit = len(first) + len(second)
	}
	merged := make([]Memory, 0, limit)
	seen := make(map[string]struct{}, limit)
	add := func(m Memory) {
		if _, dup := seen[m.ID]; dup || len(merged) >= limit {
			return
		}
		seen[m.ID] = struct{}{}
		merged = append(merged, m)
	}
	for i := 0; i < len(first) || i < len(second); i++ {
		if i < len(first) {
			add(first[i])
		}
		if i < len(second) {
			add(second[i])
		}
	}
	return merged
}

// StoreExchange persists both sides of a completed turn as episodes, in the
// space the turn's channel writes to. Call it from a goroutine; it must never
// block a reply. If the memory engine is still cold-booting (first sidecar
// start downloads models), it waits for health rather than dropping the very
// first memories.
func (a *Ambient) StoreExchange(channel, chat, audience, speaker, userText, assistantText string) {
	a.storeExchange(channel, chat, audience, speaker, SourceUser, userText, assistantText)
}

// StoreAgentExchange is StoreExchange for a request no person made: another
// agent's, a job's, a subsystem's. Its words are recorded as an agent's, which
// the engine weighs below a person's and may prune, and attributed to that
// agent by name where there is one. A blank request stores the reply alone.
func (a *Ambient) StoreAgentExchange(channel, chat, audience, agent, request, reply string) {
	a.storeExchange(channel, chat, audience, agent, SourceAgent, request, reply)
}

func (a *Ambient) storeExchange(channel, chat, audience, speaker, requestSource, userText, assistantText string) {
	if a == nil || a.Engine == nil || !a.Engine.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	healthDeadline := time.Now().Add(90 * time.Second)
	for !a.Engine.Healthy() {
		if time.Now().After(healthDeadline) || ctx.Err() != nil {
			slog.Warn("memory store dropped; engine never became healthy")
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	// Who said it travels as the Source field, not as an English prefix on the
	// content. A prefix is invisible to smrti's scoring and decay — it reads as
	// ordinary text — so both sides of the turn used to be stored with equal
	// standing. It is also untranslated text injected into a multilingual graph.
	// A turn the room could hear is stored where the room can read it back.
	// The write happens whether or not recall was possible: what was said in
	// company is not a secret from anyone who was there, and dropping it
	// would lose the conversation for both of them.
	space, ok := a.scope(channel, chat, audience)
	if !ok && audience == tools.AudienceGuest {
		// A guest with no space of its own stores nothing: the default space
		// is the private graph.
		return
	}
	writeSpace := space.Space
	store := func(source, text string) {
		text = strings.TrimSpace(text)
		if text == "" || a.ignored(text) {
			return
		}
		if _, err := a.Engine.Remember(ctx, RememberRequest{
			Content: text, Source: source, Space: writeSpace, UnlessStored: true,
		}); err != nil {
			slog.Debug("memory store dropped", "error", err)
		}
	}
	store(requestSource, attribute(speaker, userText))
	store(SourceAgent, assistantText)
	// The turn that ends a gathering is the moment the two spaces have
	// finished diverging, and the moment nobody is waiting on a reply.
	if a.gatheringEnded(channel, audience) {
		a.signalBridge()
	}
}

// attribute names the person a memory came from, where the channel could tell
// one from another — a house with several voices, where "likes coffee without
// sugar" recorded against nobody in particular is a fact the agent will hand
// back to the wrong person.
//
// It goes in the content, which is not the compromise it looks like. Source
// carries standing (a human asserted this, or the agent did) and is a closed
// set the engine reasons about — smrti's own tool normalizes anything else
// away — so a name cannot ride there. Nor is a name the untranslated English
// the prefix rule warns about: it is a proper noun, which reads the same in
// every language the graph holds. Real per-person retrieval needs memory
// spaces, which is a decision about whether a household shares what it knows,
// not something to settle here.
func attribute(speaker, text string) string {
	if speaker == "" || strings.TrimSpace(text) == "" {
		return text
	}
	return speaker + ": " + text
}
