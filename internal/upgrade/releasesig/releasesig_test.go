package releasesig

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const sums = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  factor-linux-amd64\n"

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func ring(t *testing.T, pubs ...ed25519.PublicKey) Keyring {
	t.Helper()
	var keys []PublicKey
	for _, p := range pubs {
		keys = append(keys, Encode(p))
	}
	r, err := ParseKeyring(keys)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func sign(t *testing.T, priv ed25519.PrivateKey, tag, name, content string) string {
	t.Helper()
	line, err := Sign(priv, tag, name, []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func TestSignAndVerify(t *testing.T) {
	pub, priv := newKey(t)
	line := sign(t, priv, "v1.2.3", "SHA256SUMS", sums)
	if !strings.HasPrefix(line, Version+" "+KeyID(pub)+" ") || !strings.HasSuffix(line, "\n") {
		t.Fatalf("line = %q", line)
	}
	id, err := Verify(ring(t, pub), "v1.2.3", "SHA256SUMS", []byte(sums), []byte(line))
	if err != nil || id != KeyID(pub) {
		t.Fatalf("Verify = %q, %v", id, err)
	}
}

// Signatures are deterministic, which is what lets a release be signed again
// — after an upload that failed, say — without the .sig changing under
// anyone who already read it.
func TestSigningIsDeterministic(t *testing.T) {
	_, priv := newKey(t)
	if a, b := sign(t, priv, "v1", "SHA256SUMS", sums), sign(t, priv, "v1", "SHA256SUMS", sums); a != b {
		t.Fatalf("two signatures of one message differ:\n%s%s", a, b)
	}
}

// The frame is the whole defence against reuse: a genuine signature must not
// hold for another release, another file, or a changed list.
func TestASignatureHoldsForWhatItSignedAlone(t *testing.T) {
	pub, priv := newKey(t)
	line := []byte(sign(t, priv, "v1.2.3", "SHA256SUMS", sums))
	r := ring(t, pub)

	for _, c := range []struct {
		what, tag, name, content string
	}{
		{"an older release's list under a newer tag", "v9.9.9", "SHA256SUMS", sums},
		{"another file", "v1.2.3", "OTHER", sums},
		{"a list with one digest changed", "v1.2.3", "SHA256SUMS", strings.Replace(sums, "0123", "f123", 1)},
		{"a list with a line added", "v1.2.3", "SHA256SUMS", sums + "ffff  factor-evil\n"},
	} {
		_, err := Verify(r, c.tag, c.name, []byte(c.content), line)
		if !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: err = %v, want a bad signature", c.what, err)
		}
		if err != nil && !strings.Contains(err.Error(), KeyID(pub)) {
			t.Errorf("%s: err = %v, want it to name the key", c.what, err)
		}
	}
}

func TestVerifyByAnUntrustedKey(t *testing.T) {
	trusted, _ := newKey(t)
	_, stranger := newKey(t)
	line := sign(t, stranger, "v1", "SHA256SUMS", sums)

	_, err := Verify(ring(t, trusted), "v1", "SHA256SUMS", []byte(sums), []byte(line))
	if !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("err = %v, want an untrusted key", err)
	}
	strangerID := strings.Fields(line)[1]
	if !strings.Contains(err.Error(), strangerID) {
		t.Errorf("err = %v, want it to name %s", err, strangerID)
	}
}

func TestVerifyWithNoSignature(t *testing.T) {
	pub, _ := newKey(t)
	for _, sig := range []string{
		"",
		"\n\n",
		"not a signature at all\n",
		Version + " nothex!!nothex!! AAAA\n", // an id that is not one
		Version + " abc AAAA\n",              // nor is this
		Version + " 0123456789ABCDEF AAAA\n", // ids are lower case
		Version + " 0123456789abcdef\n",      // no signature on it
		"factor-sig-v2 0123456789abcdef AAAA extra fields here\n", // a format from the future
	} {
		_, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(sig))
		if !errors.Is(err, ErrNoSignature) {
			t.Errorf("sig %q: err = %v, want no signature", sig, err)
		}
	}
}

// Rotation: a release carries the outgoing and the incoming key's lines, and
// a build pinning either installs it. Lines it cannot use are passed over,
// wherever they sit in the file.
func TestVerifyFindsTheTrustedLineAmongOthers(t *testing.T) {
	oldPub, oldPriv := newKey(t)
	newPub, newPriv := newKey(t)
	file := "factor-sig-v2 something newer\n" +
		sign(t, oldPriv, "v2", "SHA256SUMS", sums) +
		"\r\n" +
		strings.TrimSuffix(sign(t, newPriv, "v2", "SHA256SUMS", sums), "\n") + "\r\n"

	for _, pub := range []ed25519.PublicKey{oldPub, newPub} {
		id, err := Verify(ring(t, pub), "v2", "SHA256SUMS", []byte(sums), []byte(file))
		if err != nil || id != KeyID(pub) {
			t.Errorf("pinning %s: Verify = %q, %v", KeyID(pub), id, err)
		}
	}
}

// A trusted key whose signature does not hold is evidence of tampering, and
// says more than a stranger's signature sitting beside it.
func TestABadTrustedSignatureOutranksAStrangersOne(t *testing.T) {
	pub, priv := newKey(t)
	_, stranger := newKey(t)
	file := sign(t, stranger, "v1", "SHA256SUMS", sums) + sign(t, priv, "v0", "SHA256SUMS", sums)

	_, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(file))
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("err = %v, want a bad signature", err)
	}
}

