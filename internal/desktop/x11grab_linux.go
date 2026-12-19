//go:build linux

package desktop

// The X11 screen read in-process, over the X protocol in pure Go.
//
// A helper program costs more than the pixels: scrot connects, reads the
// screen, PNG-encodes it into a file, and Factor reads the file back and
// decodes it again. Measured on a private X server, that round trip took
// 109 ms for a 1080p desktop and 370 ms at 4K, where asking the server for
// the same pixels over MIT-SHM took 3 and 21 ms and returned them identical,
// byte for byte. The difference is what makes it affordable to look again
// around a click, which is what the pointer tools now do.

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"log"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"golang.org/x/sys/unix"
)

func init() {
	// The library reports a connection torn down under a pending reply on
	// stderr. Closing it is how a cancelled capture stops, so that is not news.
	xgb.Logger = log.New(io.Discard, "", 0)
}

// platformGrab is what DefaultEnv reads the screen with: the display is
// checked first, as it is before every helper, so a gateway that outlived the
// login it started under reads the screen the user is looking at.
var platformGrab = func(ctx context.Context, r image.Rectangle) (*image.RGBA, error) {
	ScreenReady()
	return x11Grab(ctx, r)
}

// x11Grab reads r off the root window of the display in DISPLAY, or the whole
// root when r is empty. Every call dials its own connection, so the display a
// re-adoption switched to is the one read. Shared memory is tried first and
// a plain GetImage after it, which also covers an X server on another
// machine; anything the pixel layout does not allow is an error, and the
// caller falls back to the helper programs.
func x11Grab(ctx context.Context, r image.Rectangle) (*image.RGBA, error) {
	conn, release, err := dialX(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	if err := checkPixelLayout(setup, screen); err != nil {
		return nil, err
	}
	full := image.Rect(0, 0, int(screen.WidthInPixels), int(screen.HeightInPixels))
	if r.Empty() {
		r = full
	} else if r = r.Intersect(full); r.Empty() {
		return nil, fmt.Errorf("region is off the %dx%d screen", full.Dx(), full.Dy())
	}
	img, err := shmGetImage(conn, screen.Root, r)
	if err != nil {
		img, err = plainGetImage(conn, screen.Root, r)
	}
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return img, err
}

// dialX connects to the display in DISPLAY for one request. The connection is
// closed when ctx ends, which unblocks a pending reply, or when the returned
// func is called.
func dialX(ctx context.Context) (*xgb.Conn, func(), error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		conn.Close()
	}()
	return conn, func() { close(done) }, nil
}

// platformPointer is what DefaultEnv reads the pointer with, over the same
// kind of connection the screen is read on: a reply in about a millisecond,
// where xdotool costs a process.
var platformPointer = func(ctx context.Context) (Point, error) {
	ScreenReady()
	return x11Pointer(ctx)
}

// x11Pointer asks the X server where the pointer is on the root window, in
// the coordinates xdotool moves it in.
func x11Pointer(ctx context.Context) (Point, error) {
	conn, release, err := dialX(ctx)
	if err != nil {
		return Point{}, err
	}
	defer release()
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	reply, err := xproto.QueryPointer(conn, root).Reply()
	if err != nil {
		if ctx.Err() != nil {
			return Point{}, ctx.Err()
		}
		return Point{}, err
	}
	if !reply.SameScreen {
		// Its coordinates are on another screen's root, which is not where
		// any action here would aim.
		return Point{}, errors.New("the pointer is on another X screen")
	}
	return Point{X: int(reply.RootX), Y: int(reply.RootY)}, nil
}

// checkPixelLayout accepts the one layout every desktop X server serves: a
// TrueColor root, 24 or 32 bits deep, stored as 32-bit little-endian words
// holding blue, green and red. Anything else is left to the helpers rather
// than decoded wrongly.
func checkPixelLayout(setup *xproto.SetupInfo, screen *xproto.ScreenInfo) error {
	if setup.ImageByteOrder != xproto.ImageOrderLSBFirst {
		return errors.New("the X server stores images most significant byte first")
	}
	if screen.RootDepth != 24 && screen.RootDepth != 32 {
		return fmt.Errorf("the root window is %d bits deep", screen.RootDepth)
	}
	bpp := byte(0)
	for _, f := range setup.PixmapFormats {
		if f.Depth == screen.RootDepth {
			bpp = f.BitsPerPixel
		}
	}
	if bpp != 32 {
		return fmt.Errorf("the root window stores %d bits per pixel", bpp)
	}
	for _, d := range screen.AllowedDepths {
		for _, v := range d.Visuals {
			if v.VisualId != screen.RootVisual {
				continue
			}
			if v.Class != xproto.VisualClassTrueColor || v.RedMask != 0xff0000 || v.GreenMask != 0xff00 || v.BlueMask != 0xff {
				return errors.New("the root visual is not 8-bit TrueColor")
			}
			return nil
		}
	}
	return errors.New("the root visual is not listed")
}

// shmGetImage reads r through a System V shared-memory segment, so the
// pixels never cross the socket. The segment is marked for removal as soon as
// the server has attached it, so a crash between here and the detach leaves
// nothing behind; a server that cannot attach it — one on another machine —
// fails here and the caller reads over the socket instead.
func shmGetImage(conn *xgb.Conn, root xproto.Window, r image.Rectangle) (*image.RGBA, error) {
	if err := shm.Init(conn); err != nil {
		return nil, err
	}
	size := r.Dx() * r.Dy() * 4
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0o600)
	if err != nil {
		return nil, err
	}
	remove := func() { _, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil) }
	mem, err := unix.SysvShmAttach(id, 0, 0)
	if err != nil {
		remove()
		return nil, err
	}
	defer func() { _ = unix.SysvShmDetach(mem) }()
	seg, err := shm.NewSegId(conn)
	if err != nil {
		remove()
		return nil, err
	}
	err = shm.AttachChecked(conn, seg, uint32(id), false).Check()
	remove()
	if err != nil {
		return nil, err
	}
	defer shm.Detach(conn, seg)
	if _, err := shm.GetImage(conn, xproto.Drawable(root), int16(r.Min.X), int16(r.Min.Y),
		uint16(r.Dx()), uint16(r.Dy()), 0xffffffff, xproto.ImageFormatZPixmap, seg, 0).Reply(); err != nil {
		return nil, err
	}
	return bgrxToRGBA(mem, r.Dx(), r.Dy())
}

func plainGetImage(conn *xgb.Conn, root xproto.Window, r image.Rectangle) (*image.RGBA, error) {
	reply, err := xproto.GetImage(conn, xproto.ImageFormatZPixmap, xproto.Drawable(root),
		int16(r.Min.X), int16(r.Min.Y), uint16(r.Dx()), uint16(r.Dy()), 0xffffffff).Reply()
	if err != nil {
		return nil, err
	}
	return bgrxToRGBA(reply.Data, r.Dx(), r.Dy())
}

// bgrxToRGBA turns the server's blue-green-red words into an opaque RGBA
// image, with the padding byte read as full alpha.
func bgrxToRGBA(data []byte, w, h int) (*image.RGBA, error) {
	if len(data) < w*h*4 {
		return nil, fmt.Errorf("the X server returned %d bytes for a %dx%d image", len(data), w, h)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	p := img.Pix
	for i := 0; i < w*h*4; i += 4 {
		p[i], p[i+1], p[i+2], p[i+3] = data[i+2], data[i+1], data[i], 0xff
	}
	return img, nil
}
