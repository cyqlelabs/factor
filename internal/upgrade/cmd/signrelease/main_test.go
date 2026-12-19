package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/upgrade/releasesig"
)

const sums = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  factor-linux-amd64\n" +
	"fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210 *factor-windows-amd64.exe\n"

// signrelease runs the command the way `go run` would and returns what it
// printed and its exit status.
func signrelease(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

// pin stands in for a checkout whose keys.go pins what the test says.
func pin(t *testing.T, keys ...releasesig.PublicKey) {
	t.Helper()
	prev := pinnedKeys
	pinnedKeys = func() []releasesig.PublicKey { return keys }
	t.Cleanup(func() { pinnedKeys = prev })
}

var pinLine = regexp.MustCompile(`\{ID: "([0-9a-f]{16})", Key: "([A-Za-z0-9+/=]{44})"\}`)

// newKey makes a key and returns its path and the key as keys.go would pin
// it, read back out of what the command printed.
func newKey(t *testing.T, dir, name string) (string, releasesig.PublicKey) {
	t.Helper()
	path := filepath.Join(dir, name)
	out, errOut, code := signrelease(t, "keygen", "-out", path)
	if code != 0 {
		t.Fatalf("keygen exited %d: %s", code, errOut)
	}
	m := pinLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("keygen printed no line to pin:\n%s", out)
	}
	return path, releasesig.PublicKey{ID: m[1], Key: m[2]}
}

func writeSums(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "SHA256SUMS")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The whole maintainer's path: a key is made, its printed line is pinned, a
// release is signed with it, and the signature checks against what is
// pinned — and against nothing else.
func TestKeygenSignVerifyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key, pinned := newKey(t, dir, "factor-release.key")
	if _, err := releasesig.ParseKeyring([]releasesig.PublicKey{pinned}); err != nil {
		t.Fatalf("the printed line does not pin a key: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(key)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("the private key is mode %04o, want 0600", info.Mode().Perm())
		}
	}
	list := writeSums(t, dir, sums)

	out, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1.2.3", list)
	if code != 0 || !strings.Contains(out, pinned.ID) || errOut != "" {
		t.Fatalf("sign exited %d: %s%s", code, out, errOut)
	}
	sig, err := os.ReadFile(list + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	// The file is exactly what a build reads: checked here with the
	// package the upgrade uses, not with the tool's own verify.
	ring, _ := releasesig.ParseKeyring([]releasesig.PublicKey{pinned})
	if id, err := releasesig.Verify(ring, "v1.2.3", "SHA256SUMS", []byte(sums), sig); err != nil || id != pinned.ID {
		t.Fatalf("a build pinning the key would refuse it: %q, %v", id, err)
	}

	pin(t, pinned)
	if out, errOut, code := signrelease(t, "verify", "-tag", "v1.2.3", list); code != 0 || !strings.Contains(out, "keys.go pins") {
		t.Fatalf("verify against the pinned keys exited %d: %s%s", code, out, errOut)
	}
	if _, errOut, code := signrelease(t, "verify", "-tag", "v1.2.4", list); code != 1 || !strings.Contains(errOut, "incorrectly signed") {
		t.Fatalf("a signature checked against another tag exited %d: %s", code, errOut)
	}

	_, stranger := newKey(t, dir, "other.key")
	pin(t, stranger)
	if _, errOut, code := signrelease(t, "verify", "-tag", "v1.2.3", list); code != 1 || !strings.Contains(errOut, "does not trust") {
		t.Fatalf("verify against a key that did not sign exited %d: %s", code, errOut)
	}
}

