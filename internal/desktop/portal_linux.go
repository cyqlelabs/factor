//go:build linux

package desktop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"image"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// Reading the screen through the desktop's screenshot portal.
//
// On a Wayland session the X server Factor reaches is Xwayland, which draws
// only the X11 windows it hosts: every capture through it, the helpers' and
// the in-process read alike, comes back one colour. Only the compositor holds
// the picture, and the way a program outside it may ask for one is
// org.freedesktop.portal.Screenshot. GNOME answers a non-interactive request
// without a dialog, but it flashes the screen as it does, and it saves the
// picture into the user's Pictures folder, which is why the file is read and
// removed at once.

var platformPortal = func(ctx context.Context) (*image.RGBA, error) {
	return portalScreenshot(ctx, SessionBusAddress(Env{Getenv: os.Getenv}))
}

// portalWait bounds a request: a desktop that asks the user first leaves it
// open for as long as nobody answers. A var so the tests can shrink it.
var portalWait = 15 * time.Second

const (
	portalBus     = "org.freedesktop.portal.Desktop"
	portalPath    = "/org/freedesktop/portal/desktop"
	portalRequest = "org.freedesktop.portal.Request"
)

// portalScreenshot takes one non-interactive screenshot through the portal on
// the session bus at addr and returns it, leaving no file behind.
func portalScreenshot(ctx context.Context, addr string) (*image.RGBA, error) {
	conn, err := dbus.Connect(addr)
	if err != nil {
		return nil, fmt.Errorf("no session bus for the screenshot portal: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// The answer is a signal on a request object named after this connection
	// and a token. It can arrive before the call returns, so the match is
	// made on the name the request will have before the call is sent.
	token := make([]byte, 8)
	_, _ = rand.Read(token)
	handleToken := "factor" + hex.EncodeToString(token)
	sender := strings.ReplaceAll(strings.TrimPrefix(conn.Names()[0], ":"), ".", "_")
	want := dbus.ObjectPath(portalPath + "/request/" + sender + "/" + handleToken)
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	if err := conn.AddMatchSignal(dbus.WithMatchInterface(portalRequest), dbus.WithMatchMember("Response")); err != nil {
		return nil, fmt.Errorf("screenshot portal: %w", err)
	}

	start := time.Now()
	var handle dbus.ObjectPath
	call := conn.Object(portalBus, portalPath).CallWithContext(ctx, "org.freedesktop.portal.Screenshot.Screenshot", 0, "",
		map[string]dbus.Variant{"handle_token": dbus.MakeVariant(handleToken), "interactive": dbus.MakeVariant(false)})
	if err := call.Store(&handle); err != nil {
		return nil, fmt.Errorf("no screenshot portal on the session bus: %w", err)
	}

	wait := time.NewTimer(portalWait)
	defer wait.Stop()
	for {
		select {
		case s := <-signals:
			if s.Path != want && s.Path != handle {
				continue
			}
			return portalAnswer(s, start)
		case <-ctx.Done():
			closeRequest(conn, handle)
			return nil, ctx.Err()
		case <-wait.C:
			closeRequest(conn, handle)
			return nil, fmt.Errorf("the screenshot portal did not answer within %s; the desktop may be asking the user to allow it", portalWait)
		}
	}
}

// closeRequest withdraws a request nobody answered, so a dialog it opened
// does not outlive the call.
func closeRequest(conn *dbus.Conn, handle dbus.ObjectPath) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Object(portalBus, handle).CallWithContext(ctx, portalRequest+".Close", 0).Err
}

// portalAnswer reads the picture a Response signal points at, and removes it.
func portalAnswer(s *dbus.Signal, start time.Time) (*image.RGBA, error) {
	var code uint32
	var results map[string]dbus.Variant
	if err := dbus.Store(s.Body, &code, &results); err != nil {
		return nil, fmt.Errorf("screenshot portal: unreadable answer: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("the desktop refused the screenshot (portal response %d)", code)
	}
	uri, _ := results["uri"].Value().(string)
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return nil, fmt.Errorf("screenshot portal: no file in its answer (%q)", uri)
	}
	// Only a file written for this request is removed: anything older is
	// the user's, whatever the portal says.
	info, err := os.Stat(u.Path)
	if err != nil {
		return nil, fmt.Errorf("screenshot portal: %w", err)
	}
	if !info.Mode().IsRegular() || info.ModTime().Before(start.Add(-2*time.Second)) {
		return nil, fmt.Errorf("screenshot portal: %s is not a picture it just took", u.Path)
	}
	f, err := os.Open(u.Path)
	if err != nil {
		return nil, fmt.Errorf("screenshot portal: %w", err)
	}
	img, _, err := image.Decode(f)
	f.Close()
	_ = os.Remove(u.Path)
	if err != nil {
		return nil, fmt.Errorf("screenshot portal: %w", err)
	}
	return toRGBA(img), nil
}
