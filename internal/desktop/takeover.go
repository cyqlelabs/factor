package desktop

// Yielding to the user's hands.
//
// The desktop Factor drives is the one the user sits in front of, and they do
// not stop using it because a scheduled task started clicking. Input sent
// while their hand is on the mouse fights them for the machine: a click lands
// where they were heading rather than where the model aimed, pulls the
// pointer out from under a drag, or a keystroke goes to the window they just
// brought forward. So before each synthesized pointer or keyboard action the
// live pointer is read and held to where Factor last left it. Unmoved, nobody
// else has touched it, and the action goes ahead at the cost of one read.
// Moved, it is read again a moment later: still moving is a person using the
// mouse right now, and the action is refused; still is a person who moved it
// and let go, and the action goes ahead.
//
// The X screen saver's idle time looks like a cheaper answer and is not one.
// Factor's own XTest input resets it, so it cannot tell the user from the
// agent, and a video player keeping the screen awake resets it every few
// seconds, so a recent reading names nobody at all. Where the pointer moved,
// and whether it is moving still, is evidence only a hand produces.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// takeoverSettle is how long apart the two readings are when the pointer has
// moved. A hand using a mouse moves it by far more than pointerSlack in that
// time, and the wait is only paid when the pointer has moved since Factor
// last left it — once after somebody else used the mouse, not on every step
// of a task Factor is driving alone. A var so the tests can shrink it.
var takeoverSettle = 150 * time.Millisecond

// pointerSlack is how far the pointer may drift and still count as where it
// was. A warp lands exactly; the slack absorbs an optical sensor's jitter
// under a resting hand, which is not somebody using the mouse.
const pointerSlack = 3

// errNoPointer is a controller with no way to read the pointer here.
var errNoPointer = errors.New("the pointer cannot be read here")

// pointerReader is a controller that can say where the pointer is now, in the
// units it is moved in. Only the X11 controller is one: on Windows and macOS
// a reading would be a PowerShell or a helper spawned per look — twice when
// the pointer moved — and on Wayland there is no pointer an outside client
// may read, so detection there is simply off and every action goes ahead.
type pointerReader interface {
	pointerAt(ctx context.Context) (Point, error)
}

// pointerTrail is where Factor last left the pointer. It is one per process
// rather than one per conversation: the lease lets one conversation drive at
// a time, and what the next one needs to know is where the last of them,
// whichever it was, left it.
type pointerTrail struct {
	mu    sync.Mutex
	at    Point
	known bool
}

// note records where Factor left the pointer.
func (p *pointerTrail) note(at Point) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at, p.known = at, true
}

func (p *pointerTrail) last() (Point, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.at, p.known
}

// near says two readings are one place, give or take the slack.
func near(a, b Point) bool {
	return absInt(a.X-b.X) <= pointerSlack && absInt(a.Y-b.Y) <= pointerSlack
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// handsOnError is the user moving the mouse at the moment Factor meant to act.
type handsOnError struct {
	from, to Point
	within   time.Duration
}

func (e *handsOnError) Error() string {
	return fmt.Sprintf("the user is using the mouse right now: the pointer moved from %d,%d to %d,%d within %s without Factor touching it, so nothing was sent. "+
		"Do not retry in a tight loop — give them a moment and look again, or ask whether to go ahead; "+
		"pass force=true only if they asked you to act while they are using it.",
		e.from.X, e.from.Y, e.to.X, e.to.Y, e.within)
}

// yieldToUser refuses synthesized input while somebody else is moving the
// pointer, and is silent otherwise. force skips it, for a user who asked
// Factor to act regardless. It checks nothing where the pointer cannot be
// read: an unreadable pointer is no evidence of a hand on it.
//
// With no record of where Factor left the pointer — the first action of a
// process — it reads twice as it would after a move, since that first action
// is exactly a scheduled task or a fresh gateway starting work on a screen
// somebody may be using.
func (d *deps) yieldToUser(ctx context.Context, force bool) error {
	if force {
		return nil
	}
	r, ok := d.ctl.(pointerReader)
	if !ok {
		return nil
	}
	first, err := r.pointerAt(ctx)
	if err != nil {
		return nil
	}
	left, known := d.trail.last()
	if known && near(first, left) {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(takeoverSettle):
	}
	again, err := r.pointerAt(ctx)
	if err != nil {
		return nil
	}
	if !near(again, first) {
		slog.Info("desktop input withheld: the user is moving the mouse", "from", first, "to", again)
		return &handsOnError{from: first, to: again, within: takeoverSettle}
	}
	if known {
		slog.Info("the pointer was moved since Factor last left it and is still now; going ahead", "left", left, "now", again)
	}
	d.trail.note(again)
	return nil
}

// moved records a pointer action Factor just made: where it put the pointer,
// when it put it anywhere.
func (d *deps) moved(at *Point) {
	if at != nil {
		d.trail.note(*at)
	}
}

// parseMouseLocation reads xdotool's answer, "x:812 y:440 screen:0
// window:65011718", or its --shell form, one KEY=value a line.
func parseMouseLocation(out string) (Point, error) {
	var p Point
	var hasX, hasY bool
	for _, field := range strings.Fields(out) {
		key, value, ok := strings.Cut(field, ":")
		if !ok {
			key, value, ok = strings.Cut(field, "=")
		}
		if !ok || value == "" {
			continue
		}
		n := atoi(value)
		if n == 0 && strings.Trim(value, "-0") != "" {
			continue
		}
		switch strings.ToLower(key) {
		case "x":
			p.X, hasX = n, true
		case "y":
			p.Y, hasY = n, true
		}
	}
	if !hasX || !hasY {
		return Point{}, fmt.Errorf("unexpected xdotool output %q", strings.TrimSpace(out))
	}
	return p, nil
}
