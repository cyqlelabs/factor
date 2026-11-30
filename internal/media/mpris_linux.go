//go:build linux

package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/cyqlelabs/factor/internal/desktop"
	"github.com/cyqlelabs/factor/internal/proxy"
)

// mprisApp drives a music application over MPRIS, the D-Bus interface Linux
// media players answer on the session bus: open a link, pause, skip, read
// what is playing and at what volume.
type mprisApp struct {
	label   string
	bus     string // the player's well-known name
	address func() string
	// launch starts the application when it is not running; a seam for the
	// tests, which register a fake player instead.
	launch func(ctx context.Context) error

	mu      sync.Mutex
	conn    *dbus.Conn
	ducked  bool
	saved   float64 // the volume ducking lowered
	polling bool
	closed  bool
	stop    chan struct{}
	now     atomic.Bool
}

const (
	mprisPath  = dbus.ObjectPath("/org/mpris/MediaPlayer2")
	mprisIface = "org.mpris.MediaPlayer2.Player"
	propsIface = "org.freedesktop.DBus.Properties"
	// appAppear is how long a launched application has to show up on the
	// bus; Spotify starts in a few seconds, longer on a cold disk.
	appAppear = 30 * time.Second
	// appStartPlaying is how long it has to start playing a link it took.
	appStartPlaying = 10 * time.Second
	appPoll         = 2 * time.Second
)

var errNoSpotify = errors.New("the Spotify app cannot be driven on this machine")

func newSpotify() app {
	return &mprisApp{label: "Spotify", bus: "org.mpris.MediaPlayer2.spotify", launch: launchSpotify,
		address: func() string { return desktop.SessionBusAddress(desktop.Env{Getenv: os.Getenv}) }}
}

// connect returns the session bus connection, dialling it the first time and
// again after it dropped. No context: one would tie the connection's life to
// a single call.
func (a *mprisApp) connect() (*dbus.Conn, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, fmt.Errorf("%s is no longer being driven", a.label)
	}
	if a.conn != nil && a.conn.Connected() {
		return a.conn, nil
	}
	conn, err := dbus.Connect(a.address())
	if err != nil {
		return nil, fmt.Errorf("no session bus to reach %s on: %w", a.label, err)
	}
	a.conn = conn
	return conn, nil
}

func (a *mprisApp) running(ctx context.Context, conn *dbus.Conn) bool {
	var has bool
	err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, a.bus).Store(&has)
	return err == nil && has
}

func (a *mprisApp) call(ctx context.Context, conn *dbus.Conn, method string, args ...any) error {
	return conn.Object(a.bus, mprisPath).CallWithContext(ctx, mprisIface+"."+method, 0, args...).Err
}

