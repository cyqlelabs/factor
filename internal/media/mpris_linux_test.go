//go:build linux

package media

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

// privateBus starts a session bus of the test's own, so nothing here reaches
// the developer's real players.
func privateBus(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		if os.Getenv("FACTOR_REQUIRE_LIVE_DESKTOP") != "" {
			t.Fatal("dbus-daemon is not installed")
		}
		t.Skip("dbus-daemon is not installed")
	}
	dir := t.TempDir()
	addr := "unix:path=" + filepath.Join(dir, "bus")
	daemon := exec.Command("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address="+addr)
	daemon.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := daemon.Start(); err != nil {
		t.Fatalf("starting a session bus: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-daemon.Process.Pid, syscall.SIGKILL)
		_, _ = daemon.Process.Wait()
	})
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "bus"))
		return err == nil
	})
	return addr
}

// fakeSpotify is the part of Spotify's MPRIS interface Factor uses.
type fakeSpotify struct {
	props *prop.Properties
}

func (f *fakeSpotify) OpenUri(uri string) *dbus.Error {
	id := uri[strings.LastIndex(uri, ":")+1:]
	f.props.SetMust(mprisIface, "Metadata", map[string]dbus.Variant{
		"mpris:trackid": dbus.MakeVariant(dbus.ObjectPath("/com/spotify/track/" + id)),
		"xesam:title":   dbus.MakeVariant("Nightcall"),
		"xesam:artist":  dbus.MakeVariant([]string{"Kavinsky"}),
		"mpris:length":  dbus.MakeVariant(uint64(257000000)),
	})
	f.props.SetMust(mprisIface, "PlaybackStatus", "Playing")
	return nil
}

func (f *fakeSpotify) Pause() *dbus.Error {
	f.props.SetMust(mprisIface, "PlaybackStatus", "Paused")
	return nil
}

func (f *fakeSpotify) Play() *dbus.Error {
	f.props.SetMust(mprisIface, "PlaybackStatus", "Playing")
	return nil
}

func (f *fakeSpotify) Next() *dbus.Error { return nil }

// startFakeSpotify puts a player on the bus under Spotify's name, which is
// what launching the real app amounts to.
func startFakeSpotify(t *testing.T, addr string) {
	t.Helper()
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	f := &fakeSpotify{}
	if err := conn.Export(f, mprisPath, mprisIface); err != nil {
		t.Fatal(err)
	}
	f.props, err = prop.Export(conn, mprisPath, prop.Map{mprisIface: {
		"PlaybackStatus": {Value: "Stopped", Emit: prop.EmitTrue},
		"Metadata":       {Value: map[string]dbus.Variant{}, Emit: prop.EmitTrue},
		"Volume":         {Value: 0.8, Writable: true, Emit: prop.EmitTrue},
		"Position":       {Value: int64(12000000), Emit: prop.EmitFalse},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if reply, err := conn.RequestName("org.mpris.MediaPlayer2.spotify", dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("taking Spotify's name: %v %v", reply, err)
	}
}

// Spotify not running is started, waited for on the bus, handed the link,
// and only called playing once it reports that very track; its verbs,
// volume and ducking then go over the same bus.
func TestMPRISDrivesSpotify(t *testing.T) {
	addr := privateBus(t)
	a := newSpotify().(*mprisApp)
	a.address = func() string { return addr }
	launched := 0
	a.launch = func(context.Context) error {
		launched++
		go func() {
			time.Sleep(700 * time.Millisecond)
			startFakeSpotify(t, addr)
		}()
		return nil
	}
	t.Cleanup(a.close)
	ctx := context.Background()

	st, err := a.open(ctx, "spotify:track:0U0ldCRmgCqhVvD6ksG63j")
	if err != nil {
		t.Fatal(err)
	}
	if launched != 1 || st.State != StatePlaying || st.Title != "Nightcall by Kavinsky" ||
		st.Duration != 257*time.Second || st.Position != 12*time.Second || st.Volume != 80 {
		t.Fatalf("launched %d, status %+v", launched, st)
	}
	if !a.playing() {
		t.Error("playing() disagrees with the app")
	}

	if err := a.control(ctx, "Pause"); err != nil {
		t.Fatal(err)
	}
	if st := a.status(ctx); st.State != StatePaused || a.playing() {
		t.Errorf("after Pause: %+v playing=%v", st, a.playing())
	}
	if err := a.control(ctx, "Play"); err != nil {
		t.Fatal(err)
	}

	if err := a.duck(ctx, true); err != nil {
		t.Fatal(err)
	}
	if st := a.status(ctx); st.Volume != 20 {
		t.Errorf("ducked volume = %d, want a quarter of 80", st.Volume)
	}
	if err := a.duck(ctx, false); err != nil {
		t.Fatal(err)
	}
	if st := a.status(ctx); st.Volume != 80 {
		t.Errorf("volume after ducking = %d, want 80 back", st.Volume)
	}
	if err := a.setVolume(ctx, 55); err != nil {
		t.Fatal(err)
	}
	if st := a.status(ctx); st.Volume != 55 {
		t.Errorf("volume = %d, want 55", st.Volume)
	}

	// Running already, a second link is handed over without a launch.
	if _, err := a.open(ctx, "spotify:playlist:37i9dQZF1DX0XUsuxWHRQd"); err != nil || launched != 1 {
		t.Errorf("second open: %v, launched %d", err, launched)
	}
}

// Not installed is said with what to do about it; installed but never on the
// bus, or never playing, is said too, rather than claimed as playing.
func TestMPRISSaysWhySpotifyIsNotPlaying(t *testing.T) {
	addr := privateBus(t)
	a := newSpotify().(*mprisApp)
	a.address = func() string { return addr }
	t.Cleanup(a.close)
	a.launch = func(context.Context) error { return errors.New("Spotify is not installed on this machine") }
	if _, err := a.open(context.Background(), "spotify:track:x"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("not installed: %v", err)
	}
	if err := a.control(context.Background(), "Pause"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("pause with nothing running: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	a.launch = func(context.Context) error { return nil } // starts, and never shows up
	if _, err := a.open(ctx, "spotify:track:x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("never on the bus: %v", err)
	}
}

func TestLaunchSpotifyNamesTheInstall(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	prev := spotifyCommands
	spotifyCommands = [][]string{{"spotify-not-here"}}
	t.Cleanup(func() { spotifyCommands = prev })
	if err := launchSpotify(context.Background()); err == nil || !strings.Contains(err.Error(), "pkg_install") {
		t.Errorf("launch = %v", err)
	}
}
