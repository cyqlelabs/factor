package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// releaseServer stands in for GitHub: the latest-release redirect, the
// checksum index and the build, with the tag and the build swappable and
// every request counted by path.
type releaseServer struct {
	mu    sync.Mutex
	tag   string
	build []byte
	sum   string // overrides the build's real digest when set
	hits  map[string]int
}

func newReleaseServer(t *testing.T, tag, build string) (*releaseServer, string) {
	t.Helper()
	rs := &releaseServer{tag: tag, build: []byte(build), hits: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		rs.hits[r.URL.Path]++
		prefix := "/releases/download/" + rs.tag + "/"
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+rs.tag, http.StatusFound)
		case prefix + ytdlpSums:
			sum := rs.sum
			if sum == "" {
				d := sha256.Sum256(rs.build)
				sum = hex.EncodeToString(d[:])
			}
			python := sha256.Sum256([]byte("python build"))
			_, _ = w.Write([]byte("0000  yt-dlp.exe\n" + sum + "  yt-dlp_linux\n" +
				hex.EncodeToString(python[:]) + "  yt-dlp\n"))
		case prefix + "yt-dlp_linux":
			_, _ = w.Write(rs.build)
		case prefix + "yt-dlp":
			_, _ = w.Write([]byte("python build"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return rs, srv.URL + "/releases"
}

func (rs *releaseServer) set(tag, build string) {
	rs.mu.Lock()
	rs.tag, rs.build = tag, []byte(build)
	rs.mu.Unlock()
}

func (rs *releaseServer) count(suffix string) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	n := 0
	for path, c := range rs.hits {
		if strings.HasSuffix(path, suffix) {
			n += c
		}
	}
	return n
}

func testExtractor(t *testing.T, releases string) *extractor {
	t.Helper()
	return &extractor{dir: filepath.Join(t.TempDir(), "yt-dlp"), releases: releases, assets: []string{"yt-dlp_linux"},
		probe: func(context.Context, string) error { return nil }}
}

// The build is fetched once, checked against the release's own digest, and
// asked about again only once a day; a new release replaces it.
func TestExtractorInstallsAndKeepsCurrent(t *testing.T) {
	rs, releases := newReleaseServer(t, "2026.11.23", "build one")
	e := testExtractor(t, releases)
	ctx := context.Background()
	if e.installed() != "" {
		t.Fatal("installed before anything was fetched")
	}
	if err := e.ensure(ctx, extractorCheckEvery); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.installed()); string(got) != "build one" {
		t.Fatalf("installed %q", got)
	}
	if stamp, _ := os.ReadFile(e.stamp()); strings.TrimSpace(string(stamp)) != "2026.11.23" {
		t.Errorf("stamp = %q", stamp)
	}

	if err := e.ensure(ctx, extractorCheckEvery); err != nil {
		t.Fatal(err)
	}
	if n := rs.count("/latest"); n != 1 {
		t.Errorf("a build checked today was looked up again: %d lookups", n)
	}

	// Due again, same release: confirmed, not downloaded twice.
	if err := e.ensure(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n := rs.count("/yt-dlp_linux"); n != 1 {
		t.Errorf("an unchanged release was downloaded %d times", n)
	}

	rs.set("2026.12.01", "build two")
	if err := e.ensure(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.installed()); string(got) != "build two" {
		t.Errorf("after a new release: %q", got)
	}
}

// A build that fails its checksum or does not run here never takes the place
// of the one that works.
func TestExtractorKeepsTheWorkingBuild(t *testing.T) {
	rs, releases := newReleaseServer(t, "2026.11.23", "good build")
	e := testExtractor(t, releases)
	ctx := context.Background()
	if err := e.ensure(ctx, 0); err != nil {
		t.Fatal(err)
	}

	rs.set("2026.12.01", "tampered build")
	rs.mu.Lock()
	rs.sum = strings.Repeat("0", 64)
	rs.mu.Unlock()
	if err := e.ensure(ctx, 0); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("tampered build: %v", err)
	}

	rs.mu.Lock()
	rs.sum = ""
	rs.mu.Unlock()
	e.failed = time.Time{}
	e.probe = func(context.Context, string) error { return errors.New("Illegal instruction") }
	if err := e.ensure(ctx, 0); err == nil || !strings.Contains(err.Error(), "yt-dlp_linux 2026.12.01: Illegal instruction") {
		t.Errorf("build that cannot run: %v", err)
	}

	if got, _ := os.ReadFile(e.installed()); string(got) != "good build" {
		t.Errorf("the working build was replaced by %q", got)
	}
	if _, err := os.Stat(e.path() + ".new"); !os.IsNotExist(err) {
		t.Errorf("a staged build was left behind: %v", err)
	}
}

// A failed fetch is not repeated in front of every play, and a build that
// would not run here is not downloaded again; a newer release is.
func TestExtractorBacksOffAfterAFailure(t *testing.T) {
	rs, releases := newReleaseServer(t, "2026.11.23", "build")
	e := testExtractor(t, releases)
	e.probe = func(context.Context, string) error { return errors.New("Illegal instruction") }
	ctx := context.Background()
	if err := e.ensure(ctx, 0); err == nil {
		t.Fatal("a build that cannot run was installed")
	}
	if err := e.ensure(ctx, 0); err != nil || rs.count("/latest") != 1 {
		t.Errorf("retried at once: err = %v, lookups = %d", err, rs.count("/latest"))
	}

	e.failed = time.Time{}
	if err := e.ensure(ctx, 0); err == nil || !strings.Contains(err.Error(), "did not run here before") {
		t.Errorf("the rejected release: %v", err)
	}
	if n := rs.count("/yt-dlp_linux"); n != 1 {
		t.Errorf("a release that would not run was downloaded %d times", n)
	}

	e.failed = time.Time{}
	e.probe = func(context.Context, string) error { return nil }
	rs.set("2026.12.01", "fixed build")
	if err := e.ensure(ctx, 0); err != nil || e.installed() == "" {
		t.Errorf("the next release: err = %v, installed = %q", err, e.installed())
	}
}

