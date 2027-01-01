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
	"github.com/rogpeppe/go-internal/robustio"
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
// one sitting in ~/.local/bin. So the official build is fetched into Factor's
// engine directory, checked against the release's own checksums, checked
// again by running it, and handed to mpv by path. The standalone build comes
// first, since it needs nothing installed; where it will not run — an old CPU
// or C library — the Python build, which needs only a python3, takes its
// place.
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
	assets   []string // the release files to try here, best first; none where nothing runs
	// probe proves a downloaded build runs here; a seam for the tests.
	probe  func(ctx context.Context, path string) error
	mu     sync.Mutex
	failed time.Time // when the last fetch failed
}

func newExtractor(home string) *extractor {
	return &extractor{dir: filepath.Join(home, "engine", "yt-dlp"), releases: ytdlpReleases,
		assets: ytdlpAssets(runtime.GOOS, runtime.GOARCH, musl()), probe: probeVersion}
}

// path is where the managed build lives, whether or not it is there yet.
func (e *extractor) path() string {
	name := "yt-dlp"
	if len(e.assets) > 0 && strings.HasSuffix(e.assets[0], ".exe") {
		name += ".exe"
	}
	return filepath.Join(e.dir, name)
}

// installed is the managed build's path, or "" before one has been fetched,
// in which case mpv falls back to whatever yt-dlp the machine has.
func (e *extractor) installed() string {
	if e == nil || len(e.assets) == 0 {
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

// rejected lists the builds that were downloaded and would not run here, one
// "<tag> <file>" a line, so none is downloaded again: only a newer release is
// tried.
func (e *extractor) rejected() string { return filepath.Join(e.dir, "rejected") }

func (e *extractor) wasRejected(tag, asset string) bool {
	data, _ := os.ReadFile(e.rejected())
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == tag+" "+asset {
			return true
		}
	}
	return false
}

func (e *extractor) reject(tag, asset string) {
	f, err := os.OpenFile(e.rejected(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", tag, asset)
}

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
	if e == nil || len(e.assets) == 0 {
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
	latest, err := upgrade.LatestAsset(ctx, ytdlpProject, e.releases, ytdlpSums, e.assets[0])
	if err != nil {
		return err
	}
	if have, err := os.ReadFile(e.stamp()); err == nil && e.installed() != "" &&
		strings.TrimSpace(string(have)) == latest.Tag {
		now := time.Now()
		return os.Chtimes(e.stamp(), now, now)
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	var refused []string
	for i, asset := range e.assets {
		rel := latest
		if i > 0 {
			if rel, err = upgrade.LatestAsset(ctx, ytdlpProject, e.releases, ytdlpSums, asset); err != nil {
				return err
			}
		}
		if e.wasRejected(rel.Tag, asset) {
			refused = append(refused, asset+" "+rel.Tag+" did not run here before")
			continue
		}
		ran, err := e.install(ctx, rel)
		if err == nil {
			slog.Info("media: yt-dlp installed", "version", rel.Tag, "build", asset, "path", e.path())
			return os.WriteFile(e.stamp(), []byte(rel.Tag+"\n"), 0o644)
		}
		// A build stopped halfway through its check has not failed it.
		if !ran || ctx.Err() != nil {
			return err
		}
		e.reject(rel.Tag, asset)
		refused = append(refused, asset+" "+rel.Tag+": "+err.Error())
	}
	return fmt.Errorf("no yt-dlp build runs on this machine (%s); waiting for a newer release", strings.Join(refused, "; "))
}

// install puts one release file in place once it has run here, and reports
// whether it got as far as running: a build this CPU or C library cannot
// execute must not take the place of one that works. It is staged beside
// the build it replaces, so the swap is a rename.
func (e *extractor) install(ctx context.Context, rel upgrade.Asset) (ran bool, err error) {
	staged := e.path() + ".new"
	defer func() { _ = os.Remove(staged) }()
	if err := upgrade.FetchAsset(ctx, ytdlpProject, rel, staged, 0o755); err != nil {
		return false, err
	}
	if err := e.probe(ctx, staged); err != nil {
		return true, err
	}
	return true, robustio.Rename(staged, e.path())
}

// keepCurrent checks for a new release once a day for as long as ctx lives.
func (e *extractor) keepCurrent(ctx context.Context) {
	if e == nil || len(e.assets) == 0 {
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

// ytdlpAssets are the builds of yt-dlp to try on a platform, best first: the
// standalone one, which carries its own Python, then the Python build — a
// zip with a python3 shebang — wherever a python3 can run it. Windows has no
// python3 to fall back on.
func ytdlpAssets(goos, goarch string, musl bool) []string {
	standalone := map[string]string{
		"linux/amd64":   "yt-dlp_linux",
		"linux/arm64":   "yt-dlp_linux_aarch64",
		"darwin/amd64":  "yt-dlp_macos",
		"darwin/arm64":  "yt-dlp_macos",
		"windows/amd64": "yt-dlp.exe",
		"windows/arm64": "yt-dlp_arm64.exe",
		"windows/386":   "yt-dlp_x86.exe",
	}[goos+"/"+goarch]
	if musl && standalone != "" {
		standalone = strings.Replace(standalone, "_linux", "_musllinux", 1)
	}
	if goos == "windows" {
		if standalone == "" {
			return nil
		}
		return []string{standalone}
	}
	if standalone == "" {
		return []string{"yt-dlp"}
	}
	return []string{standalone, "yt-dlp"}
}

// musl reports a Linux whose C library is musl, which the glibc build of
// yt-dlp cannot start on.
func musl() bool {
	matches, _ := filepath.Glob("/lib/ld-musl-*.so.1")
	return len(matches) > 0
}
