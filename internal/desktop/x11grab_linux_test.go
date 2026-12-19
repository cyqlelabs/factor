//go:build linux

package desktop

import (
	"bytes"
	"image"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// desktopLayout is the layout every desktop X server serves, which each case
// below breaks in one place.
func desktopLayout() (*xproto.SetupInfo, *xproto.ScreenInfo) {
	setup := &xproto.SetupInfo{
		ImageByteOrder: xproto.ImageOrderLSBFirst,
		PixmapFormats:  []xproto.Format{{Depth: 1, BitsPerPixel: 1}, {Depth: 24, BitsPerPixel: 32}},
	}
	screen := &xproto.ScreenInfo{RootDepth: 24, RootVisual: 33, AllowedDepths: []xproto.DepthInfo{{Depth: 24, Visuals: []xproto.VisualInfo{
		{VisualId: 33, Class: xproto.VisualClassTrueColor, RedMask: 0xff0000, GreenMask: 0xff00, BlueMask: 0xff},
	}}}}
	return setup, screen
}

func TestCheckPixelLayoutRefusesWhatItCannotDecode(t *testing.T) {
	if err := checkPixelLayout(desktopLayout()); err != nil {
		t.Fatalf("the ordinary layout was refused: %v", err)
	}
	for _, c := range []struct {
		want   string
		break_ func(*xproto.SetupInfo, *xproto.ScreenInfo)
	}{
		{"most significant byte first", func(s *xproto.SetupInfo, _ *xproto.ScreenInfo) { s.ImageByteOrder = xproto.ImageOrderMSBFirst }},
		{"16 bits deep", func(_ *xproto.SetupInfo, sc *xproto.ScreenInfo) { sc.RootDepth = 16 }},
		{"24 bits per pixel", func(s *xproto.SetupInfo, _ *xproto.ScreenInfo) { s.PixmapFormats[1].BitsPerPixel = 24 }},
		{"not 8-bit TrueColor", func(_ *xproto.SetupInfo, sc *xproto.ScreenInfo) {
			sc.AllowedDepths[0].Visuals[0].Class = xproto.VisualClassDirectColor
		}},
		{"not 8-bit TrueColor", func(_ *xproto.SetupInfo, sc *xproto.ScreenInfo) { sc.AllowedDepths[0].Visuals[0].RedMask = 0xff }},
		{"not listed", func(_ *xproto.SetupInfo, sc *xproto.ScreenInfo) { sc.RootVisual = 99 }},
	} {
		setup, screen := desktopLayout()
		c.break_(setup, screen)
		if err := checkPixelLayout(setup, screen); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want %q, got %v", c.want, err)
		}
	}
}

func TestBGRXToRGBA(t *testing.T) {
	img, err := bgrxToRGBA([]byte{1, 2, 3, 0, 4, 5, 6, 0}, 2, 1)
	if err != nil || !bytes.Equal(img.Pix, []byte{3, 2, 1, 255, 6, 5, 4, 255}) {
		t.Fatalf("got %v %v", img, err)
	}
	if _, err := bgrxToRGBA(make([]byte, 7), 2, 1); err == nil {
		t.Error("a short reply was decoded")
	}
}

// The read over the socket — what a server that cannot share memory gets —
// must agree with the shared-memory read pixel for pixel.
func TestLivePlainReadMatchesSharedMemory(t *testing.T) {
	startLiveDesktop(t)
	conn, err := xgb.NewConn()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	r := image.Rect(bigX-10, bigY-10, bigX+bigW+10, bigY+bigH+10)
	viaShm, err := shmGetImage(conn, root, r)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := plainGetImage(conn, root, r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(viaShm.Pix, plain.Pix) {
		t.Error("the two reads disagree")
	}
	if _, err := x11Grab(t.Context(), image.Rect(1e5, 1e5, 1e5+10, 1e5+10)); err == nil || !strings.Contains(err.Error(), "off the") {
		t.Errorf("a region off the screen: %v", err)
	}
}

// The pointer read over the X protocol agrees with xdotool, which is what
// moves it, everywhere on the screen.
func TestLivePointerReadsWhereTheWarpLeftIt(t *testing.T) {
	startLiveDesktop(t)
	for _, p := range []Point{{123, 234}, {0, 0}, {liveScreenW - 1, liveScreenH - 1}} {
		if out, err := exec.Command("xdotool", "mousemove", strconv.Itoa(p.X), strconv.Itoa(p.Y)).CombinedOutput(); err != nil {
			t.Fatalf("xdotool mousemove: %v %s", err, out)
		}
		got, err := platformPointer(t.Context())
		if err != nil || got != p {
			t.Errorf("after a warp to %v the pointer reads %v (%v)", p, got, err)
		}
		// The controller reads it the same way, ahead of xdotool.
		ctl := NewController(DefaultEnv()).(*linuxController)
		if got, err := ctl.pointerAt(t.Context()); err != nil || got != p {
			t.Errorf("the controller reads %v (%v), want %v", got, err, p)
		}
	}
}
