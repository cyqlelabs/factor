package desktop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/tools"
)

// hand is the user's mouse: each reading of the pointer takes the next
// position off the list, and the last one holds.
type hand struct {
	mu    sync.Mutex
	at    []Point
	reads int
	// failFrom fails every reading from this one on; 0 never fails.
	failFrom int
}

func (h *hand) read(context.Context) (Point, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads++
	if h.failFrom > 0 && h.reads >= h.failFrom {
		return Point{}, errors.New("the X server went away")
	}
	return h.at[min(h.reads-1, len(h.at)-1)], nil
}

// then scripts the next readings and starts counting them afresh.
func (h *hand) then(at ...Point) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at, h.reads, h.failFrom = at, 0, 0
}

func (h *hand) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads
}

// quickSettle shrinks the wait between the two readings for a test.
func quickSettle(t *testing.T) {
	t.Helper()
	old := takeoverSettle
	takeoverSettle = time.Millisecond
	t.Cleanup(func() { takeoverSettle = old })
}

func handTools(t *testing.T) (map[string]tools.Tool, *fakeMachine, *hand) {
	t.Helper()
	quickSettle(t)
	m := newMachine("linux", "xdotool")
	h := &hand{at: []Point{{0, 0}}}
	m.pointer = h.read
	byName, _ := newTools(t, m)
	return byName, m, h
}

func click(x, y int) map[string]any { return map[string]any{"action": "click", "x": x, "y": y} }

func TestTakeoverGoesAheadWhereFactorLeftThePointer(t *testing.T) {
	byName, _, h := handTools(t)

	// The first action of a process has nothing to compare with, so the
	// pointer is read twice; it is still, and the click goes ahead.
	h.then(Point{10, 10})
	if res := run(t, byName["mouse"], click(100, 100)); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if h.count() != 2 {
		t.Errorf("read the pointer %d times with nothing to compare it to, want 2", h.count())
	}
	// Factor left it at 100,100, and it is still there: one reading.
	h.then(Point{100, 100})
	if res := run(t, byName["mouse"], click(200, 200)); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if h.count() != 1 {
		t.Errorf("read an unmoved pointer %d times, want 1", h.count())
	}
	// A pixel or two off is a resting hand's sensor, not a hand moving.
	h.then(Point{201, 198})
	if res := run(t, byName["mouse"], map[string]any{"action": "move", "x": 50, "y": 60}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if h.count() != 1 {
		t.Errorf("jitter was read as a move: %d readings", h.count())
	}
}

func TestTakeoverGoesAheadOnceTheUserLetGo(t *testing.T) {
	byName, m, h := handTools(t)
	h.then(Point{100, 100})
	run(t, byName["mouse"], click(100, 100))

	// The user moved it and has let go: two readings agree, so the click
	// goes ahead.
	h.then(Point{640, 300})
	m.calls = nil
	if res := run(t, byName["mouse"], map[string]any{"action": "right_click"}); res.IsError {
		t.Fatalf("a mouse the user let go of: %s", res.ForLLM)
	}
	if h.count() != 2 || !m.ranWith("xdotool click 3") {
		t.Errorf("readings %d, calls %v", h.count(), m.calls)
	}
	// Where they let go is where Factor now knows the pointer to be.
	h.then(Point{640, 300})
	if res := run(t, byName["mouse"], map[string]any{"action": "right_click"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	if h.count() != 1 {
		t.Errorf("the place the user left it was not remembered: %d readings", h.count())
	}
}

func TestTakeoverRefusesWhileTheUserIsMoving(t *testing.T) {
	byName, m, h := handTools(t)
	h.then(Point{100, 100})
	run(t, byName["mouse"], click(100, 100))

	moving := []Point{{300, 300}, {340, 320}}
	h.then(moving...)
	m.calls = nil
	res := run(t, byName["mouse"], click(500, 500))
	if !res.IsError {
		t.Fatal("clicked under the user's hand")
	}
	for _, want := range []string{"using the mouse right now", "from 300,300 to 340,320", "nothing was sent", "tight loop", "force=true"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("refusal lacks %q: %s", want, res.ForLLM)
		}
	}
	if m.ranWith("mousemove") || m.ranWith("xdotool click") {
		t.Errorf("sent input under the user's hand: %v", m.calls)
	}

	// Keystrokes go wherever the focus is, and the hand on the mouse is
	// how the focus moves.
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"type_text", map[string]any{"text": "hello"}},
		{"press_key", map[string]any{"keys": "ctrl+s"}},
		{"mouse", map[string]any{"action": "move", "x": 1, "y": 1}},
		{"mouse", map[string]any{"action": "scroll_down"}},
	} {
		h.then(moving...)
		m.calls = nil
		if res := run(t, byName[c.tool], c.args); !res.IsError || !strings.Contains(res.ForLLM, "using the mouse right now") {
			t.Errorf("%s %v went ahead: %s", c.tool, c.args, res.ForLLM)
		}
		if len(m.calls) != 0 {
			t.Errorf("%s refused, but ran %v", c.tool, m.calls)
		}
	}

	// Asked to act regardless, it does, without reading the pointer at all.
	for _, c := range []struct {
		tool, sent string
		args       map[string]any
	}{
		{"mouse", "xdotool click 1", map[string]any{"action": "click", "x": 9, "y": 9, "force": true}},
		{"type_text", "xdotool type", map[string]any{"text": "hello", "force": true}},
		{"press_key", "xdotool key", map[string]any{"keys": "ctrl+s", "force": true}},
	} {
		h.then(moving...)
		m.calls = nil
		if res := run(t, byName[c.tool], c.args); res.IsError {
			t.Errorf("%s with force: %s", c.tool, res.ForLLM)
		}
		if h.count() != 0 || !m.ranWith(c.sent) {
			t.Errorf("%s with force: %d readings, calls %v", c.tool, h.count(), m.calls)
		}
	}
}

