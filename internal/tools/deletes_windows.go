package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A command here is cmd's, often with PowerShell inside it, and now and then
// one of the POSIX tools that Git brings. What each one deletes is read from
// its arguments where they can be, and asked about where they cannot.
var (
	deleteVerb = regexp.MustCompile(`(?i)(?:^|[\s@"'])(del|erase|rd|rmdir|ri|remove-item)(?:[\s/"']|$)|` +
		`(?:^|[\s@"'/\\])(rm|unlink|shred)(?:\.exe)?"?(?:\s|$)`)
	opaqueWords = regexp.MustCompile(`(?i)\bfind\b.*\s-delete\b|\bfind\b.*-exec(dir)?\s+(\S*/)?(rm|unlink|shred)\b|` +
		`\bxargs\b.*\b(rm|unlink|shred)\b|\brmtree\b|\brmSync\b|\bremove_dir_all\b|\]::delete\b`)
	// innerShell is a shell started for one command, which is the rest of it.
	innerShell = regexp.MustCompile(`(?is)\b(?:cmd(?:\.exe)?"?(?:\s+/\w[:\w]*)*?\s+/[ck]|(?:ba)?sh(?:\.exe)?"?\s+-\w*c|` +
		`(?:powershell|pwsh)(?:\.exe)?"?(?:\s+-(?:ep|ex\w*|w\w*|o\w*|in\w*)\s+\w+|\s+-(?:no\w*|sta|mta))*(?:\s+-c\w*)?)\s+(.*)$`)
	// wholeTree is the switch that takes a deletion into the folders below.
	wholeTree = regexp.MustCompile(`(?i)/s\b|\s-r`)
	// valueOption is a PowerShell parameter whose value is no path.
	valueOption = regexp.MustCompile(`(?i)^-(ea|erroraction|ev|errorvariable|wa|warningaction|include|exclude|filter|depth|attributes|stream|credential)$`)
	forfilesIn  = regexp.MustCompile(`(?i)\s/p\s+("[^"]+"|\S+)`)
	redirection = regexp.MustCompile(`\d?[<>]+\s*("[^"]*"|\S+)?`)
	variable    = regexp.MustCompile(`(?i)%([^%:]+)%|\$env:(\w+)`)
	gitDrive    = regexp.MustCompile(`^/([a-zA-Z])(/|$)`)
	// joinedCD is a cd with nothing between it and where it goes, which cmd
	// takes as it takes the rest: cd.., cd\ and cd/d.
	joinedCD = regexp.MustCompile(`(?i)^(cd|chdir|pushd)([.\\/].*)$`)
	// escape is what cmd takes the caret off, which it does outside quotes.
	escape = regexp.MustCompile(`"[^"]*"|\^.`)
	// unfilled is a part of a word that the shell has yet to fill in: a variable,
	// cmd's !name! among them, or the arguments PowerShell keeps in @name.
	unfilled = regexp.MustCompile(`[$%{]|![^!]+!|^@\w+$`)
	// piped is what PowerShell and forfiles call the file they are at.
	piped = regexp.MustCompile(`(?i)^(\$_|\$psitem|@path|@file)`)
)