func (a *mprisApp) open(ctx context.Context, uri string) (Status, error) {
	conn, err := a.connect()
	if err != nil {
		return Status{State: StateOff}, err
	}
	if !a.running(ctx, conn) {
		if err := a.launch(ctx); err != nil {
			return Status{State: StateOff}, err
		}
		if err := a.appear(ctx, conn); err != nil {
			return Status{State: StateOff}, err
		}
	}
	if err := a.call(ctx, conn, "OpenUri", uri); err != nil {
		return a.status(ctx), fmt.Errorf("%s refused the link: %w", a.label, err)
	}
	a.poll()
	// A track has to be the one playing; an album or a playlist starts on
	// whichever of its tracks the app picks.
	want := ""
	if strings.HasPrefix(uri, "spotify:track:") {
		want = strings.TrimPrefix(uri, "spotify:track:")
	}
	deadline := time.Now().Add(appStartPlaying)
	for {
		st, track := a.read(ctx, conn)
		if st.State == StatePlaying && (want == "" || strings.Contains(track, want)) {
			a.now.Store(true)
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, fmt.Errorf("%s took the link but is not playing it (%s); it may be waiting for the user to log in", a.label, st.State)
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// appear waits for a launched application to take its name on the bus.
func (a *mprisApp) appear(ctx context.Context, conn *dbus.Conn) error {
	deadline := time.Now().Add(appAppear)
	for !a.running(ctx, conn) {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s was started but never appeared on the session bus within %s", a.label, appAppear)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

func (a *mprisApp) status(ctx context.Context) Status {
	conn, err := a.connect()
	if err != nil || !a.running(ctx, conn) {
		return Status{State: StateOff, App: a.label}
	}
	st, _ := a.read(ctx, conn)
	return st
}

// read is the player's state in one round trip, and the id of the track it
// is on.
func (a *mprisApp) read(ctx context.Context, conn *dbus.Conn) (Status, string) {
	var props map[string]dbus.Variant
	st := Status{State: StateOff, App: a.label, Source: a.label}
	if err := conn.Object(a.bus, mprisPath).CallWithContext(ctx, propsIface+".GetAll", 0, mprisIface).Store(&props); err != nil {
		return st, ""
	}
	switch status, _ := props["PlaybackStatus"].Value().(string); status {
	case "Playing":
		st.State = StatePlaying
	case "Paused":
		st.State = StatePaused
	default:
		st.State = StateStopped
	}
	if v, ok := props["Volume"].Value().(float64); ok {
		st.Volume = int(v*100 + 0.5)
	}
	st.Position = micros(props["Position"].Value())
	meta, _ := props["Metadata"].Value().(map[string]dbus.Variant)
	title, _ := meta["xesam:title"].Value().(string)
	if artists, _ := meta["xesam:artist"].Value().([]string); len(artists) > 0 && title != "" {
		title += " by " + strings.Join(artists, ", ")
	}
	st.Title = title
	st.Duration = micros(meta["mpris:length"].Value())
	var track string
	switch id := meta["mpris:trackid"].Value().(type) {
	case dbus.ObjectPath:
		track = string(id)
	case string:
		track = id
	}
	return st, track
}

// micros reads an MPRIS time, which players send as either signed or
// unsigned microseconds.
func micros(v any) time.Duration {
	switch n := v.(type) {
	case int64:
		return time.Duration(n) * time.Microsecond
	case uint64:
		return time.Duration(n) * time.Microsecond
	}
	return 0
}

func (a *mprisApp) control(ctx context.Context, verb string) error {
	conn, err := a.connect()
	if err != nil {
		return err
	}
	if !a.running(ctx, conn) {
		return fmt.Errorf("%s is not running", a.label)
	}
	if err := a.call(ctx, conn, verb); err != nil {
		return fmt.Errorf("%s did not take %s: %w", a.label, verb, err)
	}
	switch verb {
	case "Pause":
		a.now.Store(false)
	case "Play":
		a.now.Store(true)
	}
	return nil
}

func (a *mprisApp) volume(ctx context.Context, conn *dbus.Conn) (float64, error) {
	var v dbus.Variant
	if err := conn.Object(a.bus, mprisPath).CallWithContext(ctx, propsIface+".Get", 0, mprisIface, "Volume").Store(&v); err != nil {
		return 0, err
	}
	f, _ := v.Value().(float64)
	return f, nil
}

func (a *mprisApp) putVolume(ctx context.Context, conn *dbus.Conn, v float64) error {
	return conn.Object(a.bus, mprisPath).CallWithContext(ctx, propsIface+".Set", 0, mprisIface, "Volume", dbus.MakeVariant(v)).Err
}

func (a *mprisApp) setVolume(ctx context.Context, level int) error {
	conn, err := a.connect()
	if err != nil {
		return err
	}
	if err := a.putVolume(ctx, conn, float64(level)/100); err != nil {
		return fmt.Errorf("%s did not take the volume: %w", a.label, err)
	}
	a.mu.Lock()
	a.ducked = false
	a.mu.Unlock()
	return nil
}

func (a *mprisApp) duck(ctx context.Context, on bool) error {
	conn, err := a.connect()
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case on && !a.ducked:
		v, err := a.volume(ctx, conn)
		if err != nil {
			return err
		}
		if err := a.putVolume(ctx, conn, v*duckFactor); err != nil {
			return err
		}
		a.ducked, a.saved = true, v
	case !on && a.ducked:
		a.ducked = false
		return a.putVolume(ctx, conn, a.saved)
	}
	return nil
}

func (a *mprisApp) playing() bool { return a.now.Load() }

// poll keeps playing() current from the application's own state, which the
// user changes from its window and its media keys as often as Factor does.
func (a *mprisApp) poll() {
	a.mu.Lock()
	if a.polling {
		a.mu.Unlock()
		return
	}
	a.polling, a.stop = true, make(chan struct{})
	stop := a.stop
	a.mu.Unlock()
	go func() {
		tick := time.NewTicker(appPoll)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				st := a.status(ctx)
				cancel()
				a.now.Store(st.State == StatePlaying)
			}
		}
	}()
}

func (a *mprisApp) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.polling {
		close(a.stop)
		a.polling = false
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

// spotifyCommands are the ways Spotify is installed on Linux: a package that
// puts it on PATH, the snap, and the flatpak.
var spotifyCommands = [][]string{{"spotify"}, {"/snap/bin/spotify"}, {"flatpak", "run", "com.spotify.Client"}}

// launchSpotify starts the app in a session of its own, so it outlives the
// gateway's reloads, on the user's environment rather than behind the proxy
// Factor captures itself through.
func launchSpotify(context.Context) error {
	for _, argv := range spotifyCommands {
		if _, err := exec.LookPath(argv[0]); err != nil {
			continue
		}
		if argv[0] == "flatpak" && exec.Command("flatpak", "info", "com.spotify.Client").Run() != nil {
			continue
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = proxy.Environ()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("starting Spotify: %w", err)
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
	return errors.New("the Spotify app is not installed on this machine: install it with pkg_install " +
		"(manager snap, package spotify), then the user logs in to it once")
}
