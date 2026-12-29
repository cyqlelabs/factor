package upgrade

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/upgrade/releasesig"
)

// shippedKeys is what keys.go pins in this build. Every test here starts from
// a build that pins nothing, which is what the rest of the package's tests
// were written against, and the ones about signing pin a key of their own —
// so pinning the real key is the one-line change it is meant to be, rather
// than one that fails every test serving an unsigned fake release.
var shippedKeys = releaseKeys

func TestMain(m *testing.M) {
	releaseKeys = nil
	// A release check caches its answer under the home. Left at the real one, a
	// test run told the Factor installed here that v9.9.9 was out.
	home, err := os.MkdirTemp("", "factor-upgrade-test")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("FACTOR_HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// A malformed key in a shipped build refuses every release, with no signed
// way out of it, so the list is checked here rather than discovered there.
func TestPinnedReleaseKeysParse(t *testing.T) {
	ring, err := releasesig.ParseKeyring(shippedKeys)
	if err != nil {
		t.Fatalf("internal/upgrade/keys.go pins a key no build could use: %v", err)
	}
	if len(ring) != len(shippedKeys) {
		t.Fatalf("%d keys pinned, %d parsed", len(shippedKeys), len(ring))
	}
	if got := ReleaseKeys(); len(got) != len(shippedKeys) {
		t.Fatalf("ReleaseKeys() = %v, want what keys.go pins", got)
	}
}

// pinKey makes a release key, pins it for the length of the test, and
// returns its private half.
func pinKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	prev := releaseKeys
	releaseKeys = []releasesig.PublicKey{releasesig.Encode(pub)}
	t.Cleanup(func() { releaseKeys = prev })
	return priv
}

func keyID(priv ed25519.PrivateKey) string {
	return releasesig.KeyID(priv.Public().(ed25519.PublicKey))
}

func signSums(t *testing.T, priv ed25519.PrivateKey, tag, sums string) string {
	t.Helper()
	line, err := releasesig.Sign(priv, tag, sumsName, []byte(sums))
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func sumsOf(binary []byte) string { return fmt.Sprintf("%s  %s\n", sha256hex(binary), AssetName()) }

func TestApplyInstallsASignedRelease(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	priv := pinKey(t)
	build := []byte("the new build")
	sums := sumsOf(build)
	release{tag: "v0.4.0", binary: build, sums: sums, sig: signSums(t, priv, "v0.4.0", sums)}.start(t)
	exe := stageBinary(t, "the old build")

	rel, err := Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Signer != keyID(priv) || rel.Sum != sha256hex(build) {
		t.Fatalf("release = %+v, want it signed by %s", rel, keyID(priv))
	}
	var steps []string
	if _, err := Apply(context.Background(), rel, func(f string, a ...any) {
		steps = append(steps, fmt.Sprintf(f, a...))
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "the new build" {
		t.Errorf("binary content = %q", got)
	}
	if len(steps) == 0 || !strings.Contains(steps[0], keyID(priv)) {
		t.Errorf("progress = %v, want it to say which key signed the release", steps)
	}

	// The tool installs it the same way.
	stageBinary(t, "the old build")
	res := (&Tool{Current: "v0.3.0"}).Execute(context.Background(), map[string]any{"action": "install", "component": "factor"})
	if res.IsError || !strings.Contains(res.ForLLM, "Installed factor v0.4.0") {
		t.Fatalf("result = %+v", res)
	}
}

// Every way a release can fail its signature ends the same way: refused
// before the binary is downloaded, the running one untouched, and a sentence
// that says so — to the CLI's user through the error, and to the model
// through the tool, which is also told not to fetch the release some other
// way.
func TestARefusedReleaseChangesNothing(t *testing.T) {
	build := []byte("the new build")
	evil := []byte("somebody else's build")

	cases := []struct {
		name string
		// serve returns the SHA256SUMS and SHA256SUMS.sig to publish and
		// the binary behind them, given the key this build pins.
		serve func(t *testing.T, pinned ed25519.PrivateKey) (sums, sig string, binary []byte)
		want  string
	}{
		{"no signature published", func(t *testing.T, _ ed25519.PrivateKey) (string, string, []byte) {
			return sumsOf(build), "", build
		}, "is unsigned: it publishes no SHA256SUMS.sig"},
		{"a signature file with nothing in it", func(t *testing.T, _ ed25519.PrivateKey) (string, string, []byte) {
			return sumsOf(build), "\n", build
		}, "is unsigned"},
		{"the binary and its checksum swapped after signing", func(t *testing.T, pinned ed25519.PrivateKey) (string, string, []byte) {
			return sumsOf(evil), signSums(t, pinned, "v0.4.0", sumsOf(build)), evil
		}, "is incorrectly signed"},
		{"signed by a key this build does not pin", func(t *testing.T, _ ed25519.PrivateKey) (string, string, []byte) {
			_, stranger, _ := ed25519.GenerateKey(rand.Reader)
			return sumsOf(evil), signSums(t, stranger, "v0.4.0", sumsOf(evil)), evil
		}, "signed only by keys this build does not trust"},
		{"an older release's genuine signature replayed under a new tag", func(t *testing.T, pinned ed25519.PrivateKey) (string, string, []byte) {
			return sumsOf(build), signSums(t, pinned, "v0.2.0", sumsOf(build)), build
		}, "is incorrectly signed"},
		{"a signature file too large to be one", func(t *testing.T, pinned ed25519.PrivateKey) (string, string, []byte) {
			return sumsOf(build), signSums(t, pinned, "v0.4.0", sumsOf(build)) + strings.Repeat("#", releasesig.MaxSize), build
		}, "larger than"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setPlatform(t, "linux", "amd64")
			pinned := pinKey(t)
			sums, sig, binary := c.serve(t, pinned)
			var binAsked atomic.Int32
			release{tag: "v0.4.0", binary: binary, sums: sums, sig: sig, binAsked: &binAsked}.start(t)
			exe := stageBinary(t, "the old build")

			_, err := Latest(context.Background())
			var refused *SignatureError
			if !errors.As(err, &refused) || refused.Tag != "v0.4.0" {
				t.Fatalf("err = %v, want a refused signature", err)
			}
			for _, want := range []string{c.want, "release v0.4.0", "nothing was changed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to say %q", err, want)
				}
			}

			res := (&Tool{Current: "v0.3.0"}).Execute(context.Background(), map[string]any{"action": "install", "component": "factor"})
			if !res.IsError || !strings.Contains(res.ForLLM, c.want) || !strings.Contains(res.ForLLM, "any other way") {
				t.Errorf("tool result = %+v", res)
			}

			if got, _ := os.ReadFile(exe); string(got) != "the old build" {
				t.Errorf("the running binary was replaced: %q", got)
			}
			if _, err := os.Stat(exe + ".new"); err == nil {
				t.Error("a download was staged")
			}
			if n := binAsked.Load(); n != 0 {
				t.Errorf("the binary was requested %d times for a release that was refused", n)
			}
		})
	}
}

// Only a release that answers "no such file" is unsigned. A signature that
// cannot be fetched says nothing about the release, and calling it unsigned
// would send somebody looking for a forgery that is not there.
func TestASignatureThatCannotBeFetchedIsNotCalledUnsigned(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	pinKey(t)
	base, mux := release{tag: "v0.4.0", binary: []byte("x"), sums: sumsOf([]byte("x"))}.start(t)
	mux.HandleFunc("/throttled/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, base+"/throttled/releases/tag/v0.4.0", http.StatusFound)
	})
	mux.HandleFunc("/throttled/releases/download/v0.4.0/"+sumsName, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, sumsOf([]byte("x")))
	})
	mux.HandleFunc("/throttled/releases/download/v0.4.0/"+sigName, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	prev := releasesURL
	releasesURL = base + "/throttled/releases"
	t.Cleanup(func() { releasesURL = prev })

	_, err := Latest(context.Background())
	var refused *SignatureError
	if err == nil || errors.As(err, &refused) {
		t.Fatalf("err = %v, want a failed fetch rather than a refusal", err)
	}
	if !strings.Contains(err.Error(), "fetching the SHA256SUMS.sig") || !strings.Contains(err.Error(), "rate-limiting") {
		t.Errorf("err = %v", err)
	}
}

