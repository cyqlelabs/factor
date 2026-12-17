package desktop

// Looking again after acting, without a model call.
//
// A click used to answer "the screen may have changed — screen_view to verify
// the result": the only way to learn that it had missed was another look, a
// full image and a round trip through the model. Where the screen can be read
// in-process (a 1080p frame in about 18 ms, a small region in under one) the
// pointer tool watches for itself and says whether anything moved and where,
// which is the same courtesy the browser's settle gives a page.

import (
	"context"
	"fmt"
	"image"
	"strings"
	"time"
)

// Click-watch bounds. Vars so the tests can shrink them; the bound matches the
// browser's settle after a click, and a change that lands in sixty
// milliseconds is reported in sixty milliseconds.
var (
	clickWatchBound = 1500 * time.Millisecond
	clickWatchPoll  = 60 * time.Millisecond
)

const (
	// pixelDelta is how far one channel must move for a pixel to count as
	// changed. Screens read over X are exact, so this only has to step over
	// the shading a hover or a fade passes through on its way somewhere.
	pixelDelta = 24
	// minChangedPixels is the least change that counts. A caret blinking is
	// about forty pixels and must not read as the click having done
	// something; a checkbox ticking is well over a hundred.
	minChangedPixels = 64
)

// screenDiff counts the pixels that differ between two images of one size —
// a frame and a region read later need not share an origin — and bounds
// them, in a's coordinates.
func screenDiff(a, b *image.RGBA) (n int, area image.Rectangle) {
	r, rb := a.Bounds(), b.Bounds()
	if r.Size() != rb.Size() {
		return r.Dx() * r.Dy(), r
	}
	for y := 0; y < r.Dy(); y++ {
		pa := a.Pix[a.PixOffset(r.Min.X, r.Min.Y+y):a.PixOffset(r.Max.X, r.Min.Y+y)]
		pb := b.Pix[b.PixOffset(rb.Min.X, rb.Min.Y+y):b.PixOffset(rb.Max.X, rb.Min.Y+y)]
		for i := 0; i < len(pa); i += 4 {
			if absDiff(pa[i], pb[i]) > pixelDelta || absDiff(pa[i+1], pb[i+1]) > pixelDelta || absDiff(pa[i+2], pb[i+2]) > pixelDelta {
				n++
				p := image.Pt(r.Min.X+i/4, r.Min.Y+y)
				area = area.Union(image.Rectangle{Min: p, Max: p.Add(image.Pt(1, 1))})
			}
		}
	}
	return n, area
}

func absDiff(a, b uint8) uint8 {
	if a > b {
		return a - b
	}
	return b - a
}

// watchable reads the whole screen before an action, or returns nil where it
// cannot be read in-process or reads as one colour — a blank capture would
// report "nothing changed" after every click. A Wayland session is not read
// at all: the X server there shows nothing, at full size, on every click.
func watchable(ctx context.Context, ctl Controller) *image.RGBA {
	if onCompositor(ctl) {
		return nil
	}
	before, err := grabScreen(ctx, ctl, image.Rectangle{})
	if err != nil {
		return nil
	}
	if _, flat := flatColor(before); flat {
		return nil
	}
	return before
}

// awaitScreenChange waits until the screen differs from before and has then
// held still for one poll, or until bound passes. It reports where the screen
// changed and whether it did.
func awaitScreenChange(ctx context.Context, ctl Controller, before *image.RGBA, bound time.Duration) (image.Rectangle, bool) {
	deadline := time.Now().Add(bound)
	last := before
	var area image.Rectangle
	changed := false
	for {
		select {
		case <-ctx.Done():
			return area, changed
		case <-time.After(clickWatchPoll):
		}
		now, err := grabScreen(ctx, ctl, image.Rectangle{})
		if err != nil {
			return area, changed
		}
		if n, a := screenDiff(before, now); n >= minChangedPixels {
			if changed {
				if still, _ := screenDiff(last, now); still < minChangedPixels {
					return a, true
				}
			}
			changed, area = true, a
		}
		if time.Now().After(deadline) {
			return area, changed
		}
		last = now
	}
}

// clickOutcome is what a pointer action says about the screen after it: what
// the watch saw where there was one, and the old advice where there was not.
func clickOutcome(ctx context.Context, ctl Controller, before *image.RGBA) string {
	if before == nil {
		return "The screen may have changed — screen_view to verify the result."
	}
	area, changed := awaitScreenChange(ctx, ctl, before, clickWatchBound)
	if !changed {
		return fmt.Sprintf("Nothing on screen changed within %s of it: it may have missed, or started something slow — "+
			"give a launch or a load a moment and screen_view before acting again.", clickWatchBound)
	}
	return fmt.Sprintf("The screen changed in the area %d,%d–%d,%d (%dx%d px); screen_view to see the result.",
		area.Min.X, area.Min.Y, area.Max.X, area.Max.Y, area.Dx(), area.Dy())
}

// Checking a named spot before acting on it.
//
// A cell is named off a picture, and the click lands seconds later — a model
// call later — on whatever is there by then. Frames older than the latest are
// refused by number, but the latest can be stale too: a notification slid
// over it, a window moved, a page finished loading. So before acting on a
// cell, the spot is read again and held to the picture it was named on.

const (
	// driftPercent is how much of the named spot must have changed for the
	// action to be refused: enough for a popup, a moved window or a page
	// that loaded under it, and well past a blinking caret or a clock.
	driftPercent = 10
)

// driftRecheck is how long a changed spot is given before it is read a
// second time. A var so the tests can shrink it.
var driftRecheck = 120 * time.Millisecond

// checkSpot refuses an action on the spot a cell names when that spot has
// changed since the frame it was named on, and held still since — a spot
// still moving is a video or an animation, which no picture can pin down,
// and is acted on as before. It checks nothing where the frame was not read
// in-process, where the comparison would mix two kinds of pixel, and where
// this pointer was last put inside the spot, since what changed there is its
// own hover.
func (v *visionState) checkSpot(ctx context.Context, ctl Controller, name string, area image.Rectangle) error {
	v.mu.Lock()
	raw, source, frame := v.raw, v.source, v.frame
	hovered := v.pointed && v.pointer.In(area)
	v.mu.Unlock()
	if raw == nil || source != fromGrab || hovered {
		return nil
	}
	// A cell scaled back from a downscaled view can round past the frame's
	// edge by a pixel.
	if area = area.Intersect(raw.Bounds()); area.Empty() {
		return nil
	}
	live, err := grabScreen(ctx, ctl, area)
	if err != nil {
		return nil
	}
	n, _ := screenDiff(raw.SubImage(area).(*image.RGBA), live)
	if n*100 < area.Dx()*area.Dy()*driftPercent {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(driftRecheck):
	}
	again, err := grabScreen(ctx, ctl, area)
	if err != nil {
		return nil
	}
	if moving, _ := screenDiff(live, again); moving >= minChangedPixels {
		return nil
	}
	return fmt.Errorf("the spot %s names has changed since f%d was taken (%d%% of it differs) — nothing was done; "+
		"run screen_view and name a cell on the new picture", strings.ToUpper(name), frame, n*100/(area.Dx()*area.Dy()))
}
