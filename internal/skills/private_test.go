package skills

import (
	"slices"
	"strings"
	"testing"
)

func TestRedactFindsWhatAPromptShouldNotCarry(t *testing.T) {
	for private, kind := range map[string]string{
		"ana.perez+bank@correo.es":        "email",
		"+34 600 000 001":                 "phone number",
		"+15550100123":                    "phone number",
		"(555) 010-0199":                  "phone number",
		"555-010-0199":                    "phone number",
		"4111 1111 1111 1111":             "card number",
		"ES91 2100 0418 4502 0005 1332":   "bank account",
		"GB82WEST12345698765432":          "bank account",
		"12345678Z":                       "id number",
		"X1234567L":                       "id number",
		"AAA123456":                       "id number",
		"30.123.456":                      "id number",
		"123-45-6789":                     "id number",
		"sk-" + strings.Repeat("a1", 12):  "secret",
		"ghp_" + strings.Repeat("a1", 12): "secret",
		"12345678:" + strings.Repeat("aB", 17) + "c":                     "secret",
		"password: hunter2hunter2":                                       "secret",
		`"api_key": "0123456789abcdef"`:                                  "secret",
		"Authorization: Bearer abc123def456":                             "secret",
		"-----BEGIN PRIVATE KEY-----\nMIIabc\n-----END PRIVATE KEY-----": "private key",
	} {
		got, found := Redact("1. use " + private + " here")
		if !slices.Equal(found, []string{kind}) || !strings.Contains(got, "{"+kind+"}") || !strings.HasSuffix(got, " here") {
			t.Errorf("%q became %q, found %v, want a %s", private, got, found, kind)
		}
	}
}

// A placeholder in the wrong place breaks a step, so what a recipe is made of
// has to come through untouched.
func TestRedactLeavesARecipeAlone(t *testing.T) {
	recipe := `1. exec git clone git@github.com:acme/tool.git && cd tool && git checkout 3f2a9c1d7be04455a1b2c3d4e5f60718293a4b5c
2. browser_navigate https://example.com/v2/items?page=2&id=1234567890
3. curl -H "Authorization: Bearer {token}" -d "password=$PASSWORD" http://127.0.0.1:8731/health
4. set the callback token: http://127.0.0.1:8720/hook1, wait 30 seconds, port 8080, version 1.24.3, 2026-12-30T10:20:30Z, 1735554030, 192.168.100.200, 1920x1080
5. ask for the password before going on; the token expires tomorrow, and a password: required fields
6. mail someone@example.com, sha256 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
7. exec npx typescript@5.4.2 --init, go install golang.org/x/tools/cmd/stringer@v0.1.0, uses: actions/checkout@v4.1.0, then KB5031234
8. exec ssh -p 22 deploy@build.internal.lan uptime && scp out.txt root@192.168.0.106:/srv && rsync -a out/ deploy@build.internal.lan:site/
9. curl http://10.100.200.5:8080/ && ping 10.20.100.200 && sftp://deploy@build.internal.lan
10. ISO8601, UTF8, order 1234567890123, uuid 123e4567-e89b-12d3-a456-426614174000`
	if got, found := Redact(recipe); got != recipe {
		t.Errorf("found %v:\n%s", found, got)
	}
}
