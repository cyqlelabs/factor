package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/tools"
	"github.com/cyqlelabs/factor/internal/trace"
)

// A learned skill is written once, from one trajectory, and then read by
// every turn its description matches — long after the tools it names have
// changed under it. Three of eleven learned skills on one machine still
// drove playback through paplay a day after the media tool replaced it, and
// nothing ever looked at them again. So every use is judged: a turn the user
// corrected after reading the skill counts against it, a turn that ended
// well clears it, and a skill corrected in skillQuarantineAfter uses in a row
// leaves the catalog. The file stays, with the reason in its frontmatter.

// skillQuarantineAfter is how many uses in a row may be corrected before a
// learned skill is taken out of the catalog. One is chance; two in a row is
// the recipe.
const skillQuarantineAfter = 2

// skillRead is a learned skill a turn read: the version it read, how many
// corrections the turn had taken by then, and how the calls made after it went.
// Only what comes after the read is about the skill.
type skillRead struct {
	hash           string
	steeredAt      int
	worked, failed int
}

// skillUse is one learned skill's record in use: the version last judged and
// how many uses of it in a row were corrected. It lives on disk because two
// uses are rarely one process apart.
type skillUse struct {
	Hash string    `json:"hash"`
	Bad  int       `json:"bad"`
	Last time.Time `json:"last,omitzero"` // when a turn last read it, whatever the version
}

// sinceKey is the entry that says when uses began to be dated. No skill can
// have the name, and without it every skill learned before then would read as
// one that nobody ever used.
const sinceKey = ""

// skillIdleAfter is how long a learned skill goes unread before it may give up
// its place to a new one. What comes up once a month is worth keeping.
const skillIdleAfter = 45 * 24 * time.Hour

func skillUsePath() string { return filepath.Join(config.Home(), "skill-uses.json") }

func (l *Loop) skillsRoot() string { return filepath.Join(l.cfg.Agent.Workspace, "skills") }

// noteSkillReads records the learned skills a batch read. The first read in
// a turn is the one that counts.
func (l *Loop) noteSkillReads(tr *trace.Turn, reads map[string]skillRead, calls []provider.ToolCall, outcomes []toolOutcome, steered int) {
	guard := tools.NewPathGuard(l.cfg.Agent.Workspace, false, true, nil)
	// Resolved the way read_file resolves a path, relative to the workspace,
	// so both sides carry the same spelling whatever the config said.
	root, err := guard.Resolve("skills")
	if err != nil {
		return
	}
	failed := func(i int) bool {
		return strings.HasPrefix(outcomes[i].content, "ERROR: ") || outcomes[i].content == interruptedTool
	}
	for dir, read := range reads {
		for i := range calls {
			if failed(i) {
				read.failed++
			} else {
				read.worked++
			}
		}
		reads[dir] = read
	}
	for i, call := range calls {
		if call.Name != "read_file" || failed(i) {
			continue
		}
		path, err := guard.Resolve(tools.StringArg(call.Args, "path"))
		if err != nil {
			continue
		}
		dir, hash, ok := skills.LearnedFile(root, path)
		if _, seen := reads[dir]; !ok || seen {
			continue
		}
		reads[dir] = skillRead{hash: hash, steeredAt: steered}
		tr.Event(trace.EventSkillRead, dir+" "+hash)
	}
}

// judgeSkillUses settles what a finished turn says about the learned skills
// it read. A correction after the read counts against the skill; a turn that
// ended well clears it, and proves a version that was new if most of what it
// did then worked, since a turn can end well by saying it could not be done; an
// interrupted, failed or budget-stopped turn says nothing about the recipe and changes
// nothing. A new version corrected in its first use goes back to the one it
// replaced, since that one had worked. A changed file is a new
// skill and starts clean.
func (l *Loop) judgeSkillUses(reads map[string]skillRead, steered int, outcome string) {
	if len(reads) == 0 {
		return
	}
	l.skillUseMu.Lock()
	defer l.skillUseMu.Unlock()
	uses := loadSkillUses()
	now := time.Now()
	dated(uses, now)
	for dir, r := range reads {
		u := uses[dir]
		if u.Hash != r.hash {
			u = skillUse{Hash: r.hash}
		}
		u.Last = now
		uses[dir] = u
		switch {
		case steered > r.steeredAt:
			if l.revertSkill(dir, r.hash) {
				delete(uses, dir)
				continue
			}
			u.Bad++
		case outcome == "ok":
			u.Bad = 0
			if r.worked <= r.failed {
				break
			}
			if err := skills.Prove(l.skillsRoot(), dir, r.hash); err != nil && !errors.Is(err, skills.ErrSkillChanged) {
				slog.Warn("could not mark a learned skill as proven", "skill", dir, "error", err)
			}
		default:
			continue
		}
		if u.Bad < skillQuarantineAfter {
			uses[dir] = u
			continue
		}
		reason := fmt.Sprintf("corrected in %d uses in a row, %s", u.Bad, time.Now().Format("2006-01-02"))
		err := skills.Quarantine(l.skillsRoot(), dir, r.hash, reason)
		switch {
		case err == nil:
			slog.Warn("learned skill quarantined: it was corrected in every recent use",
				"skill", dir, "uses", u.Bad, "review", filepath.Join(l.skillsRoot(), dir, "SKILL.md"))
			l.noteWorkspaceChange("quarantined learned skill " + dir)
		case !errors.Is(err, skills.ErrSkillChanged):
			// Kept, so the next corrected use tries again.
			slog.Warn("could not quarantine a learned skill", "skill", dir, "error", err)
			uses[dir] = u
			continue
		}
		delete(uses, dir)
	}
	saveSkillUses(uses)
}