// systemFolders hold what an installer put there and has to remove, and
// usersSystemFolder is the one among them that is anyone's to clean.
var (
	systemFolders = slices.DeleteFunc([]string{
		os.Getenv("SystemRoot"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramW6432"),
	}, func(dir string) bool { return dir == "" })
	usersSystemFolder = filepath.Join(os.Getenv("SystemRoot"), "Temp")
)

// deleteAgain is how to ask for a deletion the user has agreed to.
const deleteAgain = "run the same command again"

// deletedBy reads what a command deletes, or returns nil where it deletes
// nothing.
func deletedBy(command, dir string) *deletion {
	if opaqueWords.MatchString(command) {
		return &deletion{unclear: true}
	}
	var d deletion
	if !d.read(command, dir, nil) {
		return nil
	}
	return &d
}

// read adds what a command deletes and reports whether it deletes anything.
// listed is the folders whose files are handed to it one by one.
func (d *deletion) read(command, dir string, listed []string) (deletes bool) {
	for i, part := range splitCommand(command) {
		if i > 0 && !part.fed {
			listed = nil
		}
		words := wordsOf(part.text)
		if len(words) == 0 {
			continue
		}
		verb, args := commandWord(words)
		if folders, lists := listedBy(verb, args, part.text, dir); lists {
			listed = folders
		}
		if to, moves := movedTo(verb, args, dir, part); moves {
			dir = to
			continue
		}
		if inner := innerShell.FindStringSubmatchIndex(part.text); inner != nil {
			deletes = d.read(unquoted(part.text[inner[2]:inner[3]]), dir, listed) || deletes
			// A folder can be called PowerShell too, and be what is deleted.
			if !deleteVerb.MatchString(part.text[:inner[0]]) {
				continue
			}
		}
		deletes = d.take(part.text, verb, dir, listed) || deletes
	}
	return deletes
}

// commandWord is the command among the words of one, and what it is given.
func commandWord(words []string) (verb string, args []string) {
	verb, args = strings.TrimPrefix(words[0], "@"), words[1:]
	if joined := joinedCD.FindStringSubmatch(verb); joined != nil {
		verb, args = joined[1], append([]string{joined[2]}, args...)
	}
	return strings.ToLower(verb), args
}

// take adds what one simple command deletes and reports whether it deletes
// anything. first is the word it starts with.
func (d *deletion) take(text, first, dir string, listed []string) bool {
	verb, rest := deletionIn(text)
	native := slices.Contains([]string{"del", "erase", "rd", "rmdir"}, verb)
	tree := wholeTree.MatchString(rest)
	if verb == "" || (verb == "rd" || verb == "rmdir") && !tree {
		return false // without its switch, rd only ever takes an empty folder
	}
	targets := arguments(wordsOf(redirection.ReplaceAllString(rest, " ")), native)
	if len(targets) == 0 && !deleteVerb.MatchString(first) {
		return false // a word in something said, such as echo press del
	}
	if len(targets) == 0 || slices.ContainsFunc(targets, piped.MatchString) {
		d.swept = append(d.swept, listed...)
		d.unclear = d.unclear || len(listed) == 0
		return true
	}
	for _, word := range targets {
		if !native {
			word = gitDrive.ReplaceAllString(word, "$1:/")
		}
		d.add(word, dir, tree && (verb == "del" || verb == "erase"))
	}
	return true
}

// deletionIn is the deleting command in a text and what follows it, or nothing
// where there is none.
func deletionIn(text string) (verb, rest string) {
	at := deleteVerb.FindStringSubmatchIndex(text)
	switch {
	case at == nil:
		return "", ""
	case at[2] >= 0:
		return strings.ToLower(text[at[2]:at[3]]), text[at[3]:]
	}
	return "rm", text[at[1]:]
}

// add puts down one argument of a deletion. below is whether it goes through
// the folders beside what it names as well, as del /s does.
func (d *deletion) add(word, dir string, below bool) {
	paths, ok := resolve(word, dir)
	d.targets = append(d.targets, paths...)
	if !ok || below && !isFolder(paths[0]) {
		paths, ok = folderOf(word, dir)
		d.swept = append(d.swept, paths...)
	}
	d.unclear = d.unclear || !ok
}

// commandPart is one simple command out of a line of them. nested is whether it
// runs in a block of its own, gated whether what follows waits for it to
// succeed, and fed whether it gets what the part before it lists.
type commandPart struct {
	text               string
	nested, gated, fed bool
}

// splitCommand cuts a line where a shell would, which is never inside quotes.
// A quote left open runs to the end of the line, and what it holds still counts.
func splitCommand(command string) []commandPart {
	var parts []commandPart
	depth, from, fed := 0, 0, false
	for i := 0; i <= len(command); i++ {
		if i < len(command) {
			switch command[i] {
			case '"', '\'':
				if opensQuote(command, i) {
					i = min(closing(command, i), len(command)-1)
				}
				continue
			case '^', '`':
				i = min(i+1, len(command)-1)
				continue
			case ';', '|', '&', '\n', '(', ')', '{', '}':
			default:
				continue
			}
		}
		end := min(i, len(command))
		parts = append(parts, commandPart{command[from:end], depth != 0, strings.HasPrefix(command[end:], "&&"), fed})
		if end == len(command) {
			break
		}
		from, fed = end+1, strings.IndexByte("|(){}", command[end]) >= 0
		switch command[end] {
		case '(', '{':
			depth++
		case ')', '}':
			depth--
		}
	}
	return parts
}

// opensQuote reports whether the quote at i starts a quoted stretch. An
// apostrophe does only where a word starts: names have them too.
func opensQuote(text string, i int) bool {
	return text[i] == '"' || i == 0 || strings.IndexByte(" \t,;|&(){}\n", text[i-1]) >= 0
}

// closing is where the quote at i ends, or the end of the text.
func closing(text string, i int) int {
	if n := strings.IndexByte(text[i+1:], text[i]); n >= 0 {
		return i + 1 + n
	}
	return len(text)
}

// unquoted is a command as the shell started for it reads it.
func unquoted(command string) string {
	if !strings.HasPrefix(command, `"`) {
		return escape.ReplaceAllStringFunc(command, func(s string) string { return strings.TrimPrefix(s, "^") })
	}
	const escaped = "\x00"
	command = strings.ReplaceAll(command, `\"`, escaped)
	return strings.ReplaceAll(command[1:closing(command, 0)], escaped, `"`)
}

// wordsOf is the words of one command, without the quotes and escapes that
// held them together.
func wordsOf(text string) []string {
	var words []string
	var word strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case (c == '"' || c == '\'') && opensQuote(text, i):
			end := closing(text, i)
			word.WriteString(text[i+1 : max(end, i+1)])
			i = end
		case (c == '^' || c == '`') && i+1 < len(text):
			i++
			word.WriteByte(text[i])
		case strings.IndexByte(" \t\r\n,", c) >= 0:
			words = append(words, word.String())
			word.Reset()
		default:
			word.WriteByte(c)
		}
	}
	return slices.DeleteFunc(append(words, word.String()), func(w string) bool { return w == "" })
}

