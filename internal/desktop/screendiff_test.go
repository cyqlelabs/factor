package desktop

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/tools"
)

// fastWatch shrinks the click watch so a test that waits out its bound does
// not wait a second and a half.
func fastWatch(t *testing.T) {
	t.Helper()
	bound, poll := clickWatchBound, clickWatchPoll
	clickWatchBound, clickWatchPoll = 200*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { clickWatchBound, clickWatchPoll = bound, poll })
}

// screenWith is a 200x100 grey screen with a dark corner, so it never reads
// as blank, plus a white box over each rectangle given.
func screenWith(boxes ...image.Rectangle) *image.RGBA {
	img := solidFrame(200, 100, color.RGBA{90, 90, 90, 255})
	fill := func(r image.Rectangle, c color.RGBA) {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				img.SetRGBA(x, y, c)
			}
		}
	}
	fill(image.Rect(0, 0, 10, 10), color.RGBA{0, 0, 0, 255})
	for _, b := range boxes {
		fill(b, color.RGBA{255, 255, 255, 255})
	}
	return img
}

// screens scripts the in-process read: each call returns the next frame, and
// the last one for as long as it is asked.
func screens(frames ...*image.RGBA) (func(context.Context, image.Rectangle) (*image.RGBA, error), *atomic.Int32) {
	var calls atomic.Int32
	return func(context.Context, image.Rectangle) (*image.RGBA, error) {
		i := int(calls.Add(1)) - 1
		return frames[min(i, len(frames)-1)], nil
	}, &calls
}

func clickAt(t *testing.T, m *fakeMachine) string {
	t.Helper()
	byName, _ := newTools(t, m)
	res := run(t, byName["mouse"], map[string]any{"action": "click", "x": 5, "y": 5})
	if res.IsError {
		t.Fatalf("mouse: %s", res.ForLLM)
	}
	return res.ForLLM
}

func TestClickReportsWhereTheScreenChanged(t *testing.T) {
	fastWatch(t)
	m := newMachine("linux", "xdotool")
	dialog := image.Rect(50, 20, 90, 60)
	m.grab, _ = screens(screenWith(), screenWith(dialog))
	got := clickAt(t, m)
	if !strings.Contains(got, "The screen changed in the area 50,20–90,60 (40x40 px)") {
		t.Errorf("result = %q", got)
	}
	if !ranHelper(m, "xdotool") {
		t.Error("the click itself never ran")
	}
}

func TestClickThatChangesNothingSaysSo(t *testing.T) {
	fastWatch(t)
	m := newMachine("linux", "xdotool")
	m.grab, _ = screens(screenWith())
	if got := clickAt(t, m); !strings.Contains(got, "Nothing on screen changed within 200ms") {
		t.Errorf("result = %q", got)
	}
}

// A caret blinking somewhere on screen is not the click having done
// something: forty pixels stay under the bar.
func TestCaretBlinkIsNotAChange(t *testing.T) {
	fastWatch(t)
	m := newMachine("linux", "xdotool")
	m.grab, _ = screens(screenWith(), screenWith(image.Rect(150, 40, 152, 60)))
	if got := clickAt(t, m); !strings.Contains(got, "Nothing on screen changed") {
		t.Errorf("a caret blink read as a change: %q", got)
	}
}

// A blank capture — a locked screen, or a Wayland desktop read over X — has
// nothing to compare, and must not answer "nothing changed" to every click.
func TestBlankScreenIsNotWatched(t *testing.T) {
	m := newMachine("linux", "xdotool")
	m.grab, _ = screens(solidFrame(200, 100, color.RGBA{0, 0, 0, 255}))
	if got := clickAt(t, m); !strings.Contains(got, "The screen may have changed — screen_view to verify") {
		t.Errorf("result = %q", got)
	}
}

func TestPointerMoveIsNotWatched(t *testing.T) {
	m := newMachine("linux", "xdotool")
	grab, calls := screens(screenWith())
	m.grab = grab
	byName, _ := newTools(t, m)
	if res := run(t, byName["mouse"], map[string]any{"action": "move", "x": 5, "y": 5}); res.IsError {
		t.Fatalf("mouse move: %s", res.ForLLM)
	}
	if calls.Load() != 0 {
		t.Errorf("a pointer move read the screen %d times", calls.Load())
	}
}

