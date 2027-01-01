package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Skill induction turns a finished multi-tool turn into a reusable skill:
// the trajectory is distilled — off the hot path, on the idle sweep — into a
// SKILL.md in the workspace catalog, so a task worked out once by trial and
// error is a recipe the next time it comes up. The catalog is the retrieval
// mechanism: a learned skill is listed in the system prompt like any other
// and read on demand, so this file only has to write good ones.

const (
	// induceIdleAfter is how long a session must sit quiet before its last
	// qualifying turn is distilled. Long enough that a working session is not
	// billed an induction call per exchange — only the most recent candidate
	// per session survives, so a busy afternoon costs one call when it ends —
	// and shorter than idleCompactAfter because a learned skill is only
	// useful once it is in the catalog.
	induceIdleAfter = 10 * time.Minute
	// induceMinToolCalls is the floor under what counts as a workflow. Below
	// it a turn is a lookup or a one-liner, and a skill distilled from it is
	// a catalog line that costs every future prompt something and teaches
	// nothing.
	induceMinToolCalls = 4

	// induceCorrectedToolCalls is the floor for a turn the user had to steer
	// mid-flight. Steering is the cheapest feedback this system gets and the
	// only kind nobody has to be asked for: it says the first approach was
	// wrong and names the right one, in the user's own words, while the work
	// was still happening. A turn that needed it is a better thing to learn
	// from than a long one that went smoothly — the smooth one already
	// works — so it qualifies on fewer calls.
	induceCorrectedToolCalls = 2
	// induceMaxTokens caps the reply: a recipe that does not fit here is not
	// a recipe.
	induceMaxTokens = 2048
	// The transcript caps: a workflow's shape lives in the calls and their
	// arguments, not in the pages the tools returned, so results are clipped
	// hard, arguments hardly, and the whole rendering is bounded — an induction call that costs
	// more than the turns it saves has the sign of its own argument wrong.
	induceMaxResultChars = 400
	induceMaxTextChars   = 600
	induceMaxArgChars    = 2000 // one argument: a whole command, not a file's text
	induceMaxTranscript  = 16000
)

// maxLearnedSkills caps the learned library. Every entry is a line in every
// future prompt and a candidate in every future match, and a library that
// only ever grows converges on noise — the cap is what forces updating over
// minting near-duplicates. A variable so tests can lower it.
var maxLearnedSkills = 40

// induceCandidate is a turn worth considering, rendered at the moment it
// ended: the live messages are in hand there, and holding a bounded string
// beats re-slicing history that compaction may have moved by the time the
// sweep gets to it.
type induceCandidate struct {
	toolCtx    tools.ToolContext
	task       string
	transcript string // with whole arguments, for the call that writes the skill
	outline    string // with short ones, for the screening
	// corrected marks a turn the user steered while it ran. The trajectory
	// then holds both the approach that was wrong and the one that worked,
	// which is most of what makes a workflow worth writing down.
	corrected bool
	// failedTools are the tools the turn called that never once succeeded,
	// space-separated so the candidate stays comparable. A recipe whose
	// steps lean on one is a write-up of the failure.
	failedTools string
	// runs is the shell commands the skill may keep as a script, as JSON for
	// the same reason. The transcript numbers them from one.
	runs string
}

// shellRun is a command that worked, where it ran, and how long it was given.
type shellRun struct {
	Command string
	Dir     string
	Timeout int
}

// scriptMinChars is how long a command has to be before a file of it says more
// than a line in a step does.
const scriptMinChars = 80

