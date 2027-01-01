//go:build !windows

package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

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

// systemFolders hold what the package manager put there and has to remove, and
// usersSystemFolder is the one among them that it leaves to the user.
var systemFolders = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/boot", "/proc", "/sys", "/dev"}

const usersSystemFolder = "/usr/local"

// deleteAgain is how to ask for a deletion the user has agreed to.
const deleteAgain = "run it again, as rm -r: rm -rf is always refused"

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

// resolve turns one argument into the paths it names.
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
	return placed(word), true
}