func TestTakeoverStandsAsideWithoutAPointer(t *testing.T) {
	quickSettle(t)

	// A controller that cannot read the pointer acts as it always did.
	mac := newMachine("darwin", "cliclick")
	h := &hand{at: []Point{{1, 1}, {500, 500}}}
	mac.pointer = h.read
	byName, _ := newTools(t, mac)
	if res := run(t, byName["mouse"], click(5, 5)); res.IsError {
		t.Fatalf("macOS: %s", res.ForLLM)
	}
	if h.count() != 0 {
		t.Error("read a pointer the macOS controller does not offer")
	}

	// A Wayland session has no pointer to read, even with an X reader set.
	wl := newMachine("linux", "xdotool")
	wl.env = map[string]string{"WAYLAND_DISPLAY": "wayland-0"}
	wl.pointer = h.read
	byName, _ = newTools(t, wl)
	h.then(Point{1, 1}, Point{500, 500})
	run(t, byName["mouse"], click(5, 5))
	if h.count() != 0 {
		t.Error("read the pointer on Wayland")
	}

	// A reading that fails is no evidence of a hand: the first, or the
	// second.
	byName, m, h := handTools(t)
	h.then(Point{1, 1})
	h.failFrom = 1
	if res := run(t, byName["mouse"], click(5, 5)); res.IsError || !m.ranWith("xdotool click 1") {
		t.Errorf("an unreadable pointer stopped the click: %s", res.ForLLM)
	}
	h.then(Point{300, 300}, Point{400, 400})
	h.failFrom = 2
	if res := run(t, byName["mouse"], click(5, 5)); res.IsError {
		t.Errorf("a failed second reading stopped the click: %s", res.ForLLM)
	}
}