// arguments leaves the switches out of a command's words. Only cmd's own
// commands take them after a slash, which starts a path for the others.
func arguments(words []string, slashes bool) []string {
	var args []string
	value := false
	for _, word := range words {
		switch {
		case value:
			value = false
		case strings.HasPrefix(word, "-"):
			value = valueOption.MatchString(word)
		case slashes && strings.HasPrefix(word, "/"):
		default:
			args = append(args, word)
		}
	}
	return args
}

// listedBy is the folders a command lists the files of: those it names, or the
// one it runs in. It is nothing where one cannot be told, and lists is false for
// a command that lists none.
func listedBy(verb string, args []string, text, dir string) (folders []string, lists bool) {
	var names []string
	switch verb {
	case "forfiles":
		if in := forfilesIn.FindStringSubmatch(text); in != nil {
			names = []string{strings.Trim(in[1], `"`)}
		}
	case "get-childitem", "gci", "dir", "ls", "get-item":
		names = arguments(args, true)
	default:
		return nil, false
	}
	if len(names) == 0 {
		names = []string{"."}
	}
	for _, name := range names {
		if strings.ContainsAny(name, "*?") {
			name = filepath.Dir(name)
		}
		paths, ok := resolve(name, dir)
		if !ok {
			return nil, true
		}
		folders = append(folders, paths...)
	}
	return folders, true
}

// movedTo is the folder a command leaves the ones after it in, or nothing where
// that is anyone's guess. moves is false for a command that changes none.
func movedTo(verb string, args []string, dir string, part commandPart) (to string, moves bool) {
	switch verb {
	case "cd", "chdir":
		return enters(args, dir, false, part), true
	case "pushd", "set-location", "sl", "push-location":
		return enters(args, dir, true, part), true
	case "popd", "pop-location":
		return "", true
	}
	// Another drive, and wherever that one was left.
	return "", len(verb) == 2 && verb[1] == ':'
}

// enters is the folder a cd goes into. A folder that is not there leaves it
// where it was, the end of a block may take it back, and cmd's own cd does not
// change the drive unless told.
func enters(args []string, dir string, drive bool, cd commandPart) string {
	args = slices.DeleteFunc(args, func(arg string) bool {
		drive = drive || strings.EqualFold(arg, "/d")
		return strings.EqualFold(arg, "/d") || strings.HasPrefix(arg, "-")
	})
	if len(args) != 1 || cd.nested {
		return ""
	}
	paths, ok := resolve(args[0], dir)
	if !ok || len(paths) != 1 || !cd.gated && !isFolder(paths[0]) {
		return ""
	}
	if !drive && !strings.EqualFold(filepath.VolumeName(paths[0]), filepath.VolumeName(dir)) {
		return ""
	}
	return paths[0]
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// folderOf is the folder of a file whose name the shell fills in, such as
// cam%n.jpg or *.log. ok is false where the folder is filled in too.
func folderOf(word, dir string) (folder []string, ok bool) {
	if at := unfilled.FindStringIndex(word); at != nil {
		if at[0] == 0 || strings.ContainsAny(word[at[0]:], `\/`) {
			return nil, false
		}
		word = word[:at[0]] + "x"
	}
	return resolve(filepath.Dir(word), dir)
}

// resolve turns one argument into the paths it names.
func resolve(word, dir string) (paths []string, ok bool) {
	word = strings.TrimPrefix(filledIn(word), `\\?\`)
	if word == "" || unfilled.MatchString(word) {
		return nil, false
	}
	if filepath.IsAbs(word) {
		return placed(word), true
	}
	// C:name is relative to wherever that drive was left.
	if dir == "" || filepath.VolumeName(word) != "" {
		return nil, false
	}
	if os.IsPathSeparator(word[0]) {
		return placed(filepath.VolumeName(dir) + word), true
	}
	return placed(filepath.Join(dir, word)), true
}

// filledIn puts the values of the environment's variables and the home folder
// where a word names them.
func filledIn(word string) string {
	word = variable.ReplaceAllStringFunc(word, func(name string) string {
		if value, set := os.LookupEnv(strings.Trim(name[strings.Index(name, ":")+1:], "%")); set {
			return value
		}
		return name
	})
	home, err := os.UserHomeDir()
	if err != nil {
		return word
	}
	for _, short := range []string{"~", "$HOME"} {
		if rest, cut := strings.CutPrefix(word, short); cut && (rest == "" || os.IsPathSeparator(rest[0])) {
			return home + rest
		}
	}
	return word
}