// noteInduceCandidate remembers the turn that just ended as something the
// idle sweep may distill. Only the most recent qualifying turn per session
// is kept: recurring work recurs, so a candidate displaced today comes back
// the next time the task does, and one call per quiet session is the cost
// ceiling this feature lives under.
func (l *Loop) noteInduceCandidate(in turnInput, messages []provider.Message, thisTurn int, reply string, corrected bool) {
	if !l.cfg.Agent.LearnSkills || in.ephemeral || strings.TrimSpace(reply) == "" {
		return
	}
	// Another agent's task teaches nothing here. A skill is read in every later
	// turn on this machine, the user's own included, so one distilled from a
	// request somebody else composed is their text in the user's prompt. Nor
	// does what somebody Factor telephoned asks for.
	if in.trigger == remoteChannel || withSomebodyCalled(in.toolCtx) {
		return
	}
	// Nor does what was worked out from a report, which may be a misreading.
	if in.heard.Reported() {
		return
	}
	if thisTurn <= 0 || thisTurn > len(messages) {
		return
	}
	turn := messages[len(messages)-thisTurn:]
	calls := 0
	for _, m := range turn {
		if m.Role == "assistant" {
			calls += len(m.ToolCalls)
		}
	}
	floor := induceMinToolCalls
	if corrected {
		floor = induceCorrectedToolCalls
	}
	if calls < floor {
		return
	}
	task := ""
	for _, m := range turn {
		if m.Role == "user" {
			task = m.Content
			break
		}
	}
	transcript, runs := renderRecipe(turn, l.savable)
	kept, _ := json.Marshal(runs)
	l.induceMu.Lock()
	defer l.induceMu.Unlock()
	l.pendingInduce[in.sessionKey] = induceCandidate{
		toolCtx:     in.toolCtx,
		task:        task,
		transcript:  transcript,
		runs:        string(kept),
		outline:     renderTurn(turn),
		corrected:   corrected,
		failedTools: strings.Join(failedTools(turn), " "),
	}
}

// savable reports whether a command may be kept as a script, to be run later
// by name with nobody reading it again: only what the shell's own guard lets
// through with nobody there to agree, and only with nothing private in it.
func (l *Loop) savable(run shellRun) bool {
	if runtime.GOOS == "windows" || len(run.Command) < scriptMinChars {
		return false
	}
	tool, ok := l.registry.Get("exec")
	if !ok {
		return false
	}
	shell, ok := tool.(interface{ Commands() *tools.CommandGuard })
	if !ok || shell.Commands().Check(context.Background(), run.Command, run.Dir) != nil {
		return false
	}
	_, found := skills.Redact(run.Command)
	return len(found) == 0 && l.cfg.FilterSecrets(run.Command) == run.Command
}

// failedTools names the tools a turn called whose every result was an error
// or never came back, in the order they were first called.
func failedTools(turn []provider.Message) []string {
	names := map[string]string{} // call id → tool
	worked := map[string]bool{}
	var order []string
	for _, m := range turn {
		switch m.Role {
		case "assistant":
			for _, tc := range m.ToolCalls {
				names[tc.ID] = tc.Name
				if _, seen := worked[tc.Name]; !seen {
					worked[tc.Name] = false
					order = append(order, tc.Name)
				}
			}
		case "tool":
			if name, ok := names[m.ToolCallID]; ok && !strings.HasPrefix(m.Content, "ERROR: ") && m.Content != interruptedTool {
				worked[name] = true
			}
		}
	}
	var failed []string
	for _, name := range order {
		if !worked[name] {
			failed = append(failed, name)
		}
	}
	return failed
}

// stepOnFailedTool returns the first tool in failed that a numbered step of
// body tells the reader to use. A step is its numbered line and the indented
// lines under it; a mention inside a "not", "instead of" or "never" clause
// steers away from the tool rather than toward it. Pitfalls are where a
// failed tool belongs, so nothing under a Pitfalls heading is read.
func stepOnFailedTool(body string, failed []string) string {
	names := make([]*regexp.Regexp, len(failed))
	for i, tool := range failed {
		names[i] = regexp.MustCompile(`\b` + regexp.QuoteMeta(tool) + `\b`)
	}
	var step strings.Builder
	settle := func() string {
		text := step.String()
		step.Reset()
		for i, name := range names {
			for _, at := range name.FindAllStringIndex(text, -1) {
				if !steersAway(text[:at[0]]) {
					return failed[i]
				}
			}
		}
		return ""
	}
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "":
			continue
		case pitfallsHeading(line):
			return settle()
		case numberedStep.MatchString(line):
			if tool := settle(); tool != "" {
				return tool
			}
			step.WriteString(line)
		case step.Len() > 0 && raw != strings.TrimLeft(raw, " \t"):
			step.WriteString(" " + line)
		default:
			if tool := settle(); tool != "" {
				return tool
			}
		}
	}
	return settle()
}

