package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/upgrade"
)

// The extractor is the yt-dlp mpv resolves YouTube, Bandcamp and SoundCloud
// pages through, and Factor keeps its own rather than taking the machine's.
//
// It has to: YouTube changes what it serves often enough that a yt-dlp a few
// months old resolves a page and then has every stream refused with a 403. The
// distribution's package is that old by the time it ships — Ubuntu's was eight
// months behind on the desktop where "put some music on YouTube Music" failed
// twice in a row — and mpv takes whichever yt-dlp comes first on PATH, which
// for a gateway started by systemd is the distribution's, even with a current
// one sitting in ~/.local/bin. So the official standalone build is fetched
// into Factor's engine directory, checked against the release's own
// checksums, checked again by running it, and handed to mpv by path.
const (
	ytdlpProject  = "yt-dlp"
	ytdlpReleases = "https://github.com/yt-dlp/yt-dlp/releases"
	ytdlpSums     = "SHA2-256SUMS"
	// extractorCheckEvery is how often a running gateway asks whether a new
	// yt-dlp is out: one redirect a day, which is about how fast its
	// releases follow YouTube's changes.
	extractorCheckEvery = 24 * time.Hour
	// extractorProbe bounds the run that proves a downloaded build works on
	// this machine. The standalone build unpacks itself on every start.
	extractorProbe = time.Minute
	// extractorRetry is how long a failed fetch waits before it is tried
	// again, instead of costing every spawn of the player a lookup that
	// times out where GitHub cannot be reached.
	extractorRetry = time.Hour
)

type extractor struct {
	dir      string
	releases string
	asset    string // the release file this machine runs; "" when none does
	// probe proves a downloaded build runs here; a seam for the tests.
	probe  func(ctx context.Context, path string) error
	mu     sync.Mutex
	failed time.Time // when the last fetch failed
}

func newExtractor(home string) *extractor {
	return &extractor{dir: filepath.Join(home, "engine", "yt-dlp"), releases: ytdlpReleases,
		asset: ytdlpAsset(runtime.GOOS, runtime.GOARCH, musl()), probe: probeVersion}
}

// path is where the managed build lives, whether or not it is there yet.
func (e *extractor) path() string {
	name := "yt-dlp"
	if strings.HasSuffix(e.asset, ".exe") {
		name += ".exe"
	}
	return filepath.Join(e.dir, name)
}

// installed is the managed build's path, or "" before one has been fetched,
// in which case mpv falls back to whatever yt-dlp the machine has.
func (e *extractor) installed() string {
	if e == nil || e.asset == "" {
		return ""
	}
	if info, err := os.Stat(e.path()); err != nil || info.IsDir() {
		return ""
	}
	return e.path()
}

// stamp records the release installed; its modification time is when that
// was last confirmed to be the newest.
func (e *extractor) stamp() string { return filepath.Join(e.dir, "version") }

// rejected records a release that was downloaded and would not run here, so
// it is not downloaded again: only a newer one is tried.
func (e *extractor) rejected() string { return filepath.Join(e.dir, "rejected") }

// due reports whether the installed build is missing or unconfirmed for
// longer than age.
func (e *extractor) due(age time.Duration) bool {
	info, err := os.Stat(e.stamp())
	return e.installed() == "" || err != nil || time.Since(info.ModTime()) >= age
}

// ensure brings the managed build up to the newest release when it is missing
// or has not been checked within age. It never removes a working build: a
// failed check or download leaves the one in place.
func (e *extractor) ensure(ctx context.Context, age time.Duration) (err error) {
	if e == nil || e.asset == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.due(age) || time.Since(e.failed) < extractorRetry {
		return nil
	}
	defer func() {
		if err != nil {
			e.failed = time.Now()
		}
	}()
	rel, err := upgrade.LatestAsset(ctx, ytdlpProject, e.releases, ytdlpSums, e.asset)
	if err != nil {
		return err
	}
	if bad, _ := os.ReadFile(e.rejected()); strings.TrimSpace(string(bad)) == rel.Tag {
		return fmt.Errorf("yt-dlp %s does not run on this machine; waiting for a newer release", rel.Tag)
	}
	if have, err := os.ReadFile(e.stamp()); err == nil && e.installed() != "" &&
		strings.TrimSpace(string(have)) == rel.Tag {
		now := time.Now()
		return os.Chtimes(e.stamp(), now, now)
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	// Staged beside the build it replaces, so the swap is a rename, and only
	// once it has run here: a build this CPU or libc cannot execute must not
	// take the place of one that works.
	staged := e.path() + ".new"
	defer func() { _ = os.Remove(staged) }()
	if err := upgrade.FetchAsset(ctx, ytdlpProject, rel, staged, 0o755); err != nil {
		return err
	}
	if err := e.probe(ctx, staged); err != nil {
		_ = os.WriteFile(e.rejected(), []byte(rel.Tag+"\n"), 0o644)
		return fmt.Errorf("yt-dlp %s does not run on this machine: %w", rel.Tag, err)
	}
	if err := os.Rename(staged, e.path()); err != nil {
		return err
	}
	slog.Info("media: yt-dlp installed", "version", rel.Tag, "path", e.path())
	return os.WriteFile(e.stamp(), []byte(rel.Tag+"\n"), 0o644)
}

// keepCurrent checks for a new release once a day for as long as ctx lives.
func (e *extractor) keepCurrent(ctx context.Context) {
	if e == nil || e.asset == "" {
		return
	}
	tick := time.NewTicker(extractorCheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := e.ensure(ctx, extractorCheckEvery); err != nil {
				slog.Warn("media: yt-dlp could not be updated", "error", err)
			}
		}
	}
}

func probeVersion(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, extractorProbe)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return errors.New(firstLine(string(out), err))
	}
	return nil
}

// ytdlpAsset is the standalone build of yt-dlp for a platform: one that
// carries its own Python, so nothing else has to be installed for it. "" for
// a platform with no such build, where mpv keeps finding its own.
func ytdlpAsset(goos, goarch string, musl bool) string {
	switch goos + "/" + goarch {
	case "linux/amd64":
		if musl {
			return "yt-dlp_musllinux"
		}
		return "yt-dlp_linux"
	case "linux/arm64":
		if musl {
			return "yt-dlp_musllinux_aarch64"
		}
		return "yt-dlp_linux_aarch64"
	case "darwin/amd64", "darwin/arm64":
		return "yt-dlp_macos"
	case "windows/amd64":
		return "yt-dlp.exe"
	case "windows/arm64":
		return "yt-dlp_arm64.exe"
	case "windows/386":
		return "yt-dlp_x86.exe"
	}
	return ""
}

// musl reports a Linux whose C library is musl, which the glibc build of
// yt-dlp cannot start on.
func musl() bool {
	matches, _ := filepath.Glob("/lib/ld-musl-*.so.1")
	return len(matches) > 0
}