// Where the standalone build will not run — the 2011 CPU Factor also lives
// on — the Python build takes its place.
func TestExtractorFallsBackToThePythonBuild(t *testing.T) {
	_, releases := newReleaseServer(t, "2026.11.23", "standalone build")
	e := testExtractor(t, releases)
	e.assets = []string{"yt-dlp_linux", "yt-dlp"}
	e.probe = func(_ context.Context, path string) error {
		if got, _ := os.ReadFile(path); string(got) == "standalone build" {
			return errors.New("Illegal instruction")
		}
		return nil
	}
	if err := e.ensure(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.installed()); string(got) != "python build" {
		t.Errorf("installed %q", got)
	}
	if !e.wasRejected("2026.11.23", "yt-dlp_linux") {
		t.Error("the standalone build that would not run was not remembered")
	}
}

// A platform with no build leaves mpv to find its own.
func TestExtractorWithoutABuildDoesNothing(t *testing.T) {
	e := &extractor{dir: t.TempDir()}
	if err := e.ensure(context.Background(), 0); err != nil || e.installed() != "" {
		t.Errorf("ensure = %v, installed = %q", err, e.installed())
	}
	var none *extractor
	if none.installed() != "" || none.ensure(context.Background(), 0) != nil {
		t.Error("a nil extractor should be inert")
	}
}

func TestYtdlpAssetsPerPlatform(t *testing.T) {
	for _, c := range []struct {
		goos, goarch string
		musl         bool
		want         string
	}{
		{"linux", "amd64", false, "yt-dlp_linux yt-dlp"},
		{"linux", "amd64", true, "yt-dlp_musllinux yt-dlp"},
		{"linux", "arm64", false, "yt-dlp_linux_aarch64 yt-dlp"},
		{"linux", "arm64", true, "yt-dlp_musllinux_aarch64 yt-dlp"},
		{"linux", "arm", false, "yt-dlp"},
		{"darwin", "arm64", false, "yt-dlp_macos yt-dlp"},
		{"windows", "amd64", false, "yt-dlp.exe"},
		{"windows", "arm64", false, "yt-dlp_arm64.exe"},
		{"windows", "386", false, "yt-dlp_x86.exe"},
		{"windows", "arm", false, ""},
		{"freebsd", "amd64", false, "yt-dlp"},
	} {
		if got := strings.Join(ytdlpAssets(c.goos, c.goarch, c.musl), " "); got != c.want {
			t.Errorf("%s/%s musl=%v: %q, want %q", c.goos, c.goarch, c.musl, got, c.want)
		}
	}
}

// The probe runs the build: one that exits non-zero is refused with what it
// printed.
func TestProbeVersionRunsTheBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts stand in for the build")
	}
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok")
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(ok, []byte("#!/bin/sh\necho 2026.11.23\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho 'Illegal instruction' >&2\nexit 132\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := probeVersion(context.Background(), ok); err != nil {
		t.Errorf("working build: %v", err)
	}
	if err := probeVersion(context.Background(), bad); err == nil || err.Error() != "Illegal instruction" {
		t.Errorf("broken build: %v", err)
	}
}

// mpv is pointed at the managed build by path, so the machine's PATH — a
// systemd one without ~/.local/bin, or a stale distribution package first on
// it — no longer decides which yt-dlp resolves YouTube.
func TestPlayerHandsMpvTheManagedYtdlp(t *testing.T) {
	p := newTestPlayer(t, nil)
	_, releases := newReleaseServer(t, "2026.11.23", "build")
	p.ytdl = testExtractor(t, releases)
	if _, err := p.Play(context.Background(), "https://radio.example/stream", false, origin); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	args := strings.Join(p.cmd.Args, " ")
	p.mu.Unlock()
	if want := "--script-opts-append=ytdl_hook-ytdl_path=" + p.ytdl.path(); !strings.Contains(args, want) {
		t.Errorf("mpv args = %s, want %s", args, want)
	}
}

// A build gone unchecked for a day is refreshed beside the play rather than
// in front of it.
func TestStaleExtractorIsRefreshedInTheBackground(t *testing.T) {
	rs, releases := newReleaseServer(t, "2026.11.23", "old")
	p := newTestPlayer(t, nil)
	p.ytdl = testExtractor(t, releases)
	if err := p.ytdl.ensure(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * extractorCheckEvery)
	if err := os.Chtimes(p.ytdl.stamp(), old, old); err != nil {
		t.Fatal(err)
	}
	rs.set("2026.12.01", "new")
	if _, err := p.Play(context.Background(), "https://radio.example/stream", false, origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		got, _ := os.ReadFile(p.ytdl.path())
		return string(got) == "new"
	})
}

// Stopping while a build is being checked leaves nothing writing behind it, and
// does not hold the interruption against the build.
func TestCloseEndsWhatWasProvisionedInTheBackground(t *testing.T) {
	_, releases := newReleaseServer(t, "2026.11.23", "good")
	p := newTestPlayer(t, nil)
	p.ytdl = testExtractor(t, releases)
	checking, checked := make(chan struct{}), false
	p.ytdl.probe = func(ctx context.Context, _ string) error {
		close(checking)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		checked = true
		return ctx.Err()
	}
	p.ProvisionInBackground(context.Background())
	<-checking
	p.Close()
	if !checked {
		t.Error("closed with the check still running")
	}
	if left, err := os.ReadDir(p.ytdl.dir); err != nil || len(left) > 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}
