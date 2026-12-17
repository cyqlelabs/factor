package desktop

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// waylandMachine is a GNOME session as Factor meets it: DISPLAY names
// Xwayland, every X read comes back black, and the compositor answers the
// portal with the real picture.
func waylandMachine(t *testing.T, picture *image.RGBA) (*fakeMachine, *atomic.Int32) {
	t.Helper()
	m := newMachine("linux", "scrot", "xdotool")
	m.env["WAYLAND_DISPLAY"] = "wayland-0"
	m.procs = map[string][]string{"4242": {"/usr/bin/Xwayland", ":0", "-rootless", "-auth", "/run/user/1000/.mutter-Xwaylandauth"}}
	m.grab = func(context.Context, image.Rectangle) (*image.RGBA, error) {
		return solidFrame(1600, 1000, color.RGBA{0, 0, 0, 255}), nil
	}
	m.onRun = func(argv []string) {
		if argv[0] == "scrot" {
			if err := writePNG(argv[len(argv)-1], solidFrame(1600, 1000, color.RGBA{0, 0, 0, 255})); err != nil {
				t.Error(err)
			}
		}
	}
	var asked atomic.Int32
	m.portal = func(context.Context) (*image.RGBA, error) {
		asked.Add(1)
		return picture, nil
	}
	return m, &asked
}

func TestWaylandSessionIsSeenThroughThePortal(t *testing.T) {
	m, asked := waylandMachine(t, screenAt(popup))
	var xReads atomic.Int32
	black := m.grab
	m.grab = func(ctx context.Context, r image.Rectangle) (*image.RGBA, error) {
		xReads.Add(1)
		return black(ctx, r)
	}
	byName, _ := newTools(t, m)
	res := run(t, byName["screen_view"], map[string]any{})
	if res.IsError || asked.Load() != 1 {
		t.Fatalf("the portal was asked %d times: %s", asked.Load(), res.ForLLM)
	}
	got := toRGBA(decodeAttached(t, res.Images[0]))
	if got.Bounds().Dx() != 640 || got.RGBAAt(140, 50) != (color.RGBA{255, 255, 255, 255}) {
		t.Fatalf("the attached picture is not the portal's: %v", got.Bounds())
	}
	for _, want := range []string{"Screen is 640x480", "screenshot portal", "element="} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("screen_view lacks %q: %s", want, res.ForLLM)
		}
	}
	if strings.Contains(res.ForLLM, "same colour") {
		t.Errorf("a picture with something on it was called blank: %s", res.ForLLM)
	}

	// The pointer moves through Xwayland in other units: a cell on this
	// picture is not clicked.
	res = run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"})
	if !res.IsError || !strings.Contains(res.ForLLM, "pointer cannot be aimed from it") {
		t.Fatalf("a cell on a portal picture was clicked: %s", res.ForLLM)
	}
	for _, c := range m.calls {
		if c.argv[0] == "xdotool" {
			t.Fatalf("the refused click ran %v", c.argv)
		}
	}

	// A click by coordinates still goes, and is not held to the black X
	// read, which would call every spot changed.
	res = run(t, byName["mouse"], map[string]any{"action": "click", "x": 10, "y": 10})
	if res.IsError || !strings.Contains(res.ForLLM, "may have changed") {
		t.Fatalf("a click after a portal look: %s", res.ForLLM)
	}
	if asked.Load() != 1 {
		t.Errorf("the click asked the portal %d more times; it is too slow to watch with", asked.Load()-1)
	}
	if xReads.Load() != 0 {
		t.Errorf("Xwayland's empty root was read %d times", xReads.Load())
	}
}