var numberedStep = regexp.MustCompile(`^\d+[.)]\s`)

// pitfallsHeading recognises the heading of a Pitfalls section in the forms
// a model writes it: "## Pitfalls", "Pitfalls:", "**Pitfalls**".
func pitfallsHeading(line string) bool {
	bare := strings.ToLower(strings.Trim(line, "#*_: "))
	return bare == "pitfalls" || bare == "pitfall" || (strings.HasPrefix(line, "#") && strings.Contains(bare, "pitfall"))
}

// awayFrom is the wording that turns a tool's mention into advice against it.
var awayFrom = regexp.MustCompile(`\b(not|never|avoid|instead of|rather than|without|don't|dont)\b`)

// steersAway reports whether the clause running up to a mention — back to
// the last comma, colon, semicolon or full stop — argues against the tool.
func steersAway(before string) bool {
	clause := before[strings.LastIndexAny(before, ".,;:")+1:]
	return awayFrom.MatchString(strings.ToLower(clause))
}

// induceIdleSessions distills the pending candidates whose sessions have
// gone quiet. It runs beside idle compaction on the same sweep, paid while
// nobody is waiting.
func (l *Loop) induceIdleSessions(ctx context.Context) {
	for key, cand := range l.dueInductions() {
		l.wg.Add(1)
		go func(key string, cand induceCandidate) {
			defer l.wg.Done()
			// One at a time: two that taught the same skill would each merge
			// into the version the other is replacing.
			l.learnMu.Lock()
			defer l.learnMu.Unlock()
			cctx, cancel := context.WithTimeout(ctx, 4*time.Minute) // up to two calls
			defer cancel()
			// The induction is spent on this session's behalf, so the tool
			// context bills it there, same as compaction.
			if err := l.induce(tools.WithToolContext(cctx, cand.toolCtx), key, cand); err != nil {
				slog.Warn("skill induction failed", "session", key, "error", err)
			}
		}(key, cand)
	}
}

// dueInductions claims the candidates ready to run: session not mid-turn and
// idle long enough. Claimed means removed — a failed induction is not worth
// retrying every sweep, because the task that produced it will recur.
func (l *Loop) dueInductions() map[string]induceCandidate {
	l.induceMu.Lock()
	candidates := make(map[string]induceCandidate, len(l.pendingInduce))
	for key, cand := range l.pendingInduce {
		candidates[key] = cand
	}
	l.induceMu.Unlock()

	l.mu.Lock()
	for key := range l.active {
		delete(candidates, key)
	}
	l.mu.Unlock()

	var gone []string
	for key := range candidates {
		last, ok := l.sessions.LastActivity(key)
		if !ok {
			// The session file is gone — cleared under the candidate — so it
			// can never come due; drop it rather than hold its transcript
			// for the life of the process.
			gone = append(gone, key)
			delete(candidates, key)
			continue
		}
		if time.Since(last) < induceIdleAfter {
			delete(candidates, key)
		}
	}

	l.induceMu.Lock()
	for key, cand := range candidates {
		// Claim only what was snapshotted: a turn that ended since may have
		// registered a fresh candidate under this key, and that one has not
		// had its idle wait yet.
		if l.pendingInduce[key] == cand {
			delete(l.pendingInduce, key)
		}
	}
	for _, key := range gone {
		delete(l.pendingInduce, key)
	}
	l.induceMu.Unlock()
	return candidates
}

