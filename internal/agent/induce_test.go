package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
)

func learnReply(name string) func(*provider.Request) (*provider.Response, error) {
	return final("LEARN\nname: " + name + "\ndescription: when testing the probe\n---\n1. call probe\n2. read the result")
}

// probeTurn builds a persisted-shape turn tail: the opening user message,
// n assistant tool-call iterations with their results, and a final answer.
func probeTurn(n int) ([]provider.Message, int) {
	msgs := []provider.Message{{Role: "user", Content: "do the thing"}}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "t", Name: "probe", Args: map[string]any{"value": "x"}}}},
			provider.Message{Role: "tool", ToolCallID: "t", Content: "probe saw x"},
		)
	}
	msgs = append(msgs, provider.Message{Role: "assistant", Content: "done"})
	return msgs, len(msgs)
}

func skillsRoot(h *harness) string {
	return filepath.Join(h.loop.cfg.Agent.Workspace, "skills")
}

// ageSession backdates the session file so LastActivity reads as idle.
func ageSession(t *testing.T, h *harness, fileStem string) {
	t.Helper()
	past := time.Now().Add(-induceIdleAfter - time.Minute)
	path := filepath.Join(h.loop.cfg.Agent.Workspace, "sessions", fileStem+".jsonl")
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

func TestParseInduction(t *testing.T) {
	cases := []struct {
		in    string
		learn bool
		name  string
		fails bool
	}{
		{in: "SKIP", learn: false},
		{in: "  SKIP — a one-off errand\n", learn: false},
		{in: "LEARN\nname: probe-routine\ndescription: run the probe\n---\n1. a\n2. b", learn: true, name: "probe-routine"},
		{in: "```\nLEARN\nname: fenced\ndescription: d\n---\nbody\n```", learn: true, name: "fenced"},
		{in: "LEARN\nname: no-separator\ndescription: d\nbody", fails: true},
		{in: "LEARN\ndescription: missing name\n---\nbody", fails: true},
		{in: "LEARN\nname: empty-body\ndescription: d\n---\n   ", fails: true},
		{in: "sure, here is a skill", fails: true},
	}
	for _, c := range cases {
		name, desc, body, learn, err := parseInduction(c.in)
		if c.fails {
			if err == nil {
				t.Errorf("%q: expected error, got learn=%v name=%q", c.in, learn, name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if learn != c.learn || name != c.name {
			t.Errorf("%q: learn=%v name=%q", c.in, learn, name)
		}
		if learn && (desc == "" || body == "") {
			t.Errorf("%q: empty desc or body", c.in)
		}
	}
}

func TestRenderTurnClipsAndBounds(t *testing.T) {
	turn := []provider.Message{
		{Role: "user", Content: strings.Repeat("u", induceMaxTextChars+100)},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{Name: "probe", Args: map[string]any{"value": "x"}}}},
		{Role: "tool", Content: strings.Repeat("r", induceMaxResultChars+100)},
		{Role: "assistant", Content: "done"},
	}
	out := renderTurn(turn)
	if !strings.Contains(out, "tool call: probe(value=x)") {
		t.Fatalf("tool call missing:\n%s", out)
	}
	if strings.Contains(out, strings.Repeat("r", induceMaxResultChars+1)) {
		t.Fatal("tool result not clipped")
	}
	if !strings.Contains(out, "…") {
		t.Fatal("no clip marker")
	}

	var huge []provider.Message
	for i := 0; i < 200; i++ {
		huge = append(huge, provider.Message{Role: "tool", Content: strings.Repeat("x", induceMaxResultChars)})
	}
	huge[0].Content, huge[len(huge)-1].Content = "how it began", "how it ended"
	bounded := renderTurn(huge)
	if !strings.Contains(bounded, "how it began") || !strings.Contains(bounded, "(middle of the turn omitted)") || !strings.Contains(bounded, "how it ended") {
		t.Fatal("an oversized turn is not cut in the middle")
	}
	if len(bounded) > induceMaxTranscript+induceMaxResultChars+100 {
		t.Fatalf("transcript too large: %d", len(bounded))
	}
}

// A step is copied out of the transcript, so a command has to be in it whole.
func TestRenderRecipeKeepsACommandWhole(t *testing.T) {
	command := "python3 - <<'EOF'\nimport json\n" + strings.Repeat("rows.append(1)\n", 30) + "print(len(rows))\nEOF"
	body := strings.Repeat("é", 4000)
	turn := []provider.Message{{Role: "assistant", ToolCalls: []provider.ToolCall{
		{Name: "exec", Args: map[string]any{"command": command, "working_dir": "/srv", "note": " "}},
		{Name: "write_file", Args: map[string]any{"content": body}},
		{Name: "list"},
	}}}
	out, _ := renderRecipe(turn, func(shellRun) bool { return false })
	for _, want := range []string{"tool call: exec(command=" + command + ", working_dir=/srv)\n", "tool call: list\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if len(out) > len(command)+induceMaxArgChars+200 || !utf8.ValidString(out) || !strings.Contains(out, "é…é") {
		t.Errorf("a file's text was not elided cleanly: %d bytes", len(out))
	}
	if short := renderTurn(turn); strings.Contains(short, command) {
		t.Error("the screening is handed whole commands, which crowd out its window")
	}
}

func TestNoteInduceCandidateFilters(t *testing.T) {
	h := newHarness(t)
	in := turnInput{sessionKey: "cli:x", toolCtx: tools.ToolContext{SessionKey: "cli:x"}}
	msgs, n := probeTurn(induceMinToolCalls)

	pending := func() int {
		h.loop.induceMu.Lock()
		defer h.loop.induceMu.Unlock()
		return len(h.loop.pendingInduce)
	}

	few, fewN := probeTurn(induceMinToolCalls - 1)
	h.loop.noteInduceCandidate(in, few, fewN, "done", false)
	if pending() != 0 {
		t.Fatal("registered a turn below the tool-call floor")
	}
	h.loop.noteInduceCandidate(turnInput{sessionKey: "cli:x", ephemeral: true}, msgs, n, "done", false)
	if pending() != 0 {
		t.Fatal("registered an ephemeral turn")
	}
	h.loop.noteInduceCandidate(in, msgs, n, "   ", false)
	if pending() != 0 {
		t.Fatal("registered a turn with no reply")
	}
	h.loop.noteInduceCandidate(in, msgs, 0, "done", false)
	if pending() != 0 {
		t.Fatal("registered a turn with nothing recorded")
	}
	remote := in
	remote.trigger = remoteChannel
	h.loop.noteInduceCandidate(remote, msgs, n, "done", true)
	if pending() != 0 {
		t.Fatal("registered another agent's task")
	}
	h.loop.cfg.Agent.LearnSkills = false
	h.loop.noteInduceCandidate(in, msgs, n, "done", false)
	if pending() != 0 {
		t.Fatal("registered with learning disabled")
	}
	h.loop.cfg.Agent.LearnSkills = true

	h.loop.noteInduceCandidate(in, msgs, n, "done", false)
	if pending() != 1 {
		t.Fatal("qualifying turn not registered")
	}
	h.loop.induceMu.Lock()
	cand := h.loop.pendingInduce["cli:x"]
	h.loop.induceMu.Unlock()
	if cand.task != "do the thing" || !strings.Contains(cand.transcript, "tool call: probe") {
		t.Fatalf("candidate = %+v", cand)
	}
}

func TestInduceWritesSkillAndPromptCarriesCase(t *testing.T) {
	h := newHarness(t, learnReply("probe-routine"))
	root := skillsRoot(h)
	writeSkillDir(t, root, "manual", "---\nname: manual\ndescription: installed by hand\n---\n\nbody\n")
	cand := induceCandidate{
		toolCtx:    tools.ToolContext{SessionKey: "cli:x"},
		task:       "check the probe",
		transcript: "user: check the probe\ntool call: probe(value=1)\nresult: ok\n",
	}
	if err := h.loop.induce(context.Background(), "cli:x", cand); err != nil {
		t.Fatal(err)
	}

	learned := skills.Learned(root)
	if len(learned) != 1 || learned[0].Name != "probe-routine" {
		t.Fatalf("Learned() = %+v", learned)
	}
	data, _ := os.ReadFile(learned[0].Path)
	if !strings.Contains(string(data), "learned: true") || !strings.Contains(string(data), "1. call probe") {
		t.Fatalf("skill content:\n%s", data)
	}

	req := h.chat.requests[0]
	if len(req.Tools) != 0 {
		t.Fatal("induction call should carry no tools")
	}
	input := req.Messages[1].Content
	for _, want := range []string{"check the probe", "tool call: probe(value=1)", "manual: installed by hand", "(none yet)"} {
		if !strings.Contains(input, want) {
			t.Fatalf("induction input missing %q:\n%s", want, input)
		}
	}
}

func TestInduceSkipWritesNothing(t *testing.T) {
	h := newHarness(t, final("SKIP"))
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err != nil {
		t.Fatal(err)
	}
	if got := skills.Learned(skillsRoot(h)); len(got) != 0 {
		t.Fatalf("SKIP wrote a skill: %+v", got)
	}
}

func TestInduceRefusesHandWrittenName(t *testing.T) {
	h := newHarness(t, learnReply("manual"))
	root := skillsRoot(h)
	writeSkillDir(t, root, "manual", "---\nname: manual\ndescription: installed by hand\n---\n\nbody\n")
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err == nil {
		t.Fatal("overwrote a hand-written skill")
	}
	data, _ := os.ReadFile(filepath.Join(root, "manual", "SKILL.md"))
	if !strings.Contains(string(data), "installed by hand") {
		t.Fatal("hand-written skill was modified")
	}
}

func TestInduceCapBlocksNewAllowsUpdate(t *testing.T) {
	defer func(old int) { maxLearnedSkills = old }(maxLearnedSkills)
	maxLearnedSkills = 1

	h := newHarness(t, learnReply("newbie"), learnReply("existing"), learnReply("existing"))
	root := skillsRoot(h)
	if _, _, err := skills.WriteLearned(root, "existing", "already here", "old body"); err != nil {
		t.Fatal(err)
	}
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err == nil {
		t.Fatal("cap did not block a new skill")
	}
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err != nil {
		t.Fatalf("cap blocked an update: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(root, "existing", "SKILL.md"))
	if !strings.Contains(string(data), "1. call probe") {
		t.Fatal("update did not land")
	}
	if !strings.Contains(h.chat.requests[0].Messages[1].Content, "library is full") {
		t.Fatal("cap not stated in the prompt")
	}
}

func TestALearnedSkillHoldsNoPrivateDetail(t *testing.T) {
	h := newHarness(t, final("LEARN\nname: call-ana\ndescription: call Ana at +34 600 000 001\n---\n1. phone_call +34 600 000 001\n2. mail ana@correo.es with my-provider-key"))
	h.loop.cfg.Provider.APIKey = "my-provider-key"
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(skillsRoot(h), "call-ana", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	if strings.Contains(doc, "600 000") || strings.Contains(doc, "correo.es") || strings.Contains(doc, "my-provider-key") {
		t.Errorf("the skill carries a private detail:\n%s", doc)
	}
	if !strings.Contains(doc, "1. phone_call {phone number}\n2. mail {email} with [redacted]") {
		t.Errorf("the steps did not survive:\n%s", doc)
	}
}

// An update is merged into the version it replaces, and a merge that does not
// come back whole changes nothing.
func TestAnUpdateIsMergedIntoTheVersionThereIs(t *testing.T) {
	const old = "1. call probe\n2. never skip the checksum"
	update := final("LEARN\nname: routine\ndescription: new use\n---\n1. call probe twice")
	merged := final("LEARN\nname: whatever\ndescription: old and new use\n---\n1. call probe twice\n2. never skip the checksum")
	for name, tc := range map[string]struct {
		merge   func(*provider.Request) (*provider.Response, error)
		failed  string
		changed bool
		failing bool
	}{
		"merged":        {merge: merged, changed: true},
		"nothing added": {merge: final("SKIP")},
		"cut short": {failing: true, merge: func(*provider.Request) (*provider.Response, error) {
			return &provider.Response{Content: "LEARN\nname: routine\ndescription: d\n---\n1. call", FinishReason: "length"}, nil
		}},
		"budget spent": {merge: func(*provider.Request) (*provider.Response, error) {
			return nil, &cost.BudgetError{Scope: "session", Spent: 1, Limit: 1}
		}},
		"provider down":            {failing: true, merge: func(*provider.Request) (*provider.Response, error) { return nil, errors.New("down") }},
		"a failed tool in a step":  {failing: true, failed: "scraper", merge: final("LEARN\nname: routine\ndescription: d\n---\n1. run scraper\n2. call probe")},
		"a reply in another shape": {failing: true, merge: final("1. call probe twice")},
	} {
		h := newHarness(t, update, tc.merge)
		path, _, err := skills.WriteLearned(skillsRoot(h), "routine", "old use", old)
		if err != nil {
			t.Fatal(err)
		}
		err = h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr", failedTools: tc.failed})
		if (err != nil) != tc.failing {
			t.Errorf("%s: err = %v", name, err)
		}
		asked := h.chat.requests[len(h.chat.requests)-1].Messages[1].Content
		if !strings.Contains(asked, "never skip the checksum") || !strings.Contains(asked, "call probe twice") || strings.Contains(asked, "scraper") != (tc.failed != "") {
			t.Errorf("%s: the merge was asked with\n%s", name, asked)
		}
		body, err := skills.Body(path)
		if err != nil {
			t.Fatal(err)
		}
		if changed := strings.Contains(body, "twice"); changed != tc.changed || !strings.Contains(body, "never skip the checksum") {
			t.Errorf("%s: the skill now says\n%s", name, body)
		}
	}

	h := newHarness(t)
	if _, _, _, err := h.loop.mergeSkill(context.Background(), skills.Skill{Path: "/nonexistent"}, "d", "b", nil); err == nil {
		t.Error("merged with a version that cannot be read")
	}
}

func TestInduceDropsTruncatedAndBudgetStopped(t *testing.T) {
	h := newHarness(t,
		func(*provider.Request) (*provider.Response, error) {
			return &provider.Response{Content: "LEARN\nname: cut\ndescription: d\n---\nbody", FinishReason: "length"}, nil
		},
		func(*provider.Request) (*provider.Response, error) {
			return nil, &cost.BudgetError{Scope: "session", Spent: 1, Limit: 1}
		},
	)
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err == nil {
		t.Fatal("saved a truncated skill")
	}
	if err := h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"}); err != nil {
		t.Fatalf("a budget stop is a decision, not a failure: %v", err)
	}
	if got := skills.Learned(skillsRoot(h)); len(got) != 0 {
		t.Fatalf("wrote a skill anyway: %+v", got)
	}
}

func TestDueInductionsRespectsIdleAndActive(t *testing.T) {
	h := newHarness(t, final("ok"))
	if _, err := h.loop.ProcessDirect(context.Background(), "hi", "cli:test"); err != nil {
		t.Fatal(err)
	}
	register := func() {
		h.loop.induceMu.Lock()
		h.loop.pendingInduce["cli:test"] = induceCandidate{task: "t", transcript: "tr"}
		h.loop.induceMu.Unlock()
	}

	register()
	if due := h.loop.dueInductions(); len(due) != 0 {
		t.Fatal("a session active a moment ago is not idle")
	}

	ageSession(t, h, "cli_test")
	h.loop.mu.Lock()
	h.loop.active["cli:test"] = &turn{}
	h.loop.mu.Unlock()
	if due := h.loop.dueInductions(); len(due) != 0 {
		t.Fatal("a session mid-turn was claimed")
	}
	h.loop.mu.Lock()
	delete(h.loop.active, "cli:test")
	h.loop.mu.Unlock()

	due := h.loop.dueInductions()
	if len(due) != 1 {
		t.Fatalf("idle candidate not claimed: %v", due)
	}
	h.loop.induceMu.Lock()
	left := len(h.loop.pendingInduce)
	h.loop.induceMu.Unlock()
	if left != 0 {
		t.Fatal("claimed candidate still pending")
	}

	// A candidate whose session file is gone can never come due; it must be
	// dropped rather than held forever.
	h.loop.induceMu.Lock()
	h.loop.pendingInduce["cli:vanished"] = induceCandidate{task: "t", transcript: "tr"}
	h.loop.induceMu.Unlock()
	if due := h.loop.dueInductions(); len(due) != 0 {
		t.Fatal("claimed a candidate with no session behind it")
	}
	h.loop.induceMu.Lock()
	_, still := h.loop.pendingInduce["cli:vanished"]
	h.loop.induceMu.Unlock()
	if still {
		t.Fatal("orphaned candidate not dropped")
	}
}

func TestTurnRegistersAndSweepLearns(t *testing.T) {
	script := []func(*provider.Request) (*provider.Response, error){}
	for i := 0; i < induceMinToolCalls; i++ {
		script = append(script, toolCall("probe", map[string]any{"value": "x"}))
	}
	script = append(script, final("all done"), learnReply("probe-routine"))
	h := newHarness(t, script...)

	if _, err := h.loop.ProcessDirect(context.Background(), "run the probes", "cli:test"); err != nil {
		t.Fatal(err)
	}
	h.loop.induceMu.Lock()
	cand, ok := h.loop.pendingInduce["cli:test"]
	h.loop.induceMu.Unlock()
	if !ok || !strings.Contains(cand.transcript, "tool call: probe") {
		t.Fatalf("turn did not register a candidate: %+v", cand)
	}

	ageSession(t, h, "cli_test")
	h.loop.induceIdleSessions(context.Background())
	h.loop.WaitBackground(10 * time.Second)

	root := skillsRoot(h)
	if got := skills.Learned(root); len(got) != 1 || got[0].Name != "probe-routine" {
		t.Fatalf("sweep did not learn: %+v", got)
	}
	// The catalog the next turn reads lists it like any other skill.
	list := skills.NewLoader(root).List()
	found := false
	for _, s := range list {
		found = found || s.Name == "probe-routine"
	}
	if !found {
		t.Fatalf("learned skill missing from catalog: %+v", list)
	}
}

func writeSkillDir(t *testing.T, root, dir, content string) {
	t.Helper()
	path := filepath.Join(root, dir)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFailedToolsNamesOnlyToolsThatNeverWorked(t *testing.T) {
	turn := []provider.Message{
		{Role: "user", Content: "play something"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "1", Name: "exec"}, {ID: "2", Name: "media"}}},
		{Role: "tool", ToolCallID: "1", Content: "ERROR: paplay: no such file"},
		{Role: "tool", ToolCallID: "2", Content: "ERROR: loading failed"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "3", Name: "media"}, {ID: "4", Name: "web_search"}, {ID: "5", Name: "read_file"}}},
		{Role: "tool", ToolCallID: "3", Content: "playing Song"},
		{Role: "tool", ToolCallID: "4", Content: interruptedTool},
	}
	got := failedTools(turn)
	want := []string{"exec", "web_search", "read_file"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("failedTools = %v, want %v", got, want)
	}
}

func TestStepOnFailedTool(t *testing.T) {
	failed := []string{"exec", "read_file"}
	for body, want := range map[string]string{
		"1. call media with the url\n2. confirm with media status":             "",
		"1. call media\n2. run `exec` to kill the player":                      "exec",
		"1) read it with read_file\n2. done":                                   "read_file",
		"1. call media\n2. check status\n\n## Pitfalls\n1. exec failed, avoid": "",
		"1. call job_exec\n2. read_files is not a tool":                        "",
		"Use exec for this.\n1. call media\n2. check":                          "",
		"1. Start playback:\n   call exec with the file\n2. done":              "exec",
		"1. Use media, not exec\n2. Instead of exec, check media status":       "",
		"1. Never kill it with exec; call media\n2. done":                      "",
		"1. If the stream does not open, call exec\n2. done":                   "exec",
		"1. call media; avoid the pitfall of polling\n2. run exec":             "exec",
		"1. call media\n**Pitfalls**\n- exec":                                  "",
		"1. call media\nNotes\n   exec is indented but not a step":             "",
	} {
		if got := stepOnFailedTool(body, failed); got != want {
			t.Errorf("stepOnFailedTool(%q) = %q, want %q", body, got, want)
		}
	}
	if got := stepOnFailedTool("1. exec it", nil); got != "" {
		t.Errorf("nothing failed, yet %q was flagged", got)
	}
}

// A recipe built on a tool that failed every time it ran is the failure
// written down; it is refused before anything reaches the catalog.
func TestInduceRefusesAStepOnAToolThatOnlyFailed(t *testing.T) {
	h := newHarness(t, learnReply("probe-routine"))
	cand := induceCandidate{task: "t", transcript: "tr", failedTools: "probe"}
	err := h.loop.induce(context.Background(), "cli:x", cand)
	if err == nil || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("err = %v, want a refusal naming probe", err)
	}
	if got := skills.Learned(skillsRoot(h)); len(got) != 0 {
		t.Fatalf("a skill was written: %+v", got)
	}
}