func TestScreenDiffCountsAndBoundsChangedPixels(t *testing.T) {
	n, area := screenDiff(screenWith(), screenWith(image.Rect(20, 30, 25, 33)))
	if n != 15 || area != image.Rect(20, 30, 25, 33) {
		t.Errorf("diff = %d over %v, want 15 over (20,30)-(25,33)", n, area)
	}
	small := solidFrame(10, 10, color.RGBA{0, 0, 0, 255})
	if n, area := screenDiff(screenWith(), small); n != 200*100 || area != screenWith().Bounds() {
		t.Errorf("frames of two sizes: %d over %v, want the whole first frame", n, area)
	}
}

// liveScreen scripts a screen that can change between reads: the whole of
// whatever frame is current, or the region asked for.
type liveScreen struct {
	mu     sync.Mutex
	frames []*image.RGBA // shown in turn, one per read, the last held
	reads  int
	fail   bool // the first read fails, as on a server the read cannot reach
}

// show puts one frame up from now on.
func (s *liveScreen) show(f *image.RGBA) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames, s.reads = []*image.RGBA{f}, 0
}

func (s *liveScreen) grab(_ context.Context, r image.Rectangle) (*image.RGBA, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.fail && s.reads == 1 {
		return nil, errors.New("BadMatch")
	}
	f := s.frames[min(s.reads-1, len(s.frames)-1)]
	if r.Empty() {
		return f, nil
	}
	out := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(out, out.Bounds(), f, r.Min, draw.Src)
	return out, nil
}

// spotMachine is a 640x480 screen (a 96px grid, so B1 spans x 96-192, y 0-96)
// that shows the frames given, read after read.
func spotMachine(t *testing.T, s *liveScreen) map[string]tools.Tool {
	t.Helper()
	fastWatch(t)
	recheck := driftRecheck
	driftRecheck = time.Millisecond
	t.Cleanup(func() { driftRecheck = recheck })
	m := newMachine("linux", "xdotool")
	m.grab = s.grab
	byName, _ := newTools(t, m)
	if res := run(t, byName["screen_view"], map[string]any{}); res.IsError {
		t.Fatalf("screen_view: %s", res.ForLLM)
	}
	return byName
}

func screenAt(boxes ...image.Rectangle) *image.RGBA {
	img := solidFrame(640, 480, color.RGBA{90, 90, 90, 255})
	draw.Draw(img, image.Rect(0, 0, 10, 10), image.NewUniform(color.RGBA{0, 0, 0, 255}), image.Point{}, draw.Src)
	for _, b := range boxes {
		draw.Draw(img, b, image.NewUniform(color.RGBA{255, 255, 255, 255}), image.Point{}, draw.Src)
	}
	return img
}

var popup = image.Rect(100, 10, 180, 90) // most of B1

func TestClickRefusesASpotThatChangedSinceTheLook(t *testing.T) {
	byName := spotMachine(t, &liveScreen{frames: []*image.RGBA{screenAt(), screenAt(popup)}})
	res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"})
	if !res.IsError || !strings.Contains(res.ForLLM, "the spot B1 names has changed since f1 was taken") {
		t.Fatalf("a click on a covered spot went ahead: %s", res.ForLLM)
	}
}

func TestClickGoesThroughASpotStillMoving(t *testing.T) {
	moving := []*image.RGBA{screenAt()}
	for i := 0; i < 20; i++ {
		moving = append(moving, screenAt(popup), screenAt(image.Rect(100, 10, 180, 50)))
	}
	byName := spotMachine(t, &liveScreen{frames: moving})
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"}); res.IsError {
		t.Fatalf("a click on an animated spot was refused: %s", res.ForLLM)
	}
}

// Moving the pointer into a spot and then clicking it is the ordinary way to
// click, and the hover it causes is not the screen changing under the model.
func TestClickAfterHoveringTheSpotIsNotRefused(t *testing.T) {
	byName := spotMachine(t, &liveScreen{frames: []*image.RGBA{screenAt(), screenAt(popup)}})
	if res := run(t, byName["mouse"], map[string]any{"action": "move", "cell": "B1"}); res.IsError {
		t.Fatalf("move: %s", res.ForLLM)
	}
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"}); res.IsError {
		t.Fatalf("a click on the spot under this pointer was refused: %s", res.ForLLM)
	}
}

func TestUnchangedSpotClicks(t *testing.T) {
	byName := spotMachine(t, &liveScreen{frames: []*image.RGBA{screenAt(), screenAt(image.Rect(400, 300, 480, 380))}})
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"}); res.IsError {
		t.Fatalf("a change elsewhere refused the click: %s", res.ForLLM)
	}
}

