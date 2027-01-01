//go:build linux || windows

package tray

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCanTrayNeedsASessionBus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows always runs a shell")
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	if canTray() {
		t.Error("no bus anywhere, yet canTray said yes")
	}

	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if canTray() {
		t.Error("an empty runtime dir has no bus to speak to")
	}

	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if !canTray() {
		t.Error("a runtime-dir bus socket was not accepted")
	}

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/0/bus")
	t.Setenv("XDG_RUNTIME_DIR", "")
	if !canTray() {
		t.Error("an advertised session bus was not accepted")
	}
}

func TestRunWithoutASessionReturnsAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows always shows a tray")
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", "")

	done := make(chan struct{})
	go func() {
		Run("test", func() []string { return nil }, func() {})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run blocked with no session to show a tray in")
	}
}

// raceDetector is whether the tests were built with it.
var raceDetector bool

func TestQuitEndsRun(t *testing.T) {
	if raceDetector && runtime.GOOS == "windows" {
		t.Skip("systray reads and writes its own ended flag from two threads as it quits there; Run allows for both of them")
	}
	if underWine() {
		t.Skip("wine has no notification area for the icon to register in; this needs a real shell")
	}
	if runtime.GOOS != "windows" {
		// A bus address nothing answers on: systray's loop comes up, fails to
		// register, and idles — exactly the state Quit must be able to end.
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/factor-test-bus")
	}

	done := make(chan struct{})
	go func() {
		// Windows hands a window's messages to the thread that made it, which
		// the gateway's main goroutine never leaves and this one would.
		runtime.LockOSThread()
		Run("test", func() []string { return []string{"factor test", "up 3s"} }, func() {})
		close(done)
	}()
	time.Sleep(200 * time.Millisecond) // let the loop come up before ending it
	Quit()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after Quit")
	}
}

// A gateway that fails in its first moments stops the tray before its loop is
// up. On Windows that stop used to be posted to a window that did not exist
// yet and was spent doing it, leaving Run blocked for good; it is held for the
// loop instead.
func TestAStopBeforeTheLoopIsUpIsHeldForIt(t *testing.T) {
	quitMu.Lock()
	savedUp, savedAsked := loopUp, quitAsked
	loopUp, quitAsked = false, false
	quitMu.Unlock()
	t.Cleanup(func() {
		quitMu.Lock()
		loopUp, quitAsked = savedUp, savedAsked
		quitMu.Unlock()
	})

	Quit() // no loop yet: nothing to end, so nothing may be spent
	if !loopReady() {
		t.Fatal("the loop came up without the stop that arrived before it")
	}
}