// dated makes sure the record says since when it holds dates.
func dated(uses map[string]skillUse, now time.Time) {
	if uses[sinceKey].Last.IsZero() {
		uses[sinceKey] = skillUse{Last: now}
	}
}

// idleSkill is the learned skill that has gone unread the longest, where that
// is long enough for it to give up its place. The library is capped, and a
// full one used to learn nothing more: forty recipes from the first months kept
// out everything that came after, read or not.
func (l *Loop) idleSkill(learned []skills.Skill) (idle skills.Skill, last time.Time, ok bool) {
	l.skillUseMu.Lock()
	defer l.skillUseMu.Unlock()
	uses := loadSkillUses()
	if uses[sinceKey].Last.IsZero() {
		dated(uses, time.Now())
		saveSkillUses(uses)
	}
	for _, s := range learned {
		used := uses[sinceKey].Last
		if at := uses[s.Name].Last; at.After(used) {
			used = at
		}
		info, err := os.Stat(s.Path)
		if err != nil {
			continue
		}
		if info.ModTime().After(used) { // learned, or refined, since
			used = info.ModTime()
		}
		if !ok || used.Before(last) {
			idle, last, ok = s, used, true
		}
	}
	return idle, last, ok && time.Since(last) > skillIdleAfter
}

// retireSkill takes an idle skill out of the catalog to make room. The file
// stays, as a quarantined one does, and deleting one line brings it back.
func (l *Loop) retireSkill(s skills.Skill, last time.Time) {
	_, hash, _ := skills.LearnedFile(l.skillsRoot(), s.Path)
	reason := fmt.Sprintf("not read since %s, and the library was full, %s", last.Format("2006-01-02"), time.Now().Format("2006-01-02"))
	if err := skills.Quarantine(l.skillsRoot(), s.Name, hash, reason); err != nil {
		slog.Warn("could not retire a learned skill nobody reads", "skill", s.Name, "error", err)
		return
	}
	slog.Info("learned skill retired to make room for a new one", "skill", s.Name, "last_read", last.Format("2006-01-02"), "review", s.Path)
	l.noteWorkspaceChange("retired learned skill " + s.Name)
}

// revertSkill brings back the version a new one replaced, if there is one.
func (l *Loop) revertSkill(dir, hash string) bool {
	switch err := skills.Revert(l.skillsRoot(), dir, hash); {
	case err == nil:
		slog.Warn("learned skill put back to its last good version: the new one was corrected in its first use", "skill", dir)
		l.noteWorkspaceChange("reverted learned skill " + dir)
		return true
	case !errors.Is(err, skills.ErrNothingToRevertTo) && !errors.Is(err, skills.ErrSkillChanged):
		slog.Warn("could not put a learned skill back to its last good version", "skill", dir, "error", err)
	}
	return false
}

func loadSkillUses() map[string]skillUse {
	uses := map[string]skillUse{}
	data, err := os.ReadFile(skillUsePath())
	if err != nil {
		return uses
	}
	if err := json.Unmarshal(data, &uses); err != nil {
		slog.Warn("ignoring an unreadable skill-use record", "path", skillUsePath(), "error", err)
		return map[string]skillUse{}
	}
	return uses
}

func saveSkillUses(uses map[string]skillUse) {
	data, _ := json.Marshal(uses)
	if err := os.MkdirAll(config.Home(), 0o755); err != nil {
		slog.Warn("recording learned-skill use", "error", err)
		return
	}
	if err := os.WriteFile(skillUsePath(), data, 0o600); err != nil {
		slog.Warn("recording learned-skill use", "error", err)
	}
}