// A build that pins no key behaves exactly as it did before signing existed —
// down to not asking for a signature at all, so a lookup costs what it did.
func TestABuildPinningNoKeyNeitherAsksNorRefuses(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	prev := releaseKeys
	releaseKeys = nil
	t.Cleanup(func() { releaseKeys = prev })
	var sigAsked atomic.Int32
	release{tag: "v0.4.0", binary: []byte("the new build"), sigAsked: &sigAsked}.start(t)
	exe := stageBinary(t, "the old build")

	rel, err := Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Signer != "" {
		t.Errorf("signer = %q from a build that pins nothing", rel.Signer)
	}
	if _, err := Apply(context.Background(), rel, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(exe); string(got) != "the new build" {
		t.Errorf("binary content = %q", got)
	}
	if n := sigAsked.Load(); n != 0 {
		t.Errorf("asked for the signature %d times; a build pinning nothing should not ask", n)
	}
}

// Latest only resolves a release a pinned key vouched for, so one that names
// no such key was put together some other way, and Apply refuses it the way
// it refuses one without a checksum.
func TestApplyRefusesAReleaseNoPinnedKeySigned(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	priv := pinKey(t)
	var binAsked atomic.Int32
	release{tag: "v0.4.0", binary: []byte("the new build"), binAsked: &binAsked}.start(t)
	exe := stageBinary(t, "the old build")

	rel := Release{
		Version: "v0.4.0",
		Asset:   AssetName(),
		URL:     releasesURL + "/download/v0.4.0/" + AssetName(),
		Sum:     sha256hex([]byte("the new build")),
	}
	for _, signer := range []string{"", "0123456789abcdef"} {
		rel.Signer = signer
		_, err := Apply(context.Background(), rel, nil)
		var refused *SignatureError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), "never checked") {
			t.Errorf("signer %q: err = %v, want a refusal", signer, err)
		}
	}
	if got, _ := os.ReadFile(exe); string(got) != "the old build" || binAsked.Load() != 0 {
		t.Errorf("binary content = %q after %d downloads", got, binAsked.Load())
	}

	rel.Signer = keyID(priv)
	if _, err := Apply(context.Background(), rel, nil); err != nil {
		t.Fatalf("a release signed by the pinned key: %v", err)
	}
}

