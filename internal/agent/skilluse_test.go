package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
	"github.com/cyqlelabs/factor/internal/trace"
)

const learnedSkill = "---\nname: play-radio\ndescription: play a radio station\nlearned: true\n---\n\n1. call media\n2. check status\n"

func learnedSkillHarness(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t)
	writeSkillDir(t, skillsRoot(h), "play-radio", learnedSkill)
	return h, filepath.Join(skillsRoot(h), "play-radio", "SKILL.md")
}

func catalogHas(h *harness, name string) bool {
	for _, s := range skills.NewLoader(skillsRoot(h)).List() {
		if s.Name == name {
			return true
		}
	}
	return false
}

// A turn that reads a learned skill and ends well is recorded on the trace
// and leaves the skill with a clean record.
func TestATurnThatReadsALearnedSkillIsTracedAndJudged(t *testing.T) {
	h, path := learnedSkillHarness(t)
	h.registry.Register(tools.NewFSTools(tools.NewPathGuard(h.loop.cfg.Agent.Workspace, true, false, nil))...)
	h.chat.script = append(h.chat.script, toolCall("read_file", map[string]any{"path": path}), final("playing"))
	dir := t.TempDir()
	rec := trace.NewRecorder(dir, trace.Config{Enabled: true, KeepDays: 14}, nil)
	t.Cleanup(func() { _ = rec.Close() })
	h.loop.WithTracer(rec)

	if _, err := h.loop.ProcessDirect(context.Background(), "put the radio on", "cli:x"); err != nil {
		t.Fatal(err)
	}
	recs, err := trace.Since(dir, time.Now().Add(-time.Minute))
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %v, %v", recs, err)
	}
	if recs[0].Count(trace.EventSkillRead) != 1 {
		t.Errorf("the read was not traced: %+v", recs[0].Events)
	}
	uses := loadSkillUses()
	if u, ok := uses["play-radio"]; !ok || u.Bad != 0 || u.Hash == "" {
		t.Errorf("uses = %+v", uses)
	}
}

// Two corrected uses in a row take a learned skill out of the catalog and
// leave the file, with the reason, where it was.
func TestTwoCorrectedUsesQuarantineALearnedSkill(t *testing.T) {
	h, path := learnedSkillHarness(t)
	_, hash, ok := skills.LearnedFile(skillsRoot(h), path)
	if !ok {
		t.Fatal("the fixture is not a learned skill")
	}
	read := map[string]skillRead{"play-radio": {hash: hash, steeredAt: 0}}

	h.loop.judgeSkillUses(read, 1, "ok")
	if !catalogHas(h, "play-radio") {
		t.Fatal("one corrected use quarantined the skill")
	}
	h.loop.judgeSkillUses(read, 1, "ok")
	if catalogHas(h, "play-radio") {
		t.Fatal("two corrected uses in a row left the skill in the catalog")
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "quarantined: corrected in 2 uses in a row") {
		t.Fatalf("the file does not say why it left the catalog: %s %v", data, err)
	}
	if _, ok := loadSkillUses()["play-radio"]; ok {
		t.Error("a quarantined skill kept its record")
	}
}

// A turn that ended without an answer says nothing about the skill; one that
// ended well clears its record, even if the user corrected it before the
// skill was read, since that correction was about something else.
func TestOnlyACorrectionAfterTheReadCounts(t *testing.T) {
	h, path := learnedSkillHarness(t)
	_, hash, _ := skills.LearnedFile(skillsRoot(h), path)
	read := map[string]skillRead{"play-radio": {hash: hash, steeredAt: 0}}
	bad := func() int { return loadSkillUses()["play-radio"].Bad }

	h.loop.judgeSkillUses(read, 1, "ok")
	h.loop.judgeSkillUses(read, 0, "interrupted")
	if bad() != 1 {
		t.Fatalf("bad = %d after a correction and an interrupted turn, want 1", bad())
	}
	h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: hash, steeredAt: 1}}, 1, "ok")
	if bad() != 0 {
		t.Fatalf("bad = %d after a use corrected only before the read, want 0", bad())
	}
	h.loop.judgeSkillUses(read, 1, "ok")
	if !catalogHas(h, "play-radio") {
		t.Fatal("two corrections with a good use between them quarantined the skill")
	}
}