// Rotation signs with both keys, and a build pinning either accepts it.
func TestSignWithTwoKeys(t *testing.T) {
	dir := t.TempDir()
	oldKey, oldPub := newKey(t, dir, "old.key")
	newKey, newPub := newKey(t, dir, "new.key")
	list := writeSums(t, dir, sums)
	sigPath := filepath.Join(dir, "elsewhere.sig")

	out, errOut, code := signrelease(t, "sign", "-key", oldKey, "-key", newKey, "-key", oldKey, "-tag", "v2.0.0", "-out", sigPath, list)
	if code != 0 {
		t.Fatalf("sign exited %d: %s", code, errOut)
	}
	if !strings.Contains(out, oldPub.ID) || !strings.Contains(out, newPub.ID) {
		t.Errorf("output names the wrong keys: %s", out)
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(sig), releasesig.Version); n != 2 {
		t.Errorf("the file holds %d signatures, want one per distinct key:\n%s", n, sig)
	}
	for _, pub := range []releasesig.PublicKey{oldPub, newPub} {
		if _, errOut, code := signrelease(t, "verify", "-pub", pub.Key, "-tag", "v2.0.0", "-sig", sigPath, list); code != 0 {
			t.Errorf("a build pinning %s alone would refuse it: %s", pub.ID, errOut)
		}
	}
	// The same key named twice is one key, not a keyring refused for it.
	if _, errOut, code := signrelease(t, "verify", "-pub", oldPub.Key, "-key", oldKey, "-tag", "v2.0.0", "-sig", sigPath, list); code != 0 {
		t.Errorf("verify with one key named twice exited %d: %s", code, errOut)
	}
}

// The file it would replace may be the only copy of a key shipped builds pin.
func TestKeygenNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	key, _ := newKey(t, dir, "factor-release.key")
	before, _ := os.ReadFile(key)

	_, errOut, code := signrelease(t, "keygen", "-out", key)
	if code != 1 || !strings.Contains(errOut, "never overwritten") {
		t.Fatalf("keygen over an existing key exited %d: %s", code, errOut)
	}
	if after, _ := os.ReadFile(key); !bytes.Equal(before, after) {
		t.Error("the existing key was changed")
	}
	if _, errOut, code := signrelease(t, "keygen", "-out", filepath.Join(dir, "missing", "k.key")); code != 1 || errOut == "" {
		t.Errorf("keygen into a missing directory exited %d: %s", code, errOut)
	}
}

func TestSignRefusesWhatIsNotAChecksumList(t *testing.T) {
	dir := t.TempDir()
	key, _ := newKey(t, dir, "k.key")
	for _, content := range []string{
		"",
		"\n\n",
		"\x7fELF binary bytes",
		"0123  factor-linux-amd64\n",
		strings.Repeat("z", 64) + "  factor-linux-amd64\n",
	} {
		list := writeSums(t, dir, content)
		if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", list); code != 1 || !strings.Contains(errOut, "checksum list") {
			t.Errorf("signing %q exited %d: %s", content, code, errOut)
		}
	}
	big := writeSums(t, dir, strings.Repeat("x", maxSums+1))
	if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", big); code != 1 || !strings.Contains(errOut, "larger than") {
		t.Errorf("signing an oversized list exited %d: %s", code, errOut)
	}
	if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", filepath.Join(dir, "absent")); code != 1 || errOut == "" {
		t.Errorf("signing a missing list exited %d", code)
	}
	list := writeSums(t, dir, sums)
	if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1\nfile X", list); code != 1 || !strings.Contains(errOut, "not a release tag") {
		t.Errorf("signing under a tag that could forge the frame exited %d: %s", code, errOut)
	}
	if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", "-out", filepath.Join(dir, "missing", "x.sig"), list); code != 1 || errOut == "" {
		t.Errorf("writing into a missing directory exited %d", code)
	}
}

func TestLoadingKeysThatAreNotReleaseKeys(t *testing.T) {
	dir := t.TempDir()
	list := writeSums(t, dir, sums)

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		content []byte
		want    string
	}{
		"ecdsa.key":   {pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "not an Ed25519 key"},
		"notpem.key":  {[]byte("hello"), "not a PEM private key"},
		"public.key":  {pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte{1}}), "not a PEM private key"},
		"garbage.key": {pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}}), "garbage.key"},
	}
	for name, c := range cases {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, c.content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, errOut, code := signrelease(t, "sign", "-key", path, "-tag", "v1", list); code != 1 || !strings.Contains(errOut, c.want) {
			t.Errorf("sign with %s exited %d: %s", name, code, errOut)
		}
		if _, errOut, code := signrelease(t, "verify", "-key", path, "-tag", "v1", "-sig", list, list); code != 1 || !strings.Contains(errOut, c.want) {
			t.Errorf("verify with %s exited %d: %s", name, code, errOut)
		}
	}
	if _, errOut, code := signrelease(t, "sign", "-key", filepath.Join(dir, "absent.key"), "-tag", "v1", list); code != 1 || errOut == "" {
		t.Errorf("sign with a missing key exited %d", code)
	}
}