// A pinned key that cannot be read is still a statement that releases must be
// signed, so it fails closed rather than falling back to trusting SHA256SUMS.
func TestAMalformedPinnedKeyFailsClosed(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	priv := pinKey(t)
	sums := sumsOf([]byte("x"))
	release{tag: "v0.4.0", binary: []byte("x"), sums: sums, sig: signSums(t, priv, "v0.4.0", sums)}.start(t)
	releaseKeys = []releasesig.PublicKey{{ID: "0123456789abcdef", Key: "not a key"}}

	_, err := Latest(context.Background())
	var refused *SignatureError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v, want a refusal naming the malformed key", err)
	}
	if err := vouched(Release{Version: "v0.4.0", Signer: keyID(priv)}); err == nil {
		t.Error("a release was vouched for by a keyring that does not parse")
	}
}

// The watcher announces only what this build would install, and the release
// it refused is named in the log rather than in the chat.
func TestWatchDoesNotAnnounceAnUnsignedRelease(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	pinKey(t)
	release{tag: "v0.4.0", binary: []byte("x")}.start(t)
	var logged lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	seen := watching(t, 10*time.Millisecond, "v0.3.0")
	select {
	case rel := <-seen:
		t.Fatalf("announced %q, which this build refuses to install", rel.Version)
	case <-time.After(100 * time.Millisecond):
	}
	if got := logged.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "version=v0.4.0") {
		t.Errorf("log = %q, want a warning naming the refused release", got)
	}
}

