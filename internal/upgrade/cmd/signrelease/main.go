// Command signrelease makes, uses and checks the key that signs Factor's
// releases. It is the maintainer's tool, run offline from a checkout — never
// in CI, which is the point of the key: the workflow can publish a release,
// and a stolen workflow token can publish one too, but neither holds the key
// every build pinning it checks a release against. It is not linked into the
// factor binary.
//
//	go run ./internal/upgrade/cmd/signrelease keygen -out factor-release.key
//	go run ./internal/upgrade/cmd/signrelease sign -key factor-release.key -tag v1.2.3 SHA256SUMS
//	go run ./internal/upgrade/cmd/signrelease verify -tag v1.2.3 SHA256SUMS
//
// `make sign-release` runs the last two against a published release and
// uploads the result. The format is internal/upgrade/releasesig's.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/upgrade"
	"github.com/cyqlelabs/factor/internal/upgrade/releasesig"
)

const (
	// maxSums is the bound `factor upgrade` reads a checksum list under. A
	// list past it would be signed here and refused there.
	maxSums = 1 << 20
	// maxKeyFile bounds a private key file; a PEM Ed25519 key is 119 bytes.
	maxKeyFile = 64 << 10
)

// pinnedKeys is what verify checks against when no key is named: the keys
// the binaries built from this checkout will trust.
var pinnedKeys = upgrade.ReleaseKeys

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const usage = `usage: go run ./internal/upgrade/cmd/signrelease <command> [flags]

  keygen [-out factor-release.key]
      make a release key: write the private half (mode 0600, never over an
      existing file) and print the line that pins the public half
  sign -key FILE [-key FILE]... -tag vX.Y.Z [-name SHA256SUMS] [-out FILE] SUMS
      sign a release's checksum list, writing SUMS.sig; repeat -key to sign
      with an outgoing and an incoming key while rotating
  verify -tag vX.Y.Z [-name SHA256SUMS] [-sig FILE] [-pub BASE64]... [-key FILE]... SUMS
      check SUMS.sig against the keys internal/upgrade/keys.go pins, or
      against the keys named with -pub or -key
`

// usageError is a command line that asked for nothing runnable, which exits
// 2 like the flag package's own refusals rather than 1 like a failed check.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = keygen(args[1:], stdout, stderr)
	case "sign":
		err = sign(args[1:], stdout, stderr)
	case "verify":
		err = verify(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "signrelease: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	var bad usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &bad):
		fmt.Fprintf(stderr, "signrelease %s: %v\n\n%s", args[0], err, usage)
		return 2
	default:
		fmt.Fprintf(stderr, "signrelease %s: %v\n", args[0], err)
		return 1
	}
}

// keyFiles is a flag that may be given more than once.
type keyFiles []string

func (k *keyFiles) String() string     { return strings.Join(*k, ",") }
func (k *keyFiles) Set(v string) error { *k = append(*k, v); return nil }

// parse reads a subcommand's flags and requires exactly args positional
// arguments after them.
func parse(fs *flag.FlagSet, args []string, positional int) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err.Error()}
	}
	if fs.NArg() != positional {
		return usageError{fmt.Sprintf("want %d file argument(s), got %d", positional, fs.NArg())}
	}
	return nil
}