// Everything a portal look says sends the model to element= or the keyboard,
// never to the grid it cannot click on.
func TestPortalLookNeverOffersTheGrid(t *testing.T) {
	positioned := func() *Tree {
		return &Tree{Backend: "fake", App: "editor", Window: "Doc", Positioned: true, Complete: true, Elements: []Element{
			{Role: RoleButton, Name: "Save", Bounds: image.Rect(100, 10, 180, 90), Actions: []string{ActPress}},
		}}
	}
	thin := positioned()
	thin.Elements = append(thin.Elements, Element{Role: RoleButton, Bounds: image.Rect(200, 10, 260, 90), Actions: []string{ActPress}},
		Element{Role: RoleButton, Bounds: image.Rect(300, 10, 360, 90), Actions: []string{ActPress}})
	thin.Withheld = 4
	for name, acc := range map[string]*fakeAccessor{
		"rich":   {tree: positioned()},
		"thin":   {tree: thin},
		"absent": {tree: &Tree{Backend: "fake", Window: "Canvas", Positioned: true, Complete: true}},
	} {
		m, _ := waylandMachine(t, screenAt(popup))
		res := viewTree(t, a11yTools(t, m, acc))
		low := strings.ToLower(res.ForLLM)
		for _, bad := range []string{"with the grid", "or the grid", "mouse cell=", "outlined and tagged"} {
			if strings.Contains(low, bad) {
				t.Errorf("%s: a portal look says %q:\n%s", name, bad, res.ForLLM)
			}
		}
		if name == "rich" && (!strings.Contains(res.ForLLM, "listed without positions") || !strings.Contains(res.ForLLM, `"Save"`)) {
			t.Errorf("the tree was not listed for element=:\n%s", res.ForLLM)
		}
	}
}

// A portal look stops the pointer being aimed from the picture, not from the
// tree: a control the application reports a position for is still reached by
// the pointer where the application has no action for the gesture.
func TestPortalLookKeepsThePointerFallback(t *testing.T) {
	save := func(positioned bool) *fakeAccessor {
		return &fakeAccessor{tree: &Tree{Backend: "fake", App: "editor", Window: "Doc", Positioned: positioned, Complete: true, Elements: []Element{
			{Role: RoleButton, Name: "Save", Bounds: image.Rect(100, 10, 180, 90), Actions: []string{ActPress}},
		}}}
	}
	m, _ := waylandMachine(t, screenAt(popup))
	byName := a11yTools(t, m, save(true))
	viewTree(t, byName)
	if res := run(t, byName["mouse"], map[string]any{"action": "move", "element": "e1"}); res.IsError || !m.ranWith("xdotool mousemove 140 50") {
		t.Errorf("the pointer fallback was lost on a portal look: %s", res.ForLLM)
	}

	m, _ = waylandMachine(t, screenAt(popup))
	byName = a11yTools(t, m, save(false))
	viewTree(t, byName)
	res := run(t, byName["mouse"], map[string]any{"action": "move", "element": "e1"})
	if !res.IsError || !strings.Contains(res.ForLLM, "Reach it with the keyboard") || strings.Contains(res.ForLLM, "grid") {
		t.Errorf("an unplaceable control on a portal look: %s", res.ForLLM)
	}
}

// A rootful Xwayland draws a real root window: the X path reads it and points
// at it, and the portal — which would show the host desktop — is not asked.
func TestRootfulXwaylandIsReadOverX(t *testing.T) {
	m, asked := waylandMachine(t, screenAt(popup))
	m.procs = map[string][]string{"4242": {"/usr/bin/Xwayland", ":0", "-auth", "/tmp/auth"}}
	m.grab = func(context.Context, image.Rectangle) (*image.RGBA, error) { return screenAt(), nil }
	byName, _ := newTools(t, m)
	res := run(t, byName["screen_view"], map[string]any{})
	if res.IsError || asked.Load() != 0 || strings.Contains(res.ForLLM, "screenshot portal") {
		t.Fatalf("a rootful Xwayland went to the portal (%d): %s", asked.Load(), res.ForLLM)
	}
}

func TestPortalIsNotAskedWhereTheXServerIsTheScreen(t *testing.T) {
	m, asked := waylandMachine(t, screenAt(popup))
	m.procs = map[string][]string{"7": {"/usr/lib/xorg/Xorg", ":0", "vt2"}}
	byName, _ := newTools(t, m)
	res := run(t, byName["screen_view"], map[string]any{})
	if asked.Load() != 0 || !strings.Contains(res.ForLLM, "same colour") {
		t.Fatalf("a black Xorg screen went to the portal (%d): %s", asked.Load(), res.ForLLM)
	}
}

func TestBlankPortalPictureIsNotTaken(t *testing.T) {
	m, asked := waylandMachine(t, solidFrame(640, 480, color.RGBA{0, 0, 0, 255}))
	byName, _ := newTools(t, m)
	res := run(t, byName["screen_view"], map[string]any{})
	if asked.Load() != 1 || !strings.Contains(res.ForLLM, "Screen is 1600x1000") || !strings.Contains(res.ForLLM, "locked") {
		t.Fatalf("a locked screen was not reported as the X read saw it: %s", res.ForLLM)
	}
	if res := run(t, byName["mouse"], map[string]any{"action": "move", "cell": "B1"}); res.IsError {
		t.Errorf("an X frame refused a cell: %s", res.ForLLM)
	}
}