// lockedBuffer is written by the watcher's goroutine and read by the test's.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A cached answer from before this build pinned a key names a release nobody
// checked the way this build would, so it is no cache.
func TestTheReleaseCacheRemembersWhoSigned(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	setPlatform(t, "linux", "amd64")
	unsigned := Release{Version: "v0.4.0", Asset: AssetName(), URL: "https://example/x", Sum: "abc"}
	saveReleaseCache(releaseCache{Checked: time.Now(), Release: unsigned})
	if _, ok := loadReleaseCache(); !ok {
		t.Fatal("a build pinning nothing should use the cache")
	}

	priv := pinKey(t)
	if _, ok := loadReleaseCache(); ok {
		t.Error("a cache with no signer was used by a build that pins a key")
	}
	signed := unsigned
	signed.Signer = keyID(priv)
	saveReleaseCache(releaseCache{Checked: time.Now(), Release: signed})
	if c, ok := loadReleaseCache(); !ok || c.Release.Signer != keyID(priv) {
		t.Errorf("cache = %+v, %v", c, ok)
	}
}

func TestOversizedChecksumListIsRefused(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	release{tag: "v0.4.0", binary: []byte("x"), sums: sumsOf([]byte("x")) + strings.Repeat("#", maxSums)}.start(t)
	if _, err := Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want an oversized list refused", err)
	}
}

// Factor's key vouches for Factor's releases alone. The tools kept current
// beside it (yt-dlp) publish no such signature and never will, so pinning a
// key must not stop them updating — nor cost them a request for a file they
// do not have.
func TestOtherProjectsAssetsAreNotAskedForFactorsSignature(t *testing.T) {
	pinKey(t)
	payload := []byte("a tool's build")
	var sigAsked atomic.Int32
	base, mux := release{tag: "v0.4.0", binary: []byte("x")}.start(t)
	mux.HandleFunc("/tool/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, base+"/tool/releases/tag/2026.12.01", http.StatusFound)
	})
	mux.HandleFunc("/tool/releases/download/2026.12.01/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/tool/releases/download/2026.12.01/") {
		case "SUMS":
			fmt.Fprintf(w, "%s  tool\n", sha256hex(payload))
		case "SUMS.sig", sigName:
			sigAsked.Add(1)
			http.NotFound(w, r)
		default:
			w.Write(payload)
		}
	})

	asset, err := LatestAsset(context.Background(), "tool", base+"/tool/releases", "SUMS", "tool")
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir() + "/tool"
	if err := FetchAsset(context.Background(), "tool", asset, dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != string(payload) {
		t.Errorf("fetched %q", got)
	}
	if n := sigAsked.Load(); n != 0 {
		t.Errorf("asked another project for a signature %d times", n)
	}
	if _, err := LatestAsset(context.Background(), "tool", base+"/tool/releases", "SUMS", "absent"); err == nil {
		t.Error("an asset the release does not list resolved")
	}
}

// Callers tell the kinds of refusal apart through the error chain.
func TestASignatureErrorUnwrapsToItsCause(t *testing.T) {
	setPlatform(t, "linux", "amd64")
	pinKey(t)
	release{tag: "v0.4.0", binary: []byte("x")}.start(t)
	if _, err := Latest(context.Background()); !errors.Is(err, releasesig.ErrNoSignature) {
		t.Fatalf("err = %v, want it to unwrap to ErrNoSignature", err)
	}
}