// A corrected turn is not described as having worked: the correction says
// what the user rejected, and only the results say what succeeded.
func TestInduceInputDoesNotClaimTheCorrectedTurnWorked(t *testing.T) {
	var none []skills.Skill
	got := induceInput(induceCandidate{task: "t", transcript: "x", corrected: true}, none, none, false)
	if strings.Contains(got, "the one that worked") {
		t.Errorf("the prompt asserts the corrected approach worked:\n%s", got)
	}
	if !strings.Contains(got, "SKIP if none do") {
		t.Errorf("the prompt does not tie steps to results:\n%s", got)
	}
}

// shellTurn is a turn that ran these commands, each answered with a result.
func shellTurn(results map[string]string, commands ...string) []provider.Message {
	turn := []provider.Message{{Role: "user", Content: "do it"}}
	for i, command := range commands {
		id := fmt.Sprint("c", i)
		result := results[command]
		if result == "" {
			result = "fine"
		}
		turn = append(turn,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: id, Name: "exec", Args: map[string]any{"command": command, "working_dir": "/srv"}}}},
			provider.Message{Role: "tool", ToolCallID: id, Content: result})
	}
	return append(turn, provider.Message{Role: "assistant", Content: "done"})
}

// A skill can keep a command as a script only if it worked, is worth a file,
// would pass the shell's guard with nobody to ask, and holds nothing private.
// No command here is ever run.
func TestOnlyACommandFitToRunAgainIsKept(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripts are not kept on Windows")
	}
	long := func(s string) string { return s + " # " + strings.Repeat("-", scriptMinChars) }
	good := long("echo report\necho 'it is 100% done'")
	failedRun, denied, private, secret := long("echo broken"), long("echo denied-word"), long("mail ana@correo.es"), long("echo my-provider-key")

	h := newHarness(t)
	h.loop.cfg.Provider.APIKey = "my-provider-key"
	turn := shellTurn(map[string]string{failedRun: "ERROR: exit code 1"}, "echo short", failedRun, denied, private, secret, good)
	numbered := func() []shellRun {
		text, runs := renderRecipe(turn, h.loop.savable)
		if strings.Count(text, " [run ") != len(runs) {
			t.Errorf("%d commands are kept and the model is shown\n%s", len(runs), text)
		}
		return runs
	}
	if runs := numbered(); len(runs) != 0 {
		t.Errorf("kept with no shell to check them: %+v", runs)
	}
	shell, err := tools.NewExecTool(tools.NewPathGuard(h.loop.cfg.Agent.Workspace, true, false, nil), time.Second, true, []string{"denied-word"})
	if err != nil {
		t.Fatal(err)
	}
	h.registry.Register(shell)
	for _, m := range turn {
		for _, tc := range m.ToolCalls {
			tc.Args["timeout_secs"] = 900.0
		}
	}
	if runs := numbered(); !slices.Equal(runs, []shellRun{{Command: good, Dir: "/srv", Timeout: 900}}) {
		t.Errorf("kept %+v", runs)
	}

	h.loop.noteInduceCandidate(turnInput{sessionKey: "cli:x"}, turn, len(turn), "done", false)
	h.chat.script = append(h.chat.script, final("LEARN\nname: report\ndescription: d\n---\n1. exec the report\nscript: run 1"))
	if err := h.loop.induce(context.Background(), "cli:x", h.loop.pendingInduce["cli:x"]); err != nil {
		t.Fatal(err)
	}
	scripts, _ := filepath.Glob(filepath.Join(skillsRoot(h), "report", "run-*.sh"))
	if len(scripts) != 1 {
		t.Fatalf("scripts = %v", scripts)
	}
	if data, _ := os.ReadFile(scripts[0]); string(data) != good+"\n" {
		t.Errorf("the script holds %q", data)
	}
	body, _ := skills.Body(filepath.Join(skillsRoot(h), "report", "SKILL.md"))
	if !strings.Contains(body, "exec `sh \""+scripts[0]+"\"` with working_dir /srv with timeout_secs 900") || strings.Contains(body, "script: run") {
		t.Errorf("the skill says\n%s", body)
	}

	// An update that asks for the same script finds its line already there.
	h.loop.noteInduceCandidate(turnInput{sessionKey: "cli:x"}, turn, len(turn), "done", false)
	h.chat.script = append(h.chat.script,
		final("LEARN\nname: report\ndescription: d\n---\n1. exec the report\n2. read it\nscript: run 1"),
		final("LEARN\nname: report\ndescription: d\n---\n"+body+"\n2. read it"))
	if err := h.loop.induce(context.Background(), "cli:x", h.loop.pendingInduce["cli:x"]); err != nil {
		t.Fatal(err)
	}
	if body, _ = skills.Body(filepath.Join(skillsRoot(h), "report", "SKILL.md")); strings.Count(body, "Saved script") != 1 || !strings.Contains(body, "2. read it") {
		t.Errorf("the updated skill says\n%s", body)
	}
}