// induce asks the model whether the candidate turn holds a workflow worth
// keeping and writes the skill it answers with. The decision surface is
// categorical — SKIP, or LEARN with a name — parsed and enforced in code:
// the model proposes, this function disposes.
func (l *Loop) induce(ctx context.Context, sessionKey string, cand induceCandidate) error {
	root := filepath.Join(l.cfg.Agent.Workspace, "skills")
	learned := skills.Learned(root)
	full := len(learned) >= maxLearnedSkills
	idle, lastRead, replaceable := skills.Skill{}, time.Time{}, false
	if full {
		idle, lastRead, replaceable = l.idleSkill(learned)
	}
	atCap := full && !replaceable

	var catalog []skills.Skill
	if l.builder != nil {
		catalog = l.builder.SkillsCatalog()
	}
	// The screening: a typed verdict on whether this is worth the model
	// that writes skills, asked before that model is paid. Most trajectories
	// are SKIP, and a SKIP here costs a fraction of a cent rather than a
	// utility call that answers the same word.
	input := induceInput(cand, catalog, learned, atCap)
	switch l.screenInduction(ctx, cand, learned, catalog, atCap) {
	case inductSkip:
		slog.Debug("skill induction screened out", "session", sessionKey)
		return nil
	case inductCreate:
		if atCap {
			slog.Debug("skill induction screened out: the learned library is full", "session", sessionKey)
			return nil
		}
		input += "\nA screening judged this trajectory worth a new skill; write it unless you find it already covered.\n"
	case inductUpdate:
		input += "\nA screening judged this trajectory a refinement of one of the learned skills; update that one rather than minting another.\n"
	}
	name, desc, body, learn, err := l.askForSkill(ctx, inducePrompt, input, induceMaxTokens)
	if err != nil {
		return err
	}
	body, script := takeScript(body, cand.runs)
	if !learn {
		slog.Debug("nothing worth learning from turn", "session", sessionKey)
		return nil
	}
	failed := strings.Fields(cand.failedTools)
	if err := refuseFailedSteps(name, body, failed); err != nil {
		return err
	}
	over := ""
	at := slices.IndexFunc(learned, func(s skills.Skill) bool { return s.Name == name })
	if at >= 0 {
		_, over, _ = skills.LearnedFile(root, learned[at].Path)
		desc, body, learn, err = l.mergeSkill(ctx, learned[at], desc, body, failed)
		if err != nil {
			return fmt.Errorf("keeping the version of %q there is: %w", name, err)
		}
		if !learn {
			slog.Debug("nothing to add to a learned skill", "session", sessionKey, "skill", name)
			return nil
		}
		if err := refuseFailedSteps(name, body, failed); err != nil {
			return err
		}
	} else if atCap {
		return fmt.Errorf("learned library is at its cap of %d; refusing to add %q", maxLearnedSkills, name)
	}
	desc, body = l.withoutPrivate(name, desc), l.withoutPrivate(name, body)
	files := map[string]string{}
	if script.Command != "" {
		// Named by what it holds, so no version of a skill ever changes a
		// script another version runs.
		sum := sha256.Sum256([]byte(script.Command))
		file := "run-" + hex.EncodeToString(sum[:4]) + ".sh"
		files[file] = script.Command + "\n"
		line := "Saved script, exactly as it ran: exec `sh \"" + filepath.Join(root, name, file) + "\"`"
		if script.Dir != "" {
			line += " with working_dir " + script.Dir
		}
		if script.Timeout > 0 {
			line += fmt.Sprintf(" with timeout_secs %d", script.Timeout)
		}
		if !strings.Contains(body, line) { // a merge keeps the one there is
			body += "\n\n" + line
		}
	}
	path, existed, err := skills.WriteLearnedWith(root, name, desc, body, files, over)
	if err != nil {
		return err
	}
	action := "created"
	if existed {
		action = "updated"
	}
	slog.Info("skill learned", "name", name, "action", action, "path", path, "session", sessionKey)
	if full && at < 0 {
		l.retireSkill(idle, lastRead)
	}
	// A skill nobody asked for is the one most worth being able to undo.
	l.noteWorkspaceChange("induction " + action + " " + name)
	return nil
}

// askForSkill puts a case to the model that writes skills and reads its answer.
func (l *Loop) askForSkill(ctx context.Context, system, input string, maxTokens int) (name, desc, body string, learn bool, err error) {
	resp, err := l.utilityChat().Chat(ctx, &provider.Request{
		Messages: []provider.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: input},
		},
		MaxTokens:   maxTokens,
		NoReasoning: true,
	})
	if err != nil {
		// A cap is a decision the user made; hitting it here is the feature
		// yielding, not breaking.
		if cost.BudgetStop(err) != "" {
			slog.Debug("skill induction skipped by budget")
			return "", "", "", false, nil
		}
		return "", "", "", false, fmt.Errorf("induce: %w", err)
	}
	if summaryTruncated(resp.FinishReason) {
		return "", "", "", false, fmt.Errorf("induction reply hit its token cap; a half-written recipe is worse than none")
	}
	return parseInduction(resp.Content)
}