// A frame the helper captured is not compared with one read in-process: the
// two are not guaranteed to be the same pixels.
func TestHelperFramesAreNotHeldToInProcessReads(t *testing.T) {
	m := shotMachine(t, 640, 480)
	s := &liveScreen{frames: []*image.RGBA{screenAt(popup)}, fail: true}
	m.grab = s.grab
	byName, _ := newTools(t, m)
	if res := run(t, byName["screen_view"], map[string]any{}); res.IsError {
		t.Fatalf("screen_view: %s", res.ForLLM)
	}
	fastWatch(t)
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"}); res.IsError {
		t.Fatalf("a helper frame was held to an in-process read: %s", res.ForLLM)
	}
}

// A hover is only exempt until the next look, which already shows it: a
// click, a look, and a click on the same spot is the "Next button in the same
// place" flow, where a stale picture is likeliest.
func TestHoverExemptionEndsWithTheNextLook(t *testing.T) {
	s := &liveScreen{frames: []*image.RGBA{screenAt()}}
	byName := spotMachine(t, s)
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"}); res.IsError {
		t.Fatalf("first click: %s", res.ForLLM)
	}
	if res := run(t, byName["screen_view"], map[string]any{}); res.IsError {
		t.Fatalf("screen_view: %s", res.ForLLM)
	}
	s.show(screenAt(popup))
	res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "B1"})
	if !res.IsError || !strings.Contains(res.ForLLM, "has changed since f2") {
		t.Fatalf("a spot covered after the last look was clicked: %s", res.ForLLM)
	}
}

// The last cell of a downscaled frame scales back to a rectangle that can
// round a pixel past the frame's edge; it must still be checked.
func TestEdgeCellOfADownscaledFrameIsChecked(t *testing.T) {
	big := func(cover bool) *image.RGBA {
		img := solidFrame(3200, 1200, color.RGBA{90, 90, 90, 255})
		draw.Draw(img, image.Rect(0, 0, 10, 10), image.NewUniform(color.RGBA{0, 0, 0, 255}), image.Point{}, draw.Src)
		if cover {
			draw.Draw(img, image.Rect(2900, 900, 3200, 1200), image.NewUniform(color.RGBA{255, 255, 255, 255}), image.Point{}, draw.Src)
		}
		return img
	}
	fastWatch(t)
	recheck := driftRecheck
	driftRecheck = time.Millisecond
	t.Cleanup(func() { driftRecheck = recheck })
	m := newMachine("linux", "xdotool")
	m.grab = (&liveScreen{frames: []*image.RGBA{big(false), big(true)}}).grab
	byName, _ := newTools(t, m)
	if res := run(t, byName["screen_view"], map[string]any{}); res.IsError {
		t.Fatalf("screen_view: %s", res.ForLLM)
	}
	view, _ := fitForModel(big(false))
	last := layoutFor(view.Bounds().Dx(), view.Bounds().Dy(), gridDivisions).lastCell()
	res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": last})
	if !res.IsError || !strings.Contains(res.ForLLM, "has changed since") {
		t.Fatalf("the edge cell %s was not checked: %s", last, res.ForLLM)
	}
}

// A zoomed cell is checked on its own patch of the screen. Zooming on B2
// crops (72,72)-(216,216) at ×2 under 60px cells, so zoomed A1 is native
// (72,72)-(102,102) and zoomed B1 the 30 pixels to its right.
func TestZoomedCellIsCheckedOnItsOwnPatch(t *testing.T) {
	for _, c := range []struct {
		name    string
		cover   image.Rectangle
		refused bool
	}{
		{"covered", image.Rect(72, 72, 102, 102), true},
		{"neighbour covered", image.Rect(102, 72, 132, 102), false},
		{"caret", image.Rect(80, 75, 82, 95), false},
	} {
		s := &liveScreen{frames: []*image.RGBA{screenAt()}}
		byName := spotMachine(t, s)
		if res := run(t, byName["screen_zoom"], map[string]any{"cell": "b2"}); res.IsError {
			t.Fatalf("screen_zoom: %s", res.ForLLM)
		}
		s.show(screenAt(c.cover))
		res := run(t, byName["mouse"], map[string]any{"action": "click", "cell": "A1"})
		if refused := res.IsError && strings.Contains(res.ForLLM, "has changed since"); refused != c.refused {
			t.Errorf("%s: refused=%v, want %v: %s", c.name, refused, c.refused, res.ForLLM)
		}
	}
}
