//go:build linux

package desktop

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// isolatedBus is a session bus that starts no services: a stock one would
// activate the machine's real xdg-desktop-portal the first time the portal's
// name is called, which is a real screenshot of the developer's desktop.
const isolatedBus = `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>%s</listen>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>`

// portalBusFor starts a session bus of the test's own, so nothing here reaches
// the developer's real desktop.
func portalBusFor(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		if os.Getenv(requireLive) != "" {
			t.Fatal("dbus-daemon is not installed")
		}
		t.Skip("dbus-daemon is not installed")
	}
	dir := t.TempDir()
	addr := "unix:path=" + filepath.Join(dir, "bus")
	config := filepath.Join(dir, "bus.conf")
	if err := os.WriteFile(config, []byte(fmt.Sprintf(isolatedBus, addr)), 0o600); err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command("dbus-daemon", "--config-file="+config, "--nofork", "--nopidfile")
	daemon.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := daemon.Start(); err != nil {
		t.Fatalf("starting a session bus: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-daemon.Process.Pid, syscall.SIGKILL)
		_, _ = daemon.Process.Wait()
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "bus")); err == nil {
			return addr
		}
		if time.Now().After(deadline) {
			t.Fatal("the session bus never came up")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakePortal answers Screenshot the way xdg-desktop-portal does: a request
// object named after the caller and its token, and the answer as a Response
// signal on it — sent here before the call's own reply, the order a client
// that matched too late would miss.
type fakePortal struct {
	conn *dbus.Conn
	dir  string

	mu     sync.Mutex // the handler runs on the bus's goroutine
	code   uint32
	uri    string // answered instead of a fresh picture, when set
	mute   bool   // never answers
	closed []dbus.ObjectPath
	saved  string
}

// answer sets what the next request is answered with.
func (p *fakePortal) answer(code uint32, uri string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.code, p.uri = code, uri
}

type fakeRequest struct {
	p    *fakePortal
	path dbus.ObjectPath
}

func (r *fakeRequest) Close() *dbus.Error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	r.p.closed = append(r.p.closed, r.path)
	return nil
}

func (p *fakePortal) Screenshot(sender dbus.Sender, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	token, _ := opts["handle_token"].Value().(string)
	if interactive, _ := opts["interactive"].Value().(bool); interactive {
		return "", dbus.MakeFailedError(os.ErrInvalid)
	}
	path := dbus.ObjectPath(portalPath + "/request/" + strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_") + "/" + token)
	if err := p.conn.Export(&fakeRequest{p: p, path: path}, path, portalRequest); err != nil {
		return "", dbus.MakeFailedError(err)
	}
	p.mu.Lock()
	code, uri, mute := p.code, p.uri, p.mute
	p.mu.Unlock()
	if mute {
		return path, nil
	}
	if uri == "" {
		saved := filepath.Join(p.dir, "Screenshot-1.png")
		if err := writePNG(saved, screenAt(popup)); err != nil {
			return "", dbus.MakeFailedError(err)
		}
		p.mu.Lock()
		p.saved = saved
		p.mu.Unlock()
		uri = "file://" + saved
	}
	if err := p.conn.Emit(path, portalRequest+".Response", code, map[string]dbus.Variant{"uri": dbus.MakeVariant(uri)}); err != nil {
		return "", dbus.MakeFailedError(err)
	}
	return path, nil
}

func startFakePortal(t *testing.T, addr string, p *fakePortal) {
	t.Helper()
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	p.conn, p.dir = conn, t.TempDir()
	if err := conn.Export(p, portalPath, "org.freedesktop.portal.Screenshot"); err != nil {
		t.Fatal(err)
	}
	if reply, err := conn.RequestName(portalBus, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("taking the portal's name: %v %v", reply, err)
	}
}

func TestPortalScreenshotReadsAndRemovesThePicture(t *testing.T) {
	addr := portalBusFor(t)
	p := &fakePortal{}
	startFakePortal(t, addr, p)
	img, err := portalScreenshot(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 640 || img.RGBAAt(140, 50) != (color.RGBA{255, 255, 255, 255}) {
		t.Errorf("the picture read back is not the one the portal wrote: %v", img.Bounds())
	}
	p.mu.Lock()
	saved := p.saved
	p.mu.Unlock()
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Errorf("the portal's file was left in the user's Pictures: %v", err)
	}
}

func TestPortalScreenshotRefusals(t *testing.T) {
	addr := portalBusFor(t)

	if _, err := portalScreenshot(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "no screenshot portal") {
		t.Errorf("a bus without a portal: %v", err)
	}

	p := &fakePortal{code: 1}
	startFakePortal(t, addr, p)
	if _, err := portalScreenshot(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "refused the screenshot (portal response 1)") {
		t.Errorf("a refused request: %v", err)
	}

	// A file the portal did not just write is the user's: it is neither
	// read as the screen nor removed.
	old := filepath.Join(t.TempDir(), "holiday.png")
	if err := writePNG(old, screenAt()); err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	p.answer(0, "file://"+old)
	if _, err := portalScreenshot(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "not a picture it just took") {
		t.Errorf("an old file: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the user's own file was removed: %v", err)
	}

	p.answer(0, "https://example.com/shot.png")
	if _, err := portalScreenshot(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "no file in its answer") {
		t.Errorf("an answer that is not a file: %v", err)
	}
}

// A request nobody answers — a desktop asking the user, who is not there — is
// given up on and withdrawn, so its dialog does not outlive the call.
func TestPortalScreenshotThatNeverAnswersIsWithdrawn(t *testing.T) {
	addr := portalBusFor(t)
	p := &fakePortal{mute: true}
	startFakePortal(t, addr, p)
	wait := portalWait
	portalWait = 100 * time.Millisecond
	t.Cleanup(func() { portalWait = wait })

	if _, err := portalScreenshot(context.Background(), addr); err == nil || !strings.Contains(err.Error(), "did not answer within") {
		t.Fatalf("an unanswered request: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := portalScreenshot(ctx, addr); err != context.Canceled {
		t.Fatalf("a cancelled request: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.closed) != 2 {
		t.Errorf("withdrawn %d of 2 unanswered requests", len(p.closed))
	}
}

// platformPortal finds the session bus the way the rest of the desktop does.
func TestPlatformPortalUsesTheSessionBus(t *testing.T) {
	addr := portalBusFor(t)
	startFakePortal(t, addr, &fakePortal{})
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)
	img, err := platformPortal(context.Background())
	if err != nil || img.Bounds() != image.Rect(0, 0, 640, 480) {
		t.Fatalf("platformPortal: %v %v", img, err)
	}
}
