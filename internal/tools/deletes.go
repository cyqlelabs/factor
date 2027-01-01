package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/cyqlelabs/factor/internal/config"
)

// Deletions are judged by what they remove, on top of the deny-list, which
// judges how they are spelled. That list refuses `rm -rf`, and a model asked to
// clean a disk took the f off and ran it again: it deleted a browser a
// scheduled report needed and half of the engine that serves Factor's memory,
// both of which it had taken for cache.
//
// Some things are never deleted. The rest, outside the workspace, waits until
// the user has been told what would go and has said yes to it.

type deleteGuard struct {
	workspace string
	// What is agreed to is a path, or the whole command where its paths cannot
	// be told.
	*Agreements
}

func newDeleteGuard(workspace string, agreements *Agreements) *deleteGuard {
	return &deleteGuard{workspace: workspace, Agreements: agreements}
}

// check reports why a command may not delete what it deletes, or nil where it
// may or deletes nothing. dir is where the command runs.
func (g *deleteGuard) check(ctx context.Context, command, dir string) error {
	d := deletedBy(command, dir)
	if d == nil {
		return nil
	}
	for _, target := range d.targets {
		if why := g.untouchable(target); why != "" {
			return fmt.Errorf("blocked, and nothing was deleted: %s %s. Leave it out, and do not delete it another way", target, why)
		}
	}
	targets := slices.DeleteFunc(d.targets, func(target string) bool { return g.harmless(target) || named(ctx, target) })
	if d.unclear || slices.ContainsFunc(d.swept, func(folder string) bool { return !g.harmless(folder) }) {
		targets = []string{command}
	}
	if targets = g.Waiting(ctx, targets...); len(targets) == 0 {
		return nil
	}
	if !CanAsk(ctx) {
		return fmt.Errorf("blocked, and nothing was deleted: it cannot be undone, and nobody can be asked from here. " +
			"In a conversation, delete with exec rather than in a job. Otherwise leave it, and say in your report " +
			"what could be deleted. Do not delete it another way")
	}
	return fmt.Errorf("nothing was deleted yet: it cannot be undone, so the user has to agree to it first: %s. "+
		"Before you ask, look for what still uses each one, such as a script, a skill or a scheduled task that names it, "+
		"and leave out what is used and what you cannot account for: a folder named cache can hold what a program runs on. "+
		"Put all that should go into one command. Then say in your reply what would go and what it is, ask, and end your turn there. Once they agree, "+deleteAgain+". "+
		OnlyAYes+". Do not delete it another way in the meantime", strings.Join(targets, ", "))
}

// named reports whether the user's own last words name this very file, and not
// to say it should stay.
func named(ctx context.Context, path string) bool {
	if lastHeard(ctx).reply == refused {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() {
		return false
	}
	whole := `(?i)(^|[^\pL\pN])` + regexp.QuoteMeta(filepath.Base(path)) + `($|[^\pL\pN])`
	found, err := regexp.MatchString(whole, heardWords(ctx))
	return err == nil && found
}

// untouchable says why a path is never deleted, or nothing where it may be.
func (g *deleteGuard) untouchable(path string) string {
	if filepath.Dir(path) == path || filepath.Dir(filepath.Dir(path)) == filepath.Dir(path) {
		return "is a top-level folder of this machine"
	}
	if slices.ContainsFunc(systemFolders, func(dir string) bool { return within(path, dir) }) && !within(path, usersSystemFolder) {
		return "belongs to the system, whose package manager removes what is not needed"
	}
	if home, err := os.UserHomeDir(); err == nil && within(real(home), path) {
		return "is the user's home folder or holds it"
	}
	if home := real(config.Home()); within(home, path) || within(path, home) && !within(path, real(g.workspace)) {
		return "is part of what you run on"
	}
	if user := usedBy(path); user != "" {
		return "is in use: " + user + " is running from it or has it open"
	}
	return ""
}

// harmless reports whether a path is not worth asking about: a scratch file, or
// something the agent made in its workspace.
func (g *deleteGuard) harmless(path string) bool {
	if scratch := real(os.TempDir()); within(path, scratch) && path != scratch {
		return true
	}
	workspace := real(g.workspace)
	rel, err := filepath.Rel(workspace, path)
	if err != nil || !within(path, workspace) {
		return false
	}
	top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	switch top {
	// Its instructions, skills, conversations and schedule are the user's as
	// much as the agent's.
	case ".", "sessions", "skills", "cron", "instructions", "AGENT.md", "SOUL.md", "USER.md", "HEARTBEAT.md":
		return false
	}
	return true
}

// real is a folder with the links on the way to it followed, as resolve follows
// them: a Mac's scratch folder is behind one.
func real(dir string) string {
	if followed, err := filepath.EvalSymlinks(dir); err == nil {
		return followed
	}
	return filepath.Clean(dir)
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// deletion is what a command deletes: paths it names, folders it looks through
// for what to delete, and whether it does so in a way that names neither.
type deletion struct {
	targets []string
	swept   []string
	unclear bool
}

// placed is the paths an absolute name stands for, following links in the
// folders above each one but not the link itself, which is what gets deleted.
func placed(name string) []string {
	matches, err := filepath.Glob(name)
	if err != nil || len(matches) == 0 {
		matches = []string{name}
	}
	var paths []string
	for _, match := range matches {
		match = filepath.Clean(match)
		if parent, err := filepath.EvalSymlinks(filepath.Dir(match)); err == nil {
			match = filepath.Join(parent, filepath.Base(match))
		}
		paths = append(paths, match)
	}
	return paths
}