func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func keygen(args []string, stdout, stderr io.Writer) error {
	fs := flags("keygen", stderr)
	out := fs.String("out", "factor-release.key", "where to write the private key")
	if err := parse(fs, args, 0); err != nil {
		return err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	if err := writeNew(*out, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return err
	}
	pinned := releasesig.Encode(pub)
	fmt.Fprintf(stdout, `Wrote the private key to %s, readable by you alone. Keep it offline and backed up:
whoever holds it can ship a binary every build pinning it will install, and
losing it leaves those builds no signed way forward.

Pin it by adding this line to releaseKeys in internal/upgrade/keys.go:

	{ID: %q, Key: %q}, // <who holds it>, since %s

The same public key as PEM, for checking a signature with OpenSSL:

%s`, *out, pinned.ID, pinned.Key, time.Now().Format("2006-01-02"),
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return nil
}

// writeNew writes a private key where nothing exists yet. Overwriting is
// refused outright: the file it would replace may be the only copy of a key
// shipped builds pin, and every one of them would refuse every release
// signed after it.
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists, and a release key is never overwritten; choose another -out", path)
		}
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

func sign(args []string, stdout, stderr io.Writer) error {
	fs := flags("sign", stderr)
	var keys keyFiles
	fs.Var(&keys, "key", "private key file; repeat to sign with several keys")
	tag := fs.String("tag", "", "the release tag the list is published under (required)")
	name := fs.String("name", "SHA256SUMS", "the asset name the list is published under")
	out := fs.String("out", "", "where to write the signature (default: the list's path plus .sig)")
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	if len(keys) == 0 || *tag == "" {
		return usageError{"-key and -tag are required"}
	}
	path := fs.Arg(0)
	content, err := readBounded(path, maxSums)
	if err != nil {
		return err
	}
	if err := checksumList(content); err != nil {
		return fmt.Errorf("%s does not look like a checksum list (%w), and a signature over the wrong file vouches for nothing", path, err)
	}

	var file strings.Builder
	ring := releasesig.Keyring{}
	for _, k := range keys {
		priv, err := loadPrivateKey(k, stderr)
		if err != nil {
			return err
		}
		pub, _ := priv.Public().(ed25519.PublicKey)
		id := releasesig.KeyID(pub)
		if _, dup := ring[id]; dup {
			continue
		}
		line, err := releasesig.Sign(priv, *tag, *name, content)
		if err != nil {
			return err
		}
		ring[id] = pub
		file.WriteString(line)
	}
	sig := []byte(file.String())
	// Every key's line is checked the way a build pinning that key alone
	// will check it, before anything is written for one to read.
	for _, id := range ring.IDs() {
		if _, err := releasesig.Verify(releasesig.Keyring{id: ring[id]}, *tag, *name, content, sig); err != nil {
			return fmt.Errorf("the signature just made %v", err)
		}
	}
	dest := *out
	if dest == "" {
		dest = path + ".sig"
	}
	if err := os.WriteFile(dest, sig, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "signed the %s of %s with key %s: %s\n", *name, *tag, strings.Join(ring.IDs(), ", "), dest)
	return nil
}

func verify(args []string, stdout, stderr io.Writer) error {
	fs := flags("verify", stderr)
	var pubs, keys keyFiles
	fs.Var(&pubs, "pub", "a public key to trust, base64 as keys.go pins it; repeatable")
	fs.Var(&keys, "key", "a private key file whose public half to trust; repeatable")
	tag := fs.String("tag", "", "the release tag the list is published under (required)")
	name := fs.String("name", "SHA256SUMS", "the asset name the list is published under")
	sigPath := fs.String("sig", "", "the signature file (default: the list's path plus .sig)")
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	if *tag == "" {
		return usageError{"-tag is required"}
	}
	path := fs.Arg(0)
	content, err := readBounded(path, maxSums)
	if err != nil {
		return err
	}
	if *sigPath == "" {
		*sigPath = path + ".sig"
	}
	sig, err := readBounded(*sigPath, releasesig.MaxSize)
	if err != nil {
		return err
	}

	var trusted []releasesig.PublicKey
	for _, p := range pubs {
		raw, err := base64.StdEncoding.DecodeString(p)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return usageError{fmt.Sprintf("-pub %q is not a base64 Ed25519 public key", p)}
		}
		trusted = append(trusted, releasesig.Encode(raw))
	}
	for _, k := range keys {
		priv, err := loadPrivateKey(k, stderr)
		if err != nil {
			return err
		}
		pub, _ := priv.Public().(ed25519.PublicKey)
		trusted = append(trusted, releasesig.Encode(pub))
	}
	source := "the keys named"
	if len(trusted) == 0 {
		trusted, source = pinnedKeys(), "the keys internal/upgrade/keys.go pins"
		if len(trusted) == 0 {
			return errors.New("internal/upgrade/keys.go pins no release key, so no build from this tree asks for a signature; pin the key first, or name one with -pub or -key")
		}
	}
	ring, err := releasesig.ParseKeyring(distinct(trusted))
	if err != nil {
		return err
	}
	id, err := releasesig.Verify(ring, *tag, *name, content, sig)
	if err != nil {
		return fmt.Errorf("the %s of %s %w (checked against %s)", *name, *tag, err, source)
	}
	fmt.Fprintf(stdout, "the %s of %s is signed with key %s, one of %s\n", *name, *tag, id, source)
	return nil
}

func distinct(keys []releasesig.PublicKey) []releasesig.PublicKey {
	seen := map[string]bool{}
	var out []releasesig.PublicKey
	for _, k := range keys {
		if !seen[k.ID] {
			seen[k.ID] = true
			out = append(out, k)
		}
	}
	return out
}

// checksumList refuses what `sha256sum` would not have written: signing the
// binary, or last release's notes, by mistake is the likeliest way to upload
// a signature no build can use.
func checksumList(data []byte) error {
	lines := 0
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 || len(f[0]) != 64 {
			return fmt.Errorf("line %q is not \"<sha256>  <file>\"", truncate(line))
		}
		if _, err := hex.DecodeString(f[0]); err != nil {
			return fmt.Errorf("line %q is not \"<sha256>  <file>\"", truncate(line))
		}
		lines++
	}
	if lines == 0 {
		return errors.New("it lists no files")
	}
	return nil
}

func truncate(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return data, nil
}

// loadPrivateKey reads a key keygen wrote: PKCS#8 in PEM, which is also
// what `openssl genpkey -algorithm ed25519` writes.
func loadPrivateKey(path string, stderr io.Writer) (ed25519.PrivateKey, error) {
	data, err := readBounded(path, maxKeyFile)
	if err != nil {
		return nil, err
	}
	// Said, not refused: the file is already exposed by the time this runs,
	// and refusing would only stop the signature, not the exposure. Windows
	// keeps access in ACLs the mode bits do not show.
	if info, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(stderr, "warning: %s can be read by other users (mode %04o); chmod 600 it\n", path, info.Mode().Perm())
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s is not a PEM private key", path)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s holds a %T, not an Ed25519 key", path, key)
	}
	return priv, nil
}
