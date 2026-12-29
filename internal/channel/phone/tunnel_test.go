package phone

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"testing"
)

// serveCloudflared stands in for the release this platform downloads.
func serveCloudflared(t *testing.T, file string, body []byte) (hits *int) {
	t.Helper()
	hits = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.URL.Path != "/"+cloudflaredTag+"/"+file {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	platform := runtime.GOOS + "/" + runtime.GOARCH
	releases, build := cloudflaredReleases, cloudflaredBuilds[platform]
	sum := sha256.Sum256(body)
	cloudflaredReleases = srv.URL + "/"
	cloudflaredBuilds[platform] = cloudflaredBuild{file, hex.EncodeToString(sum[:])}
	t.Cleanup(func() { cloudflaredReleases, cloudflaredBuilds[platform] = releases, build })
	return hits
}

func tgz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte(content))
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestCloudflaredIsFetchedOnceAndChecked(t *testing.T) {
	for name, c := range map[string]struct {
		file string
		body []byte
	}{
		"plain binary":  {"cloudflared-test", []byte("the program")},
		"macOS archive": {"cloudflared-test.tgz", tgz(t, "cloudflared", "the program")},
	} {
		t.Run(name, func(t *testing.T) {
			hits := serveCloudflared(t, c.file, c.body)
			home := t.TempDir()
			for range 2 {
				path, err := ensureCloudflared(context.Background(), home)
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := os.ReadFile(path); string(got) != "the program" {
					t.Errorf("%s holds %q", path, got)
				}
			}
			if *hits != 1 {
				t.Errorf("downloaded %d times, want once", *hits)
			}
			left, _ := filepath.Glob(filepath.Join(home, "engine", "cloudflared", cloudflaredTag, "*"))
			if len(left) != 1 {
				t.Errorf("the install left %v, want the program alone", left)
			}
		})
	}
}

// A download that is not what was pinned leaves nothing behind to be run.
func TestCloudflaredRefusesWhatItDidNotPin(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	for name, body := range map[string][]byte{"tampered": []byte("something else"), "wrong archive": nil} {
		t.Run(name, func(t *testing.T) {
			if body == nil {
				serveCloudflared(t, "cloudflared-test.tgz", tgz(t, "README", "no program here"))
			} else {
				serveCloudflared(t, "cloudflared-test", body)
				cloudflaredBuilds[platform] = cloudflaredBuild{"cloudflared-test", strings.Repeat("0", 64)}
			}
			home := t.TempDir()
			if path, err := ensureCloudflared(context.Background(), home); err == nil {
				t.Fatalf("installed %s from a download that is not cloudflared", path)
			}
			left, _ := filepath.Glob(filepath.Join(home, "engine", "cloudflared", cloudflaredTag, "*"))
			if len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

func TestEveryReleasedPlatformHasACloudflared(t *testing.T) {
	for _, platform := range []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64"} {
		if len(cloudflaredBuilds[platform].sum) != 64 {
			t.Errorf("%s has no pinned cloudflared", platform)
		}
	}
}

// The shell gets a cloudflared it can find, and never one that restarts
// itself under another hostname.
func TestTunnelEnv(t *testing.T) {
	realLook, realInstall := lookPath, installTunnel
	t.Cleanup(func() { lookPath, installTunnel = realLook, realInstall })
	missing := func(string) (string, error) { return "", errors.New("not found") }
	quick, off := Config{Tunnel: "quick"}, false

	lookPath = missing
	installTunnel = func(_ context.Context, home string) (string, error) {
		return filepath.Join(home, "bin", "cloudflared"), nil
	}
	env, err := tunnelEnv(context.Background(), quick, "/factor")
	want := "PATH=" + filepath.Join("/factor", "bin") + string(os.PathListSeparator)
	if err != nil || len(env) != 2 || env[0] != "NO_AUTOUPDATE=true" || !strings.HasPrefix(env[1], want) {
		t.Errorf("env = %v, %v; want the managed build first on PATH", env, err)
	}
	if env, err := tunnelEnv(context.Background(), Config{Tunnel: "none"}, "/factor"); err != nil || env != nil {
		t.Errorf("a webhook_url of the user's own needs no tunnel, got %v, %v", env, err)
	}
	if _, err := tunnelEnv(context.Background(), Config{Tunnel: "quick", AutoInstall: &off}, "/factor"); err == nil {
		t.Error("with installs off a missing cloudflared has to be said")
	}
	installTunnel = func(context.Context, string) (string, error) { return "", errors.New("offline") }
	if _, err := tunnelEnv(context.Background(), quick, "/factor"); err == nil {
		t.Error("a failed download has to be said")
	}

	lookPath = func(string) (string, error) { return "/usr/bin/cloudflared", nil }
	if env, err := tunnelEnv(context.Background(), quick, "/factor"); err != nil || len(env) != 1 {
		t.Errorf("the machine's own cloudflared should be used as it is, got %v, %v", env, err)
	}
}