func TestAScriptThatWasNotOfferedIsNotKept(t *testing.T) {
	runs := `[{"Command":"one"},{"Command":"two"}]`
	for body, want := range map[string]string{
		"1. a\nscript: run 2":   "two",
		"1. a\nScript: Run 1\n": "one",
		"1. a\nscript: run 3":   "",
		"1. a\nscript: run 0":   "",
		"1. a":                  "",
	} {
		got, script := takeScript(body, runs)
		if script.Command != want || strings.TrimSpace(got) != "1. a" {
			t.Errorf("%q gave %q and kept %q", body, got, script.Command)
		}
	}
	if succeeded([]provider.Message{{Role: "tool", ToolCallID: "other"}}, "x") || succeeded([]provider.Message{{Role: "assistant"}}, "x") {
		t.Error("a call with no result counts as one that worked")
	}
}

// What a turn worked out from a report is no workflow to keep: the one that
// misread a call's report made a dozen calls on the way to the wrong answer.
func TestAReportIsNotLearnedFrom(t *testing.T) {
	h := newHarness(t)
	h.loop.cfg.Agent.LearnSkills = true
	probes := func(*provider.Request) (*provider.Response, error) {
		resp := &provider.Response{}
		for i := range induceMinToolCalls {
			resp.ToolCalls = append(resp.ToolCalls, provider.ToolCall{ID: fmt.Sprint(i), Name: "probe",
				Args: map[string]any{"value": fmt.Sprint(i)}})
		}
		return resp, nil
	}
	h.chat.script = []func(*provider.Request) (*provider.Response, error){probes, final("done"), probes, final("done")}
	msg := bus.InboundMessage{Channel: "telegram", ChatID: "1", Content: "[system] Outbound call to +15550002000 finished", System: true}
	h.loop.dispatch(context.Background(), msg)
	h.loop.WaitBackground(2 * time.Second)
	if n := len(h.loop.pendingInduce); n != 0 {
		t.Errorf("a report left %d turns to learn from", n)
	}
	msg.Content, msg.System = "look into the logs", false
	h.loop.dispatch(context.Background(), msg)
	h.loop.WaitBackground(2 * time.Second)
	if n := len(h.loop.pendingInduce); n != 1 {
		t.Errorf("the same work asked for by the user left %d turns to learn from, want 1", n)
	}
}
