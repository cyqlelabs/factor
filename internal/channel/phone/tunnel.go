package phone

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cyqlelabs/factor/internal/upgrade"
	"github.com/rogpeppe/go-internal/robustio"
)

// The carrier reaches a quick tunnel through cloudflared, which Patter runs
// but does not bring: without it on PATH the voice shell dies on every start.
// Factor therefore keeps its own, pinned like the Patter release that drives
// it. Cloudflare publishes its digests in the release notes rather than in a
// file, so they are pinned here with the tag.
const cloudflaredTag = "2026.12.2"

var cloudflaredReleases = "https://github.com/cloudflare/cloudflared/releases/download/"

type cloudflaredBuild struct{ file, sum string }

var cloudflaredBuilds = map[string]cloudflaredBuild{
	"linux/amd64":   {"cloudflared-linux-amd64", "758796d8fdea3c095a6899865e50a7a80b99d12d63a6e0e881ac14dcb1da51c2"},
	"linux/arm64":   {"cloudflared-linux-arm64", "4dcab96c353485a9b7f3919c2762f2875560553469460c821a696b6f16e2d947"},
	"linux/arm":     {"cloudflared-linux-arm", "e175a36a85d351d0eb2078bd1f7b7b1ce65330644ab85ce30849244f4eb60010"},
	"linux/386":     {"cloudflared-linux-386", "ebd67ce26bd6853563b4c1d54ab08f9a48dae125a5de07fd3274c9e1dccc85a2"},
	"darwin/amd64":  {"cloudflared-darwin-amd64.tgz", "f64432dc7b116f78f70853900cc2bb2fd8bc2d9b38acd704b23dcdce2cacfa97"},
	"darwin/arm64":  {"cloudflared-darwin-arm64.tgz", "9a01239dc2fbdb1af4b7ea7230db612069ae2e6a2ca4466ee70e18b04b7156e3"},
	"windows/amd64": {"cloudflared-windows-amd64.exe", "6957105acaf646bd45a85f651057bde93738a7124dc41d6324f8abfe530a7264"},
	"windows/386":   {"cloudflared-windows-386.exe", "017709a6d7e6bebb1e6691a0e856002a78ba1431531a31495ce85a04c69305b1"},
}

// installTunnel is ensureCloudflared behind a seam, so a test that starts the
// voice shell does not download forty megabytes to do it.
var installTunnel = ensureCloudflared

// tunnelEnv is what the voice shell's environment needs for its tunnel:
// cloudflared first on PATH, and its self-update off. That update restarts it
// once a day, and a quick tunnel that restarts comes back under another
// hostname, which the carrier is never told.
func tunnelEnv(ctx context.Context, cfg Config, home string) ([]string, error) {
	if cfg.Tunnel != "quick" {
		return nil, nil
	}
	env := []string{"NO_AUTOUPDATE=true"}
	if _, err := lookPath("cloudflared"); err == nil {
		return env, nil
	}
	if !cfg.autoInstall() {
		return nil, errors.New("the tunnel needs cloudflared, which is not installed, and channels.phone.auto_install is off")
	}
	path, err := installTunnel(ctx, home)
	if err != nil {
		return nil, err
	}
	return append(env, "PATH="+filepath.Dir(path)+string(os.PathListSeparator)+os.Getenv("PATH")), nil
}

// ensureCloudflared returns Factor's own cloudflared, fetching the pinned
// release when it is not there yet.
func ensureCloudflared(ctx context.Context, home string) (string, error) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	build, ok := cloudflaredBuilds[platform]
	if !ok {
		return "", fmt.Errorf("cloudflared publishes no build for %s; set channels.phone.tunnel to \"none\" and a webhook_url", platform)
	}
	path := filepath.Join(home, "engine", "cloudflared", cloudflaredTag, "cloudflared")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	slog.Info("the phone tunnel needs cloudflared; fetching it", "version", cloudflaredTag)

	download := path + ".new"
	defer func() { _ = os.Remove(download) }()
	asset := upgrade.Asset{Tag: cloudflaredTag, URL: cloudflaredReleases + cloudflaredTag + "/" + build.file, Sum: build.sum}
	if err := upgrade.FetchAsset(ctx, "cloudflared", asset, download, 0o755); err != nil {
		return "", err
	}
	program := download
	if strings.HasSuffix(build.file, ".tgz") {
		program = path + ".bin"
		defer func() { _ = os.Remove(program) }()
		if err := unpackCloudflared(download, program); err != nil {
			return "", fmt.Errorf("unpacking cloudflared: %w", err)
		}
	}
	if err := robustio.Rename(program, path); err != nil {
		return "", err
	}
	slog.Info("cloudflared installed", "version", cloudflaredTag, "path", path)
	return path, nil
}

// unpackCloudflared takes the one program out of the archive the macOS builds
// ship in.
func unpackCloudflared(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	for entries := tar.NewReader(gz); ; {
		entry, err := entries.Next()
		if err != nil {
			return err // io.EOF included: the program was not in there
		}
		if entry.Typeflag != tar.TypeReg || filepath.Base(entry.Name) != "cloudflared" {
			continue
		}
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		defer out.Close()
		// The archive's digest was checked, so its size is Cloudflare's to say.
		if _, err := io.Copy(out, entries); err != nil {
			return err
		}
		return out.Close()
	}
}
