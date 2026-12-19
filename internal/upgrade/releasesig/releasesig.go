// Package releasesig signs and verifies the checksum list a Factor release
// publishes, with an Ed25519 key that never touches GitHub.
//
// `factor upgrade` checks the binary it downloads against the release's
// SHA256SUMS, but the list and the binary sit on the same release: anyone who
// can publish or replace a release asset can ship a binary and a checksum list
// that agree with each other. The checksum proves the download arrived intact,
// not who made it. A signature made offline, by a key whose public half is
// compiled into the binary doing the checking, is the one thing such a person
// cannot produce.
//
// The signature travels as SHA256SUMS.sig on the same release, as text, one
// signature per line:
//
//	factor-sig-v1 <key id> <base64 signature>
//
// The key id is the first eight bytes of the SHA-256 of the raw 32-byte public
// key, in hex. The signature is plain Ed25519 (RFC 8032), made over a framed
// message rather than over the bare file:
//
//	factor release signature v1\n
//	tag <tag>\n
//	file <asset name>\n
//	\n
//	<the file's exact bytes>
//
// The frame is what keeps a genuine signature from being reused. Naming the
// file means a signature over SHA256SUMS vouches for nothing else the key may
// ever sign. Naming the tag means an old release's genuine checksum list,
// republished under a newer tag, does not verify — without it, a release of a
// binary with a known hole could be put back in front of every machine as the
// newest version, signature and all. Several lines let one release carry the
// signatures of an outgoing and an incoming key while builds that pin either
// are still in use, and a line of a later format version is skipped rather
// than refused, so a new format can be added beside v1 without stranding the
// builds that only read v1.
//
// Nothing here needs Factor to check. With OpenSSL 3 and the public key as
// PEM (signrelease keygen prints it):
//
//	printf 'factor release signature v1\ntag %s\nfile SHA256SUMS\n\n' v1.2.3 | cat - SHA256SUMS > msg
//	awk '$1 == "factor-sig-v1" { print $3; exit }' SHA256SUMS.sig | base64 -d > sig.bin
//	openssl pkeyutl -verify -pubin -inkey release.pub.pem -rawin -in msg -sigfile sig.bin
package releasesig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// Version opens every signature line this package writes and reads.
	Version = "factor-sig-v1"
	// header opens the signed message, which sets these signatures apart
	// from anything else the key might ever be used to sign: nothing else
	// it signs begins this way.
	header = "factor release signature v1"
	// MaxSize bounds a signature file. A line is about a hundred bytes, so
	// this holds far more signatures than any key rotation needs, and it is
	// what keeps a file served from the network from being read unbounded.
	MaxSize = 16 << 10
	// maxListed bounds the key ids an error repeats. They came off the
	// network, and an error is read by a model as well as by a person.
	maxListed = 4
)

// Why a verification failed. Each reads as the predicate of a sentence whose
// subject is the file or the release — "release v1.2.3 is unsigned" — which
// is how every caller here phrases it.
var (
	ErrNoSignature  = errors.New("is unsigned")
	ErrUnknownKey   = errors.New("is signed only by keys this build does not trust")
	ErrBadSignature = errors.New("is incorrectly signed")
)

// PublicKey is one trusted key as it is pinned in source.
type PublicKey struct {
	// ID is KeyID of Key. It is redundant on purpose: a key pasted with a
	// character missing names a different id than it hashes to, and
	// ParseKeyring refuses it rather than pinning a key nobody holds.
	ID string
	// Key is the raw 32-byte Ed25519 public key in standard base64.
	Key string
}

// KeyID names a public key: the first eight bytes of its SHA-256, in hex.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// Encode is pub as it is pinned in source.
func Encode(pub ed25519.PublicKey) PublicKey {
	return PublicKey{ID: KeyID(pub), Key: base64.StdEncoding.EncodeToString(pub)}
}

// Keyring is the set of keys a verifier trusts, by id.
type Keyring map[string]ed25519.PublicKey