// A key anyone on the machine can read is worth saying out loud, but the
// signature still gets made: the exposure has already happened.
func TestSignWarnsAboutAKeyOthersCanRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps access in ACLs the mode bits do not show")
	}
	dir := t.TempDir()
	key, _ := newKey(t, dir, "k.key")
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	list := writeSums(t, dir, sums)
	_, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", list)
	if code != 0 || !strings.Contains(errOut, "chmod 600") {
		t.Fatalf("sign exited %d: %s", code, errOut)
	}
}

func TestVerifyFailures(t *testing.T) {
	dir := t.TempDir()
	key, pinned := newKey(t, dir, "k.key")
	list := writeSums(t, dir, sums)

	// Before a key is pinned, no build asks for a signature, and saying the
	// file verifies against nothing would be a pass that means nothing.
	pin(t)
	if _, errOut, code := signrelease(t, "sign", "-key", key, "-tag", "v1", list); code != 0 {
		t.Fatal(errOut)
	}
	if _, errOut, code := signrelease(t, "verify", "-tag", "v1", list); code != 1 || !strings.Contains(errOut, "pins no release key") {
		t.Errorf("verify with nothing pinned exited %d: %s", code, errOut)
	}

	if _, errOut, code := signrelease(t, "verify", "-pub", "not-a-key", "-tag", "v1", list); code != 2 || !strings.Contains(errOut, "not a base64 Ed25519") {
		t.Errorf("verify with a bad -pub exited %d: %s", code, errOut)
	}
	if _, _, code := signrelease(t, "verify", "-pub", pinned.Key, "-tag", "v1", "-sig", filepath.Join(dir, "absent.sig"), list); code != 1 {
		t.Errorf("verify with a missing signature exited %d", code)
	}
	if _, _, code := signrelease(t, "verify", "-pub", pinned.Key, "-tag", "v1", filepath.Join(dir, "absent")); code != 1 {
		t.Errorf("verify of a missing list exited %d", code)
	}
	tampered := writeSums(t, t.TempDir(), strings.Replace(sums, "0123", "f123", 1))
	if _, errOut, code := signrelease(t, "verify", "-pub", pinned.Key, "-tag", "v1", "-sig", list+".sig", tampered); code != 1 || !strings.Contains(errOut, "incorrectly signed") {
		t.Errorf("verify of a tampered list exited %d: %s", code, errOut)
	}

	// A keyring is refused whole when a pinned line is malformed, as it is
	// in the build that would carry it.
	pin(t, releasesig.PublicKey{ID: "0000000000000000", Key: pinned.Key})
	if _, errOut, code := signrelease(t, "verify", "-tag", "v1", list); code != 1 || !strings.Contains(errOut, "hashes to") {
		t.Errorf("verify against a malformed pin exited %d: %s", code, errOut)
	}
}

func TestUsage(t *testing.T) {
	dir := t.TempDir()
	key, _ := newKey(t, dir, "k.key")
	list := writeSums(t, dir, sums)

	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "usage:"},
		{[]string{"frobnicate"}, 2, "unknown command"},
		{[]string{"help"}, 0, "usage:"},
		{[]string{"keygen", "-h"}, 0, ""},
		{[]string{"keygen", "extra"}, 2, "want 0 file argument"},
		{[]string{"keygen", "-nonsense"}, 2, "not defined"},
		{[]string{"sign", "-tag", "v1", list}, 2, "-key and -tag are required"},
		{[]string{"sign", "-key", key, list}, 2, "-key and -tag are required"},
		{[]string{"sign", "-key", key, "-tag", "v1"}, 2, "want 1 file argument"},
		{[]string{"verify", list}, 2, "-tag is required"},
	} {
		out, errOut, code := signrelease(t, c.args...)
		if code != c.code || !strings.Contains(out+errOut, c.want) {
			t.Errorf("%q exited %d, want %d mentioning %q:\n%s%s", c.args, code, c.code, c.want, out, errOut)
		}
	}
}

func TestKeyFilesFlag(t *testing.T) {
	var k keyFiles
	_ = k.Set("a")
	_ = k.Set("b")
	if k.String() != "a,b" {
		t.Errorf("String() = %q", k.String())
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate(strings.Repeat("a", 100)); len([]rune(got)) != 61 {
		t.Errorf("truncate kept %d runes", len([]rune(got)))
	}
}