// The X reader falling over leaves xdotool to answer, in either of the forms
// it prints.
func TestPointerAtFallsBackToXdotool(t *testing.T) {
	m := newMachine("linux", "xdotool")
	m.pointer = func(context.Context) (Point, error) { return Point{}, errors.New("no MIT-SHM, no anything") }
	m.outputs["xdotool getmouselocation"] = "x:812 y:440 screen:0 window:65011718\n"
	ctl := NewController(m.Env()).(*linuxController)
	if p, err := ctl.pointerAt(context.Background()); err != nil || p != (Point{812, 440}) {
		t.Errorf("pointerAt = %v, %v", p, err)
	}
	m.pointer = func(context.Context) (Point, error) { return Point{7, 8}, nil }
	ctl = NewController(m.Env()).(*linuxController)
	m.calls = nil
	if p, err := ctl.pointerAt(context.Background()); err != nil || p != (Point{7, 8}) || len(m.calls) != 0 {
		t.Errorf("the in-process reading was not preferred: %v, %v, %v", p, err, m.calls)
	}

	m.pointer = nil
	m.errs["xdotool getmouselocation"] = errors.New("Can't open display")
	ctl = NewController(m.Env()).(*linuxController)
	if _, err := ctl.pointerAt(context.Background()); err == nil {
		t.Error("a failing xdotool was read as a position")
	}
	bare := NewController(newMachine("linux").Env()).(*linuxController)
	if _, err := bare.pointerAt(context.Background()); !errors.Is(err, errNoPointer) {
		t.Errorf("no reader at all: %v", err)
	}

	for out, want := range map[string]Point{
		"x:812 y:440 screen:0 window:65011718": {812, 440},
		"X=5\nY=7\nSCREEN=0\nWINDOW=99\n":      {5, 7},
		"x:-12 y:0 screen:1 window:3":          {-12, 0},
	} {
		if p, err := parseMouseLocation(out); err != nil || p != want {
			t.Errorf("parseMouseLocation(%q) = %v, %v", out, p, err)
		}
	}
	for _, out := range []string{"", "x:12", "x:abc y:3", "window:3"} {
		if _, err := parseMouseLocation(out); err == nil {
			t.Errorf("parseMouseLocation(%q) read a position", out)
		}
	}
}

// A turn cancelled while the pointer is being watched stops there.
func TestTakeoverStopsWithItsTurn(t *testing.T) {
	old := takeoverSettle
	takeoverSettle = time.Hour
	t.Cleanup(func() { takeoverSettle = old })
	m := newMachine("linux", "xdotool")
	h := &hand{at: []Point{{300, 300}}}
	m.pointer = h.read
	d := &deps{ctl: NewController(m.Env())}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.yieldToUser(ctx, false); !errors.Is(err, context.Canceled) {
		t.Errorf("yieldToUser = %v", err)
	}
}

// A control pressed through the application never touches the pointer and
// never waits for it; the pointer fallback, and keystrokes into a field that
// will not take a direct write, do.
func TestTakeoverOnListedControls(t *testing.T) {
	quickSettle(t)
	m := shotMachine(t, 640, 480)
	h := &hand{at: []Point{{0, 0}}}
	m.pointer = h.read
	acc := &fakeAccessor{tree: formTree(), do: map[string]func(Element, Act) (Outcome, error){
		ActSetText: func(Element, Act) (Outcome, error) { return Outcome{}, ErrRefused },
	}}
	byName := a11yTools(t, m, acc)
	viewTree(t, byName)
	run(t, byName["mouse"], click(100, 100))

	moving := []Point{{300, 300}, {340, 320}}
	h.then(moving...)
	if res := run(t, byName["mouse"], map[string]any{"action": "click", "element": "e3"}); res.IsError || h.count() != 0 {
		t.Errorf("a press through the application waited for the pointer: %s (%d readings)", res.ForLLM, h.count())
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"mouse", map[string]any{"action": "right_click", "element": "e3"}},
		{"mouse", map[string]any{"action": "move", "element": "e3"}},
		{"type_text", map[string]any{"text": "notes.md", "element": "e1"}},
	} {
		h.then(moving...)
		m.calls = nil
		before := len(acc.calls)
		res := run(t, byName[c.tool], c.args)
		if !res.IsError || !strings.Contains(res.ForLLM, "using the mouse right now") {
			t.Errorf("%s %v went ahead under the user's hand: %s", c.tool, c.args, res.ForLLM)
		}
		if m.ranWith("xdotool") {
			t.Errorf("%s refused, but ran %v", c.tool, m.calls)
		}
		if c.tool == "type_text" && strings.Join(acc.calls[before:], ";") != "settext File name notes.md" {
			t.Errorf("the field was touched before the pointer was checked: %v", acc.calls[before:])
		}
	}
	// With the hand gone, the pointer fallback records where it left the
	// pointer, so the next action reads it once.
	h.then(Point{300, 300})
	if res := run(t, byName["mouse"], map[string]any{"action": "right_click", "element": "e3"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	_, last := byName["mouse"].(*mouseTool).trail.last()
	if !last {
		t.Fatal("the pointer fallback did not record where it left the pointer")
	}
	at, _ := byName["mouse"].(*mouseTool).trail.last()
	h.then(at)
	if res := run(t, byName["mouse"], map[string]any{"action": "right_click"}); res.IsError || h.count() != 1 {
		t.Errorf("the pointer was not where the fallback left it: %s (%d readings)", res.ForLLM, h.count())
	}
}
