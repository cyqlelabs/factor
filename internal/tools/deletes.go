package tools

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
)

// Deletions are judged by what they remove, on top of the deny-list, which
// judges how they are spelled. That list refuses `rm -rf`, and a model asked to
// clean a disk took the f off and ran it again: it deleted a browser a
// scheduled report needed and half of the engine that serves Factor's memory,
// both of which it had taken for cache.
//
// Some things are never deleted. The rest, outside the workspace, waits until
// the user has been told what would go and has said something since.

// deleteWords find a command that deletes files. What each one deletes is
// read from its arguments where they can be, and asked about where they cannot.
var (
	rmWord      = regexp.MustCompile(`(^|[\s;|&(` + "`" + `'"/])(rm|unlink|shred)\s`)
	opaqueWords = regexp.MustCompile(`\bfind\b.*\s-delete\b|\bfind\b.*-exec(dir)?\s+(\S*/)?(rm|unlink|shred)\b|` +
		`\bxargs\b.*\b(rm|unlink|shred)\b|\brmtree\b|\brmSync\b|\bremove_dir_all\b|` +
		`(?i:\bremove-item\b|\b(rd|rmdir|del|erase)\b[^|]*\s/s\b)`)
	shellBreaks = regexp.MustCompile(`[;|&()\n` + "`" + `]`)
	redirection = regexp.MustCompile(`^\d*[<>]`)
)

// systemFolders hold what the package manager put there and has to remove.
var systemFolders = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/boot", "/proc", "/sys", "/dev"}

// agreementLasts is how long the user's word covers what they were told.
const agreementLasts = 10 * time.Minute

type deleteGuard struct {
	workspace string

	mu sync.Mutex
	// asked is when each conversation was told to put a deletion to the user:
	// a path, or the whole command where its paths cannot be told.
	asked map[string]map[string]time.Time
}

func newDeleteGuard(workspace string) *deleteGuard {
	return &deleteGuard{workspace: workspace, asked: map[string]map[string]time.Time{}}
}

// check reports why a command may not delete what it deletes, or nil where it
// may or deletes nothing. dir is where the command runs.
func (g *deleteGuard) check(ctx context.Context, command, dir string) error {
	targets, all, deletes := deletedBy(command, dir)
	if !deletes {
		return nil
	}
	for _, target := range targets {
		if why := g.untouchable(target); why != "" {
			return fmt.Errorf("blocked, and nothing was deleted: %s %s. Leave it out, and do not delete it another way", target, why)
		}
	}
	if all {
		targets = slices.DeleteFunc(targets, func(target string) bool { return g.harmless(target) || named(ctx, target) })
	} else {
		targets = []string{command}
	}
	if targets = g.unagreed(ctx, targets); len(targets) == 0 {
		return nil
	}
	if HeardAt(ctx).IsZero() {
		return fmt.Errorf("blocked, and nothing was deleted: it cannot be undone, and nobody can be asked from here. " +
			"In a conversation, delete with exec rather than in a job. Otherwise leave it, and say in your report " +
			"what could be deleted. Do not delete it another way")
	}
	return fmt.Errorf("nothing was deleted yet: it cannot be undone, so the user has to agree to it first: %s. "+
		"Before you ask, look for what still uses each one, such as a script, a skill or a scheduled task that names it, "+
		"and leave out what is used and what you cannot account for: a folder named cache can hold what a program runs on. "+
		"Then say in your reply what would go and what it is, ask, and end your turn there. Once they agree, run it again, as rm -r: rm -rf is always refused. "+
		"Do not delete it another way in the meantime", strings.Join(targets, ", "))
}

// unagreed is what the user has yet to agree to: what they were not told about
// before they last spoke. It counts as told from here on, since the refusal
// that follows is what has the model tell them.
func (g *deleteGuard) unagreed(ctx context.Context, targets []string) []string {
	session := ToolContextFrom(ctx).SessionKey
	g.mu.Lock()
	defer g.mu.Unlock()
	told := g.asked[session]
	maps.DeleteFunc(told, func(_ string, at time.Time) bool { return time.Since(at) > agreementLasts })
	if told == nil {
		told = map[string]time.Time{}
		g.asked[session] = told
	}
	var left []string
	for _, target := range targets {
		at, known := told[target]
		if !known {
			told[target] = time.Now()
		}
		if !known || !HeardAt(ctx).After(at) {
			left = append(left, target)
		}
	}
	return left
}

// named reports whether the user's own last words name this very file.
func named(ctx context.Context, path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.IsDir() &&
		strings.Contains(strings.ToLower(heardWords(ctx)), strings.ToLower(filepath.Base(path)))
}

// untouchable says why a path is never deleted, or nothing where it may be.
func (g *deleteGuard) untouchable(path string) string {
	if filepath.Dir(path) == path || filepath.Dir(filepath.Dir(path)) == filepath.Dir(path) {
		return "is a top-level folder of this machine"
	}
	if slices.ContainsFunc(systemFolders, func(dir string) bool { return within(path, dir) }) && !within(path, "/usr/local") {
		return "belongs to the system, whose package manager removes what is not needed"
	}
	if home, err := os.UserHomeDir(); err == nil && within(home, path) {
		return "is the user's home folder or holds it"
	}
	if home := config.Home(); within(home, path) || within(path, home) && !within(path, g.workspace) {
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
	if within(path, os.TempDir()) && path != filepath.Clean(os.TempDir()) {
		return true
	}
	rel, err := filepath.Rel(g.workspace, path)
	if err != nil || !within(path, g.workspace) {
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

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// deletedBy reads which paths a command deletes. all is false where some of
// them cannot be told from the command, such as what a find turns up.
func deletedBy(command, dir string) (targets []string, all, deletes bool) {
	all = !opaqueWords.MatchString(command)
	deletes = !all
	for _, part := range shellBreaks.Split(command, -1) {
		at := rmWord.FindStringIndex(part + " ")
		if at == nil {
			if words := strings.Fields(part); len(words) > 0 && (words[0] == "cd" || words[0] == "pushd") {
				dir = "" // relative paths after it are anyone's guess
			}
			continue
		}
		deletes = true
		for _, word := range strings.Fields((part + " ")[at[1]:]) {
			word = strings.Trim(word, `'"`)
			if word == "" || strings.HasPrefix(word, "-") || redirection.MatchString(word) {
				continue
			}
			paths, ok := resolve(word, dir)
			targets = append(targets, paths...)
			all = all && ok
		}
	}
	return targets, all, deletes
}

// resolve turns one argument into the paths it names, following links in the
// folders above it but not the link itself, which is what gets deleted.
func resolve(word, dir string) (paths []string, ok bool) {
	home, err := os.UserHomeDir()
	if err == nil {
		for _, short := range []string{"~", "$HOME", "${HOME}"} {
			if rest, cut := strings.CutPrefix(word, short); cut && (rest == "" || rest[0] == '/') {
				word = home + rest
			}
		}
	}
	if strings.ContainsAny(word, "$~{") || dir == "" && !filepath.IsAbs(word) {
		return nil, false
	}
	if !filepath.IsAbs(word) {
		word = filepath.Join(dir, word)
	}
	matches, err := filepath.Glob(word)
	if err != nil || len(matches) == 0 {
		matches = []string{word}
	}
	for _, match := range matches {
		match = filepath.Clean(match)
		if parent, err := filepath.EvalSymlinks(filepath.Dir(match)); err == nil {
			match = filepath.Join(parent, filepath.Base(match))
		}
		paths = append(paths, match)
	}
	return paths, true
}