// ParseKeyring decodes pinned keys. Any key that does not decode, is not an
// Ed25519 public key, does not hash to the id it is pinned under, or is
// pinned twice fails the whole ring: a pinned key is a statement about who
// may ship a release, and one that cannot be read as written is not a
// statement to guess at.
func ParseKeyring(keys []PublicKey) (Keyring, error) {
	ring := make(Keyring, len(keys))
	for _, k := range keys {
		raw, err := base64.StdEncoding.DecodeString(k.Key)
		if err != nil {
			return nil, fmt.Errorf("key %q is not base64: %w", k.ID, err)
		}
		if len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("key %q is %d bytes, not an Ed25519 public key", k.ID, len(raw))
		}
		pub := ed25519.PublicKey(raw)
		if id := KeyID(pub); id != k.ID {
			return nil, fmt.Errorf("key %q hashes to the id %s", k.ID, id)
		}
		if _, dup := ring[k.ID]; dup {
			return nil, fmt.Errorf("key %s is pinned twice", k.ID)
		}
		ring[k.ID] = pub
	}
	return ring, nil
}

// IDs lists the ring's key ids in order.
func (r Keyring) IDs() []string {
	ids := make([]string, 0, len(r))
	for id := range r {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Message is what a signature over content, published as name on release
// tag, is made over. The package comment gives the layout.
func Message(tag, name string, content []byte) ([]byte, error) {
	if !plain(tag) {
		return nil, fmt.Errorf("%q is not a release tag", tag)
	}
	if !plain(name) {
		return nil, fmt.Errorf("%q is not a release asset name", name)
	}
	var b bytes.Buffer
	b.Grow(len(header) + len(tag) + len(name) + 16 + len(content))
	fmt.Fprintf(&b, "%s\ntag %s\nfile %s\n\n", header, tag, name)
	b.Write(content)
	return b.Bytes(), nil
}

// plain admits the characters tags and asset names are made of and nothing
// that could end a line of the frame early: with a newline allowed, a tag
// could carry a "file" line of its own and make two different releases sign
// the same message.
func plain(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == '+', c == '-':
		default:
			return false
		}
	}
	return true
}

// Sign returns the signature line for content published as name on release
// tag, newline included, ready to be written to the .sig file alone or after
// another key's line.
func Sign(priv ed25519.PrivateKey, tag, name string, content []byte) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("not an Ed25519 private key")
	}
	msg, err := Message(tag, name, content)
	if err != nil {
		return "", err
	}
	pub, _ := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, msg)
	return fmt.Sprintf("%s %s %s\n", Version, KeyID(pub), base64.StdEncoding.EncodeToString(sig)), nil
}

// Verify checks sigfile, the contents of a .sig, against content published
// as name on release tag, and returns the id of the trusted key whose
// signature holds. One good signature by a trusted key is enough; lines by
// keys the ring does not hold are passed over, since they are how a release
// stays installable by builds that pin a different key.
//
// When none holds, the error says the worst thing that was found: a trusted
// key's signature that does not match is evidence of tampering and outranks a
// file signed only by strangers, which in turn says more than one that holds
// no signature at all.
func Verify(ring Keyring, tag, name string, content, sigfile []byte) (string, error) {
	if len(sigfile) > MaxSize {
		return "", fmt.Errorf("%w: its signature file is larger than %d bytes, more than any set of signatures needs", ErrBadSignature, MaxSize)
	}
	msg, err := Message(tag, name, content)
	if err != nil {
		return "", fmt.Errorf("cannot be checked: %w", err)
	}
	var bad, unknown []string
	for _, line := range strings.Split(string(sigfile), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != Version || !isKeyID(f[1]) {
			continue
		}
		id := f[1]
		pub, trusted := ring[id]
		if !trusted {
			unknown = appendOnce(unknown, id)
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil || len(sig) != ed25519.SignatureSize || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, msg, sig) {
			bad = appendOnce(bad, id)
			continue
		}
		return id, nil
	}
	switch {
	case len(bad) > 0:
		return "", fmt.Errorf("%w: the signature by key %s does not match its %s, so one of the two was altered after signing", ErrBadSignature, listed(bad), name)
	case len(unknown) > 0:
		return "", fmt.Errorf("%w (key %s)", ErrUnknownKey, listed(unknown))
	}
	return "", fmt.Errorf("%w: its signature file holds no signature this build can read", ErrNoSignature)
}

// isKeyID admits what KeyID produces and nothing else, so what an error
// repeats from a file off the network is sixteen hex digits at most.
func isKeyID(s string) bool {
	if len(s) != 16 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func appendOnce(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

func listed(ids []string) string {
	if len(ids) > maxListed {
		return strings.Join(ids[:maxListed], ", ") + fmt.Sprintf(" and %d more", len(ids)-maxListed)
	}
	return strings.Join(ids, ", ")
}