func TestVerifyRejectsGarbageWhereTheSignatureGoes(t *testing.T) {
	pub, _ := newKey(t)
	id := KeyID(pub)
	for _, sig := range []string{
		Version + " " + id + " %%%not-base64%%%\n",
		Version + " " + id + " " + base64.StdEncoding.EncodeToString([]byte("short")) + "\n",
		Version + " " + id + " " + base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + "\n",
	} {
		if _, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(sig)); !errors.Is(err, ErrBadSignature) {
			t.Errorf("sig %q: err = %v, want a bad signature", sig, err)
		}
	}
}

func TestVerifyBoundsTheSignatureFile(t *testing.T) {
	pub, priv := newKey(t)
	file := sign(t, priv, "v1", "SHA256SUMS", sums) + strings.Repeat("#", MaxSize)
	if _, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(file)); !errors.Is(err, ErrBadSignature) ||
		!strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want an oversized file refused", err)
	}
}

// Ids came off the network and an error is read by a model as well as a
// person, so only a bounded handful is repeated.
func TestVerifyListsABoundedNumberOfKeys(t *testing.T) {
	pub, _ := newKey(t)
	var file strings.Builder
	for range 10 {
		_, stranger := newKey(t)
		file.WriteString(sign(t, stranger, "v1", "SHA256SUMS", sums))
	}
	_, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(file.String()))
	if !errors.Is(err, ErrUnknownKey) || !strings.Contains(err.Error(), "and 6 more") {
		t.Fatalf("err = %v", err)
	}
}

// A stranger's key repeated on every line is one key, not a list of them.
func TestVerifyNamesEachKeyOnce(t *testing.T) {
	pub, _ := newKey(t)
	_, stranger := newKey(t)
	line := sign(t, stranger, "v1", "SHA256SUMS", sums)
	_, err := Verify(ring(t, pub), "v1", "SHA256SUMS", []byte(sums), []byte(line+line+line))
	if err == nil || strings.Count(err.Error(), strings.Fields(line)[1]) != 1 {
		t.Fatalf("err = %v", err)
	}
}

// A tag that could carry a line break could forge the frame's "file" line, so
// only what tags and asset names are made of is ever framed.
func TestMessageRefusesWhatCouldForgeTheFrame(t *testing.T) {
	for _, c := range []struct{ tag, name string }{
		{"v1\nfile OTHER", "SHA256SUMS"},
		{"v1", "SHA256SUMS\n"},
		{"", "SHA256SUMS"},
		{"v1", ""},
		{"v1 2", "SHA256SUMS"},
		{"v1", "dir/SHA256SUMS"},
		{strings.Repeat("v", 129), "SHA256SUMS"},
	} {
		if _, err := Message(c.tag, c.name, nil); err == nil {
			t.Errorf("Message(%q, %q) framed it", c.tag, c.name)
		}
	}
	msg, err := Message("v1.2.3-rc.1+build_7", "SHA256SUMS", []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "factor release signature v1\ntag v1.2.3-rc.1+build_7\nfile SHA256SUMS\n\nbody"; string(msg) != want {
		t.Errorf("message = %q, want %q", msg, want)
	}

	pub, priv := newKey(t)
	if _, err := Sign(priv, "v1\n", "SHA256SUMS", nil); err == nil {
		t.Error("signed a tag carrying a newline")
	}
	if _, err := Verify(ring(t, pub), "v1\n", "SHA256SUMS", nil, nil); err == nil || !strings.Contains(err.Error(), "cannot be checked") {
		t.Errorf("err = %v", err)
	}
}

func TestSignRefusesSomethingThatIsNotAKey(t *testing.T) {
	if _, err := Sign(ed25519.PrivateKey("short"), "v1", "SHA256SUMS", nil); err == nil {
		t.Fatal("signed with a key that is not one")
	}
}

func TestParseKeyring(t *testing.T) {
	pub, _ := newKey(t)
	good := Encode(pub)
	if r, err := ParseKeyring([]PublicKey{good}); err != nil || len(r) != 1 || r.IDs()[0] != good.ID {
		t.Fatalf("ring = %v, %v", r, err)
	}
	if r, err := ParseKeyring(nil); err != nil || len(r) != 0 {
		t.Fatalf("an empty ring: %v, %v", r, err)
	}

	for _, c := range []struct {
		what string
		key  PublicKey
		want string
	}{
		{"not base64", PublicKey{ID: good.ID, Key: "%%%"}, "not base64"},
		{"too short", PublicKey{ID: good.ID, Key: base64.StdEncoding.EncodeToString([]byte("short"))}, "not an Ed25519"},
		{"a character lost in the paste", PublicKey{ID: good.ID[:15] + "0", Key: good.Key}, "hashes to"},
	} {
		if _, err := ParseKeyring([]PublicKey{c.key}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.what, err, c.want)
		}
	}
	if _, err := ParseKeyring([]PublicKey{good, good}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("a key pinned twice: err = %v", err)
	}
}

func TestKeyringIDsAreSorted(t *testing.T) {
	a, _ := newKey(t)
	b, _ := newKey(t)
	c, _ := newKey(t)
	ids := ring(t, a, b, c).IDs()
	if len(ids) != 3 || ids[0] > ids[1] || ids[1] > ids[2] {
		t.Fatalf("ids = %v", ids)
	}
}
