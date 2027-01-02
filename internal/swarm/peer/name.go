package peer

import (
	"strings"
	"unicode"
)

// maxName is how long a name may be.
const maxName = 40

// CleanName is the name an agent gives itself as far as it may be shown: one
// printable line. An agent writes it, and it lands in front of the model and the
// user, so nothing in it may end the line or reorder it, and the brackets that
// mark who wrote a message are taken out.
func CleanName(name string) string {
	kept := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '[' || r == ']' || !unicode.IsPrint(r):
			return -1
		}
		return r
	}, name)
	runes := []rune(strings.Join(strings.Fields(kept), " "))
	return strings.TrimSpace(string(runes[:min(len(runes), maxName)]))
}