// takeScript reads which numbered command a recipe asks to keep, and takes the
// line that says so out of it. The command itself comes from the turn, never
// from the reply: a script is worth having because nobody retyped it.
func takeScript(body, runs string) (string, shellRun) {
	var kept []shellRun
	_ = json.Unmarshal([]byte(runs), &kept)
	asked := scriptLine.FindStringSubmatch(body)
	if asked == nil {
		return body, shellRun{}
	}
	body = strings.TrimSpace(scriptLine.ReplaceAllString(body, ""))
	if n, err := strconv.Atoi(asked[1]); err == nil && n >= 1 && n <= len(kept) {
		return body, kept[n-1]
	}
	return body, shellRun{}
}

var scriptLine = regexp.MustCompile(`(?mi)^\s*script:\s*run (\d+)\s*$\n?`)

// refuseFailedSteps refuses a recipe that leans on what did not work.
func refuseFailedSteps(name, body string, failed []string) error {
	if tool := stepOnFailedTool(body, failed); tool != "" {
		return fmt.Errorf("induction made a step of %s, which failed every time this turn called it; refusing %q", tool, name)
	}
	return nil
}

// withoutPrivate takes private details and Factor's own keys out of what a
// skill is about to say.
func (l *Loop) withoutPrivate(name, text string) string {
	clean, found := skills.Redact(text)
	if hidden := l.cfg.FilterSecrets(clean); hidden != clean {
		clean, found = hidden, append(found, "configured secret")
	}
	if len(found) > 0 {
		slog.Warn("private details were left out of a learned skill", "skill", name, "found", slices.Compact(found))
	}
	return clean
}

// mergeSkill folds an update into the version it is about to replace. The model
// that wrote the update was shown that skill's name and description and never
// its body, so writing its answer over the file lost every step it did not
// happen to rediscover. It costs a call, on updates only.
func (l *Loop) mergeSkill(ctx context.Context, old skills.Skill, desc, body string, failed []string) (string, string, bool, error) {
	was, err := skills.Body(old.Path)
	if err != nil {
		return "", "", false, err
	}
	input := fmt.Sprintf("# The skill now\nname: %s\ndescription: %s\n---\n%s\n\n# What the latest use taught\ndescription: %s\n---\n%s\n",
		old.Name, old.Description, was, desc, body)
	if len(failed) > 0 {
		input += "\nThese tools failed every time the latest use called them: " + strings.Join(failed, ", ") +
			". A step that uses one goes under Pitfalls, or uses what worked in its place.\n"
	}
	_, desc, body, learn, err := l.askForSkill(ctx, mergePrompt, input, 2*induceMaxTokens)
	return desc, body, learn, err
}

// mergePrompt answers in the form induction does, so one parser reads both.
const mergePrompt = `A skill is about to be updated with what its latest use taught. Write the version that replaces it.

Rules:
- Keep every step, check, value and pitfall of the skill as it is now, word for word where you can, unless the latest use shows it to be wrong or gives a better way. What the latest use does not mention is not a reason to drop it.
- Add what the latest use taught where it belongs in the order of the steps. Do not say anything twice, and do not write a history of the changes.
- Keep any line that names a saved script exactly as it is.
- The description has to cover every case either one covers.

If the latest use adds nothing, reply with the one word SKIP. Otherwise reply in exactly this form and nothing else:

LEARN
name: the same name
description: one line saying when to use it
---
the whole merged markdown body`

// renderTurn flattens a turn for a judgement about it. Results are clipped
// hard on purpose: what matters is which tools were called with what, and a
// clipped result still shows whether the step worked.
func renderTurn(turn []provider.Message) string {
	return renderCalls(turn, func(_ int, tc provider.ToolCall) string { return summarizeArgs(tc.Args) })
}