// A rewritten skill is a new skill: what the old version did is not held
// against it.
func TestANewVersionStartsClean(t *testing.T) {
	h, _ := learnedSkillHarness(t)
	h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: "old"}}, 1, "ok")
	h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: "new"}}, 1, "ok")
	if !catalogHas(h, "play-radio") {
		t.Fatal("a correction of the old version was held against the new one")
	}
}

// A skill somebody wrote is never quarantined, however its uses went.
func TestAHandWrittenSkillIsNeverQuarantined(t *testing.T) {
	h := newHarness(t)
	writeSkillDir(t, skillsRoot(h), "mine", "---\nname: mine\ndescription: by hand\n---\n\nbody\n")
	read := map[string]skillRead{"mine": {hash: "h"}}
	h.loop.judgeSkillUses(read, 1, "ok")
	h.loop.judgeSkillUses(read, 1, "ok")
	if !catalogHas(h, "mine") {
		t.Fatal("a hand-written skill left the catalog")
	}
}

func TestNoteSkillReadsSkipsWhatIsNotALearnedSkillRead(t *testing.T) {
	h, path := learnedSkillHarness(t)
	other := filepath.Join(h.loop.cfg.Agent.Workspace, "USER.md")
	reads := map[string]skillRead{}
	calls := []provider.ToolCall{
		{Name: "read_file", Args: map[string]any{"path": path}},
		{Name: "read_file", Args: map[string]any{"path": path}},
		{Name: "read_file", Args: map[string]any{"path": other}},
		{Name: "exec", Args: map[string]any{"path": path}},
		{Name: "read_file", Args: map[string]any{}},
	}
	outcomes := []toolOutcome{{content: "ERROR: denied"}, {content: "body"}, {content: "body"}, {content: "body"}, {content: "body"}}
	h.loop.noteSkillReads(nil, reads, calls, outcomes, 3)
	if len(reads) != 1 || reads["play-radio"].steeredAt != 3 {
		t.Errorf("reads = %+v", reads)
	}
	// What comes after it says how it went.
	h.loop.noteSkillReads(nil, reads, calls[2:4], []toolOutcome{{content: "body"}, {content: "ERROR: exit 1"}}, 3)
	if r := reads["play-radio"]; r.worked != 1 || r.failed != 1 {
		t.Errorf("the calls after the read: %+v", r)
	}
	// A relative path resolves against the workspace, as read_file does.
	rel := map[string]skillRead{}
	h.loop.noteSkillReads(nil, rel, []provider.ToolCall{{Name: "read_file", Args: map[string]any{"path": "skills/play-radio/SKILL.md"}}},
		[]toolOutcome{{content: "body"}}, 0)
	if _, ok := rel["play-radio"]; !ok {
		t.Errorf("a relative path was not recognised: %+v", rel)
	}
}

