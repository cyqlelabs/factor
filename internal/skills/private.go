package skills

import (
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// A learned skill is listed in every later prompt, the ones a guest's question
// is answered from included. The model that writes it is told to leave personal
// details out, which a model does most of the time.

// private is what is recognized by its shape alone. Names and street addresses
// have none, so those still rest on the instruction.
var private = []struct {
	kind  string
	shape *regexp.Regexp
	is    func(match string) bool // nil takes every match
}{
	{"private key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`), nil},
	{"secret", regexp.MustCompile(`\b(sk-[\w-]{16,}|gh[pousr]_\w{20,}|github_pat_\w{20,}|AKIA[0-9A-Z]{16}|AIza[\w-]{30,}|xox[abprs]-[\w-]{10,}|eyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}|\d{8,10}:[\w-]{35})`), nil},
	{"secret", regexp.MustCompile(`(?i)\b((password|passwd|pwd|passphrase|secret|token|api[_-]?key|access[_-]?key|authorization)\b["']?\s*[:=]\s*["']?|bearer\s+)+[^\s"'{}<>$]{8,}`), mixed},
	// A package at a version (typescript@5.4.2), and the machine a step logs in to
	// or copies from, are written the same way.
	{"email", regexp.MustCompile(`(\b(ssh|sftp|mosh|ssh-copy-id)(\s+-\w+(\s+[^\s@-][^\s@]*)?)*\s+|\w+://)?\b[\w.+-]+@[\w-]+(\.[\w-]+)*\.[A-Za-z]{2,}\b(:[\w.~-]*/)?`), func(m string) bool {
		return !strings.HasPrefix(m, "git@") && !strings.Contains(m, "@example.") && !strings.ContainsAny(m, " \t\n:")
	}},
	{"bank account", regexp.MustCompile(`\b[A-Z]{2}\d{2}( ?[A-Z0-9]{4}){2,7}( ?[A-Z0-9]{1,3})?\b`), iban},
	{"card number", regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`), luhn},
	{"phone number", regexp.MustCompile(`\+\d(?:[ .()-]{0,2}\d){7,14}\b`), nil},
	{"phone number", regexp.MustCompile(`(\(\d{3}\) ?|\b\d{3}[-. ])\d{3}[-. ]\d{4}\b`), nil},
	{"id number", regexp.MustCompile(`\b(\d{3}-\d{2}-\d{4}|\d{8}-?[A-Z]|[XYZ]-?\d{7}-?[A-Z]|[A-Z]{1,3}\d{6,9}|(\d+\.)*\d{2}\.\d{3}\.\d{3}(\.\d+)*(-\w)?)\b`), func(m string) bool {
		return !strings.HasPrefix(m, "KB") && strings.Count(m, ".") < 3 // a Windows update, an address
	}},
}

// Redact puts a {placeholder} where text holds a private detail, which is how a
// recipe spells what changes from one use to the next, and names what it found.
func Redact(text string) (string, []string) {
	var found []string
	for _, p := range private {
		text = p.shape.ReplaceAllStringFunc(text, func(match string) string {
			if p.is != nil && !p.is(match) {
				return match
			}
			if !slices.Contains(found, p.kind) {
				found = append(found, p.kind)
			}
			return "{" + p.kind + "}"
		})
	}
	return text, found
}

// mixed reports whether a value written after "password" or "token" looks like
// one, rather than like the next word of a sentence.
func mixed(match string) bool {
	value := match[strings.LastIndexAny(match, " :=\"'\t\n")+1:]
	return !strings.Contains(match, "://") && strings.ContainsFunc(value, unicode.IsDigit) && strings.ContainsFunc(value, unicode.IsLetter)
}

func luhn(match string) bool {
	sum, double := 0, false
	for _, r := range slices.Backward([]rune(match)) {
		if !unicode.IsDigit(r) {
			continue
		}
		digit := int(r - '0')
		if double {
			digit = digit*2%10 + digit/5
		}
		sum += digit
		double = !double
	}
	return sum%10 == 0
}

func iban(match string) bool {
	account := strings.ReplaceAll(match, " ", "")
	var digits strings.Builder
	for _, r := range account[4:] + account[:4] {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		} else {
			digits.WriteString(big.NewInt(int64(r - 'A' + 10)).String())
		}
	}
	n, ok := new(big.Int).SetString(digits.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}