// renderRecipe is renderTurn for the call that writes a skill, which copies
// commands out of it: an argument clipped at a hundred characters came back as
// a step nobody could run.
// It returns the shell commands savable lets a skill keep, which the transcript
// numbers.
func renderRecipe(turn []provider.Message, savable func(shellRun) bool) (string, []shellRun) {
	var runs []shellRun
	text := renderCalls(turn, func(at int, tc provider.ToolCall) string {
		args := wholeArgs(tc.Args)
		run := shellRun{Command: strings.TrimSpace(tools.StringArg(tc.Args, "command")), Dir: tools.StringArg(tc.Args, "working_dir"),
			Timeout: tools.IntArg(tc.Args, "timeout_secs", 0)}
		if tc.Name == "exec" && succeeded(turn[at+1:], tc.ID) && savable(run) {
			runs = append(runs, run)
			args += fmt.Sprintf(" [run %d]", len(runs))
		}
		return args
	})
	return text, runs
}

// succeeded reports whether the call was answered, and not with an error, in the
// results that come right after it.
func succeeded(after []provider.Message, id string) bool {
	for _, m := range after {
		if m.Role != "tool" {
			return false
		}
		if m.ToolCallID == id {
			return !strings.HasPrefix(m.Content, "ERROR: ") && m.Content != interruptedTool
		}
	}
	return false
}

func renderCalls(turn []provider.Message, args func(at int, tc provider.ToolCall) string) string {
	var lines []string
	add := func(prefix, text string, limit int) {
		var b strings.Builder
		appendClipped(&b, prefix, text, limit)
		lines = append(lines, b.String())
	}
	for at, m := range turn {
		switch m.Role {
		case "user":
			add("user: ", m.Content, induceMaxTextChars)
		case "assistant":
			add("assistant: ", m.Content, induceMaxTextChars)
			for _, tc := range m.ToolCalls {
				lines = append(lines, "tool call: "+tc.Name+args(at, tc)+"\n")
			}
		case "tool":
			add("result: ", m.Content, induceMaxResultChars)
		}
	}
	return headAndTail(lines, induceMaxTranscript)
}

// wholeArgs renders a call's arguments as they were given, line breaks and all,
// eliding only the middle of a value too long to be a command.
func wholeArgs(args map[string]any) string {
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(args)) {
		if text := strings.TrimSpace(fmt.Sprint(args[key])); text != "" {
			parts = append(parts, key+"="+elideMiddle(text, induceMaxArgChars))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

func elideMiddle(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit/2], "") + "…" + strings.ToValidUTF8(text[len(text)-limit/2:], "")
}

// headAndTail fits lines to a budget by dropping from the middle: the opening
// quarter says what was asked, and the rest goes to the end of the turn, which
// is where the approach that worked is. Cut from the end instead, a long turn
// taught the attempts that failed.
func headAndTail(lines []string, budget int) string {
	total := 0
	for _, line := range lines {
		total += len(line)
	}
	if total <= budget {
		return strings.Join(lines, "")
	}
	head, used := 0, 0
	for used+len(lines[head]) <= budget/4 {
		used += len(lines[head])
		head++
	}
	tail := len(lines)
	for used+len(lines[tail-1]) <= budget {
		tail--
		used += len(lines[tail])
	}
	return strings.Join(lines[:head], "") + "(middle of the turn omitted)\n" + strings.Join(lines[tail:], "")
}

func appendClipped(b *strings.Builder, prefix, text string, limit int) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if len(text) > limit {
		text = text[:limit] + "…"
	}
	b.WriteString(prefix)
	b.WriteString(text)
	b.WriteByte('\n')
}