func TestPortalFailureKeepsTheXRead(t *testing.T) {
	m, _ := waylandMachine(t, nil)
	m.portal = func(context.Context) (*image.RGBA, error) { return nil, errors.New("no portal on the bus") }
	byName, _ := newTools(t, m)
	if res := run(t, byName["screen_view"], map[string]any{}); res.IsError || !strings.Contains(res.ForLLM, "same colour") {
		t.Fatalf("a failed portal lost the X read: %s", res.ForLLM)
	}
}

func TestScreenshotToolSavesThePortalPicture(t *testing.T) {
	m, _ := waylandMachine(t, screenAt(popup))
	byName, ws := newTools(t, m)

	whole := filepath.Join(ws, "whole.png")
	if res := run(t, byName["screenshot"], map[string]any{"path": whole}); res.IsError || strings.Contains(res.ForLLM, "same colour") {
		t.Fatalf("screen: %s", res.ForLLM)
	}
	if img := readPNG(t, whole); img.Bounds().Dx() != 640 || img.RGBAAt(140, 50) != (color.RGBA{255, 255, 255, 255}) {
		t.Errorf("the saved screen is not the portal's picture: %v", img.Bounds())
	}

	// The region is given in the pointer's units, here twice the picture's.
	m.outputs["xdotool getdisplaygeometry"] = "1280 960"
	part := filepath.Join(ws, "part.png")
	res := run(t, byName["screenshot"], map[string]any{"target": "region", "x": 180, "y": 0, "width": 80, "height": 60, "path": part})
	if res.IsError {
		t.Fatalf("region: %s", res.ForLLM)
	}
	img := readPNG(t, part)
	if img.Bounds().Dx() != 40 || img.Bounds().Dy() != 30 || img.RGBAAt(img.Bounds().Min.X+15, img.Bounds().Min.Y+15) != (color.RGBA{255, 255, 255, 255}) {
		t.Errorf("the saved region is not the portal picture's: %v", img.Bounds())
	}

	res = run(t, byName["screenshot"], map[string]any{"target": "region", "x": 5000, "y": 0, "width": 40, "height": 30, "path": part})
	if !res.IsError || !strings.Contains(res.ForLLM, "the region is off the screen") {
		t.Errorf("a region off the portal picture was saved as if it were on it: %s", res.ForLLM)
	}
	m.outputs["xdotool getdisplaygeometry"] = "1280 480"
	res = run(t, byName["screenshot"], map[string]any{"target": "region", "x": 180, "y": 0, "width": 80, "height": 60, "path": part})
	if !res.IsError || !strings.Contains(res.ForLLM, "640x480 and the pointer's screen 1280x480, which do not scale") {
		t.Errorf("a region was cut from a picture that does not scale onto the pointer's screen: %s", res.ForLLM)
	}
	delete(m.outputs, "xdotool getdisplaygeometry")
	if res := run(t, byName["screenshot"], map[string]any{"target": "region", "x": 90, "y": 0, "width": 40, "height": 30, "path": part}); res.IsError {
		t.Errorf("without the pointer's screen size, a region is read in the picture's pixels: %s", res.ForLLM)
	}
	if img := readPNG(t, part); img.Bounds().Dx() != 40 {
		t.Errorf("unmeasured region saved as %v", img.Bounds())
	}
	for _, c := range m.calls {
		if c.argv[0] == "scrot" {
			t.Fatalf("the helper ran beside a portal that answered: %v", c.argv)
		}
	}

	// A portal that fails leaves the helper to save what it can.
	m.portal = func(context.Context) (*image.RGBA, error) { return nil, errors.New("no portal on the bus") }
	byName, ws = newTools(t, m)
	if res := run(t, byName["screenshot"], map[string]any{"path": filepath.Join(ws, "whole.png")}); res.IsError || !strings.Contains(res.ForLLM, "same colour") {
		t.Errorf("a failed portal did not fall back to the helper: %s", res.ForLLM)
	}
}

func readPNG(t *testing.T, path string) *image.RGBA {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return toRGBA(img)
}

func writePNG(path string, img image.Image) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