func TestAnUnreadableUseRecordStartsOver(t *testing.T) {
	newHarness(t)
	if err := os.WriteFile(skillUsePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadSkillUses(); len(got) != 0 {
		t.Errorf("uses = %+v", got)
	}
}

// A skill corrected under one version and replaced before the second
// correction landed is not quarantined for its predecessor.
func TestARewrittenSkillIsNotQuarantinedForItsPredecessor(t *testing.T) {
	h, path := learnedSkillHarness(t)
	_, old, _ := skills.LearnedFile(skillsRoot(h), path)
	read := map[string]skillRead{"play-radio": {hash: old}}
	h.loop.judgeSkillUses(read, 1, "ok")
	if _, _, err := skills.WriteLearned(skillsRoot(h), "play-radio", "play a radio station", "1. call media\n2. say what is on"); err != nil {
		t.Fatal(err)
	}
	h.loop.judgeSkillUses(read, 1, "ok")
	if !catalogHas(h, "play-radio") {
		t.Fatal("the new version was quarantined for the old one's corrections")
	}
}

// A workspace configured as a relative path still recognises its skills.
func TestSkillReadsUnderARelativeWorkspace(t *testing.T) {
	h, _ := learnedSkillHarness(t)
	ws := h.loop.cfg.Agent.Workspace
	t.Chdir(filepath.Dir(ws))
	h.loop.cfg.Agent.Workspace = filepath.Base(ws)
	reads := map[string]skillRead{}
	h.loop.noteSkillReads(nil, reads, []provider.ToolCall{{Name: "read_file", Args: map[string]any{"path": "skills/play-radio/SKILL.md"}}},
		[]toolOutcome{{content: "body"}}, 0)
	if _, ok := reads["play-radio"]; !ok {
		t.Errorf("a relative workspace hid the read: %+v", reads)
	}
}

// A quarantine that could not be written keeps the record, so the next
// corrected use tries again rather than starting the count over.
func TestAFailedQuarantineKeepsTheRecord(t *testing.T) {
	h, path := learnedSkillHarness(t)
	_, hash, _ := skills.LearnedFile(skillsRoot(h), path)
	read := map[string]skillRead{"play-radio": {hash: hash}}
	h.loop.judgeSkillUses(read, 1, "ok")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	h.loop.judgeSkillUses(read, 1, "ok")
	if got := loadSkillUses()["play-radio"].Bad; got != 2 {
		t.Errorf("bad = %d after a failed quarantine, want 2", got)
	}
}

// A new version is on probation: a good use proves it, and a corrected one puts
// back the version it replaced.
func TestANewVersionIsProvenOrPutBack(t *testing.T) {
	h, path := learnedSkillHarness(t)
	root := skillsRoot(h)
	calls := func(worked, failed, steered int) {
		t.Helper()
		_, hash, ok := skills.LearnedFile(root, path)
		if !ok {
			t.Fatal("not a learned skill")
		}
		h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: hash, worked: worked, failed: failed}}, steered, "ok")
	}
	judge := func(steered int) { t.Helper(); calls(2, 1, steered) }
	unproven := func() bool { return skills.NewLoader(root).List()[0].Unproven }
	update := func(body string) {
		t.Helper()
		if _, _, err := skills.WriteLearned(root, "play-radio", "play the radio", body); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(path)

	update("1. a worse way")
	if !unproven() {
		t.Error("an update starts out proven")
	}
	update("1. another worse way")
	judge(1)
	if now, _ := os.ReadFile(path); string(now) != string(before) {
		t.Errorf("the version that had worked is not back:\n%s", now)
	}
	if u, ok := loadSkillUses()["play-radio"]; ok {
		t.Errorf("the restored version inherited %+v", u)
	}

	update("1. a better way")
	calls(0, 0, 0) // only read it
	calls(1, 3, 0) // and said it could not be done
	if !unproven() {
		t.Error("a use in which its steps failed proved it")
	}
	judge(0)
	if body, _ := skills.Body(path); unproven() || body != "1. a better way" {
		t.Errorf("a good use left unproven=%v, body %q", unproven(), body)
	}
	judge(1) // a proven version answers to the ordinary rule
	if body, _ := skills.Body(path); body != "1. a better way" || loadSkillUses()["play-radio"].Bad != 1 {
		t.Errorf("body %q, uses %+v", body, loadSkillUses())
	}
}

func TestALastGoodVersionThatCannotBeReadIsNoRestore(t *testing.T) {
	h, path := learnedSkillHarness(t)
	root := skillsRoot(h)
	if _, _, err := skills.WriteLearned(root, "play-radio", "d", "1. new"); err != nil {
		t.Fatal(err)
	}
	kept, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*last-good*"))
	if len(kept) != 1 {
		t.Fatalf("kept = %v", kept)
	}
	if err := os.Remove(kept[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(kept[0], 0o755); err != nil {
		t.Fatal(err)
	}
	_, hash, _ := skills.LearnedFile(root, path)
	h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: hash}}, 1, "ok")
	if body, _ := skills.Body(path); body != "1. new" || loadSkillUses()["play-radio"].Bad != 1 {
		t.Errorf("body %q, uses %+v", body, loadSkillUses())
	}
}