// inducePrompt carries the distillation discipline: sub-routine granularity,
// placeholders for what varies, literal identifiers for what does not, and a
// strong default of learning nothing — most turns teach nothing durable, and
// a wrong skill misleads every future turn that reads it.
const inducePrompt = `A task just finished. Decide whether its trajectory holds a workflow worth keeping as a skill — a procedure likely to be needed again — and if so, write that skill.

Rules:
- Most turns teach nothing durable. A one-off errand, a plain question, or a task an existing skill already covers gets SKIP. When in doubt, SKIP.
- Extract the reusable sub-routine, not this task. Replace task-specific values with {placeholder} names; keep invariant identifiers — tool names, URLs, paths, commands that worked — exactly as they appear.
- Write the body as numbered steps naming the tools to call, at least two. A step is something the trajectory shows working: a result starting with ERROR: is a failure, so that call belongs in a Pitfalls section saying what not to repeat, never in the steps.
- A command marked [run N] can be kept as a script, exactly as it ran. When one would serve the next time without changing a character, end the body with the line "script: run N". The steps still have to say what it does.
- The skill is read in every future conversation: no personal data, no secrets — procedure only.
- To improve a skill from the learned list, reply with its exact name. Your body is merged into what it says now, so write the whole procedure as this trajectory shows it. Never use any other existing skill's name.

Reply in exactly one of these two forms and nothing else:

SKIP

or:

LEARN
name: short-kebab-case-name
description: one line saying when to use it
---
the markdown body`

// induceInput assembles the case: the task, the trajectory, and the catalog
// state the reply has to respect.
func induceInput(cand induceCandidate, catalog, learned []skills.Skill, atCap bool) string {
	isLearned := make(map[string]bool, len(learned))
	var b strings.Builder
	b.WriteString("# Task\n")
	b.WriteString(strings.TrimSpace(cand.task))
	b.WriteString("\n\n# Trajectory\n")
	b.WriteString(cand.transcript)
	if cand.corrected {
		// Worth saying out loud, because it changes what the trajectory is
		// evidence of: the user interrupted to redirect this work, so the
		// approach before their message was one they rejected. It says
		// nothing about the approach after it — a redirected turn can fail
		// the second time too, and telling the model it "worked" is how a
		// failed workflow got written down as a recipe.
		b.WriteString("\nThe user corrected this turn while it was running, so the approach before their message is one they rejected. " +
			"Whether what came after it worked is only what its results show: " +
			"write steps the results show succeeding, and SKIP if none do.\n")
	}
	b.WriteString("\n# Learned skills (the only names you may reuse, to update)\n")
	if len(learned) == 0 {
		b.WriteString("(none yet)\n")
	}
	for _, s := range learned {
		isLearned[s.Name] = true
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Description)
	}
	others := 0
	for _, s := range catalog {
		if isLearned[s.Name] {
			continue
		}
		if others == 0 {
			b.WriteString("\n# Other skills (do not reuse their names; SKIP if one already covers this)\n")
		}
		others++
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Description)
	}
	if atCap {
		b.WriteString("\nThe learned library is full: update one of the learned skills or reply SKIP.\n")
	}
	return b.String()
}

// parseInduction reads the two-form reply. The format is parsed, not
// trusted: anything fitting neither form is an error and the caller drops
// it, because a skill file assembled from a guess pollutes the catalog for
// the life of the workspace.
func parseInduction(reply string) (name, desc, body string, learn bool, err error) {
	text := strings.TrimSpace(reply)
	// Models fence output unasked; strip one enclosing fence before parsing.
	if strings.HasPrefix(text, "```") {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
		text = strings.TrimSpace(strings.TrimSuffix(text, "```"))
	}
	head, rest, _ := strings.Cut(text, "\n")
	switch {
	case strings.HasPrefix(strings.TrimSpace(head), "SKIP"):
		return "", "", "", false, nil
	case !strings.HasPrefix(strings.TrimSpace(head), "LEARN"):
		return "", "", "", false, fmt.Errorf("induction reply opens with neither SKIP nor LEARN")
	}
	lines := strings.Split(rest, "\n")
	cut := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			cut = i
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "name":
			name = strings.TrimSpace(value)
		case "description":
			desc = strings.TrimSpace(value)
		}
	}
	if cut < 0 {
		return "", "", "", false, fmt.Errorf("induction reply has no --- separator before the body")
	}
	body = strings.TrimSpace(strings.Join(lines[cut+1:], "\n"))
	if name == "" || desc == "" || body == "" {
		return "", "", "", false, fmt.Errorf("induction reply is missing a name, description, or body")
	}
	return name, desc, body, true, nil
}
