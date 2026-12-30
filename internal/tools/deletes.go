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
	if slices.ContainsFunc(systemFolders, func(dir string) bool { return within(path, dir) }) && !within(path, "/usr/local") {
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

// deletedBy reads what a command deletes, or returns nil where it deletes
// nothing.
func deletedBy(command, dir string) *deletion {
	var d deletion
	deletes := false
	for _, part := range splitCommand(command) {
		words := strings.Fields(part.text)
		switch {
		case len(words) == 0:
		case words[0] == "cd" || words[0] == "pushd":
			dir = movedTo(words[1:], dir, part)
		case opaqueWords.MatchString(part.text):
			deletes = true
			folders, ok := sweptBy(words, dir)
			d.swept = append(d.swept, folders...)
			d.unclear = d.unclear || !ok
		default:
			at := rmWord.FindStringIndex(part.text + " ")
			if at == nil {
				continue
			}
			deletes = true
			for _, word := range strings.Fields((part.text + " ")[at[1]:]) {
				word = strings.Trim(word, `'"`)
				if word == "" || strings.HasPrefix(word, "-") || redirection.MatchString(word) {
					continue
				}
				paths, ok := resolve(word, dir)
				d.targets = append(d.targets, paths...)
				if !ok {
					paths, ok = folderOf(word, dir)
					d.swept = append(d.swept, paths...)
				}
				d.unclear = d.unclear || !ok
			}
		}
	}
	if !deletes && opaqueWords.MatchString(command) {
		deletes, d.unclear = true, true // spread over several of its parts
	}
	if !deletes {
		return nil
	}
	return &d
}

// commandPart is one simple command out of a line of them. nested is whether it
// runs in a subshell, and gated whether what follows waits for it to succeed.
type commandPart struct {
	text          string
	nested, gated bool
}

func splitCommand(command string) []commandPart {
	var parts []commandPart
	depth, quoted, from := 0, false, 0
	add := func(to int) {
		parts = append(parts, commandPart{command[from:to], depth != 0 || quoted, strings.HasPrefix(command[to:], "&&")})
	}
	for _, at := range shellBreaks.FindAllStringIndex(command, -1) {
		add(at[0])
		from = at[1]
		switch command[at[0]] {
		case '(':
			depth++
		case ')':
			depth--
		case '`':
			quoted = !quoted
		}
	}
	add(len(command))
	return parts
}

// movedTo is the folder a cd leaves a command in, or nothing where that is
// anyone's guess: a folder that is not there leaves it where it was, and the
// end of a subshell takes it back.
func movedTo(args []string, dir string, cd commandPart) string {
	if len(args) != 1 || cd.nested {
		return ""
	}
	paths, ok := resolve(strings.Trim(args[0], `'"`), dir)
	if !ok || len(paths) != 1 {
		return ""
	}
	if info, err := os.Stat(paths[0]); !cd.gated && (err != nil || !info.IsDir()) {
		return ""
	}
	return paths[0]
}

// folderOf is the folder of a file whose name the shell fills in, such as
// cam$n.jpg. ok is false where the folder is filled in too.
func folderOf(word, dir string) (folder []string, ok bool) {
	known := strings.IndexAny(word, "${")
	if known <= 0 || strings.Contains(word[known:], "/") {
		return nil, false
	}
	return resolve(filepath.Dir(word[:known]+"x"), dir)
}

// sweptBy is the folders a find goes through. ok is false for anything else,
// and where they cannot be told.
func sweptBy(words []string, dir string) (folders []string, ok bool) {
	if words[0] != "find" {
		return nil, false
	}
	for _, word := range words[1:] {
		if strings.HasPrefix(word, "-") || word == "!" || word == `\` {
			break
		}
		paths, ok := resolve(strings.Trim(word, `'"`), dir)
		if !ok {
			return nil, false
		}
		folders = append(folders, paths...)
	}
	return folders, len(folders) > 0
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