// A full library used to learn nothing more, however long its skills had gone
// unread.
func TestAFullLibraryMakesRoomWithWhatNobodyReads(t *testing.T) {
	defer func(old int) { maxLearnedSkills = old }(maxLearnedSkills)
	maxLearnedSkills = 3
	day := 24 * time.Hour
	library := func(t *testing.T, since time.Duration, replies ...func(*provider.Request) (*provider.Response, error)) *harness {
		t.Helper()
		h := newHarness(t, replies...)
		uses := map[string]skillUse{}
		if since > 0 {
			uses[sinceKey] = skillUse{Last: time.Now().Add(-since)}
		}
		// Written a year ago, and read since or not.
		for name, read := range map[string]time.Duration{"weekly": 5 * day, "old": 90 * day, "older": 200 * day} {
			path, _, err := skills.WriteLearned(skillsRoot(h), name, "does "+name, "1. do it")
			if err != nil {
				t.Fatal(err)
			}
			written := time.Now().Add(-365 * day)
			if err := os.Chtimes(path, written, written); err != nil {
				t.Fatal(err)
			}
			uses[name] = skillUse{Last: time.Now().Add(-read)}
		}
		saveSkillUses(uses)
		return h
	}
	induce := func(h *harness) error {
		return h.loop.induce(context.Background(), "cli:x", induceCandidate{task: "t", transcript: "tr"})
	}

	h := library(t, 300*day, learnReply("newbie"), learnReply("weekly"), learnReply("weekly"), learnReply("another"), learnReply("one-too-many"))
	if err := induce(h); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.chat.requests[0].Messages[1].Content, "library is full") {
		t.Error("the model was told that there is no room")
	}
	if !catalogHas(h, "newbie") || catalogHas(h, "older") || !catalogHas(h, "old") || !catalogHas(h, "weekly") {
		t.Error("the new skill did not take the place of the one unread the longest")
	}
	doc, err := os.ReadFile(filepath.Join(skillsRoot(h), "older", "SKILL.md"))
	if want := "quarantined: not read since " + time.Now().Add(-200*day).Format("2006-01-02"); err != nil || !strings.Contains(string(doc), want) || !strings.Contains(string(doc), "1. do it") {
		t.Errorf("the retired skill does not say %q: %s (%v)", want, doc, err)
	}
	if err := induce(h); err != nil || !catalogHas(h, "old") { // an update takes nobody's place
		t.Errorf("after an update: %v", err)
	}
	if err := induce(h); err != nil || catalogHas(h, "old") {
		t.Errorf("a second new skill: %v", err)
	}
	if err := induce(h); err == nil || catalogHas(h, "one-too-many") {
		t.Errorf("a skill in use gave up its place (%v)", err)
	}

	// Uses were not dated until now, so nobody can tell what goes unread.
	h = library(t, 0, learnReply("newbie"))
	if err := induce(h); err == nil || !catalogHas(h, "older") {
		t.Errorf("a skill was retired on a record that had only begun (%v)", err)
	}
	if loadSkillUses()[sinceKey].Last.IsZero() {
		t.Error("the record does not say since when it holds dates")
	}
}

func TestReadingASkillIsDatedHoweverTheTurnEnds(t *testing.T) {
	h, path := learnedSkillHarness(t)
	_, hash, _ := skills.LearnedFile(skillsRoot(h), path)
	h.loop.judgeSkillUses(map[string]skillRead{"play-radio": {hash: hash}}, 0, "interrupted")
	if u := loadSkillUses()["play-radio"]; time.Since(u.Last) > time.Minute || u.Bad != 0 {
		t.Errorf("use = %+v", u)
	}
}
