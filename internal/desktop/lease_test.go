package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/decision"
	"github.com/cyqlelabs/factor/internal/tools"
)

// fakeClock is a time the test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// testLease is a lease on a clock the test moves, let go of when the test
// ends: a lock file left open would keep Windows from removing the test's
// directory.
func testLease(t *testing.T, path string, clock *fakeClock) *inputLease {
	t.Helper()
	l := newInputLease(path)
	l.now = clock.now
	t.Cleanup(func() { dropLease(l) })
	return l
}

func dropLease(l *inputLease) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseLocked()
}

// freeDesktop lets a tool set's lease go, as a minute of quiet from its
// holder would.
func freeDesktop(byName map[string]tools.Tool) {
	dropLease(byName["mouse"].(*mouseTool).lease)
}

func asBusy(t *testing.T, err error) *busyError {
	t.Helper()
	var busy *busyError
	if !errors.As(err, &busy) {
		t.Fatalf("want the desktop refused as busy, got %v", err)
	}
	return busy
}

func TestLeaseKeepsTheDesktopForItsHolder(t *testing.T) {
	clock := newFakeClock()
	l := testLease(t, "", clock)
	if err := l.hold("telegram:5550142"); err != nil {
		t.Fatal(err)
	}
	clock.advance(12 * time.Second)
	if err := l.hold("telegram:5550142"); err != nil {
		t.Fatalf("the holder was refused its own desktop: %v", err)
	}
	clock.advance(12 * time.Second)
	err := l.hold("cron:nightly")
	busy := asBusy(t, err)
	if busy.other {
		t.Error("a conversation in this process was reported as another process")
	}
	msg := err.Error()
	for _, want := range []string{
		"in use by a Telegram chat", "another conversation of this Factor",
		"12 seconds ago", "in about 48 seconds", "Nothing was sent", "Do not retry in a loop", "Looking (screen_view",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q: %s", want, msg)
		}
	}
	// The refusal may be read where somebody else can hear it: the channel
	// is said, the chat is not.
	if strings.Contains(msg, "5550142") {
		t.Errorf("the refusal named the chat: %s", msg)
	}
}

// One microphone runs under several session keys; the room flipping between
// two of the user's sentences must not lock them out of their own screen.
func TestLeaseTreatsTheMicrophoneAsOneHolder(t *testing.T) {
	l := testLease(t, "", newFakeClock())
	for _, key := range []string{"voice:local", "voice:local:room", "voice:local:roxana"} {
		if err := l.hold(key); err != nil {
			t.Fatalf("%s refused: %v", key, err)
		}
	}
	if err := l.hold("telegram:1"); !strings.Contains(fmt.Sprint(err), "the spoken conversation at this machine") {
		t.Errorf("another chat was let in, or not told who has it: %v", err)
	}
}

func TestLeaseLapsesWhenItsHolderGoesQuiet(t *testing.T) {
	clock := newFakeClock()
	l := testLease(t, "", clock)
	if err := l.hold("telegram:1"); err != nil {
		t.Fatal(err)
	}
	clock.advance(leaseTTL - time.Second)
	if err := l.hold("job:j1-ab12"); err == nil {
		t.Fatal("the desktop was handed over before its holder's minute was up")
	}
	clock.advance(2 * time.Second)
	if err := l.hold("job:j1-ab12"); err != nil {
		t.Fatalf("a lapsed lease still kept the job out: %v", err)
	}
	if err := l.hold("telegram:1"); !strings.Contains(fmt.Sprint(err), "a background job") {
		t.Errorf("the old holder was not refused by the new one: %v", err)
	}
}

func TestLookingRenewsOnlyTheHolder(t *testing.T) {
	clock := newFakeClock()
	l := testLease(t, "", clock)
	if err := l.hold("telegram:1"); err != nil {
		t.Fatal(err)
	}
	clock.advance(50 * time.Second)
	l.touch("telegram:1")
	clock.advance(50 * time.Second)
	if err := l.hold("cron:x"); err == nil {
		t.Fatal("a look by the holder did not keep the desktop")
	}
	// A look from anyone else takes nothing.
	l.touch("cron:x")
	clock.advance(11 * time.Second)
	if err := l.hold("cli:direct"); err != nil {
		t.Fatalf("a look by another conversation held the desktop: %v", err)
	}
	// Nor does the holder's look revive a lease that has already lapsed.
	clock.advance(leaseTTL + time.Second)
	l.touch("cli:direct")
	if err := l.hold("phone:+15550100"); err != nil {
		t.Fatalf("a look revived a lapsed lease: %v", err)
	}
}

// A second handle on the lock file is what another process is: flock and
// LockFileEx both belong to the handle, not the process.
func TestLeaseShutsOutAnotherHolderOfTheLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "home", "desktop.lock")
	clock := newFakeClock()
	first := testLease(t, path, clock)
	second := testLease(t, path, clock)
	if err := first.hold("telegram:1"); err != nil {
		t.Fatal(err)
	}
	err := second.hold("cron:x")
	busy := asBusy(t, err)
	if !busy.other || busy.pid != os.Getpid() || busy.who != "a Telegram chat" {
		t.Errorf("the refusal does not name the holder: %+v", busy)
	}
	for _, want := range []string{
		fmt.Sprintf("a Telegram chat in another Factor process (pid %d)", os.Getpid()), "in about 60 seconds",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %s", want, err)
		}
	}

	var owner leaseOwner
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &owner) != nil || owner.PID != os.Getpid() || owner.Who != "a Telegram chat" ||
		!owner.Expires.Equal(clock.now().Add(leaseTTL)) {
		t.Errorf("the lock file says %q", data)
	}

	// Once the first lapses, it lets go of the lock as well as the lease.
	clock.advance(leaseTTL + time.Second)
	first.lapse()
	if err := second.hold("cron:x"); err != nil {
		t.Fatalf("a lapsed lease kept the lock: %v", err)
	}
	if err := first.hold("telegram:1"); !asBusy(t, err).other {
		t.Errorf("the first handle was not shut out in turn: %v", err)
	}
}

// The lapse timer can fire while the lease is still being renewed; it must
// wait out the rest of the lease rather than drop it.
func TestLapseWaitsOutARenewedLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.lock")
	clock := newFakeClock()
	l := testLease(t, path, clock)
	if err := l.hold("telegram:1"); err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Second)
	l.lapse()
	if !l.held || l.file == nil {
		t.Fatal("a lease with half its time left was dropped")
	}
	clock.advance(31 * time.Second)
	l.lapse()
	if l.held || l.file != nil {
		t.Fatal("a lapsed lease kept its lock")
	}
	l.lapse() // nothing held: nothing to do
}

// The timer is what lets another process in: nobody in this process may ask
// for the desktop again for hours.
func TestLeaseLetsGoOfTheLockWhenItLapses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.lock")
	first := newInputLease(path)
	first.ttl = 500 * time.Millisecond // longer than a busy machine pauses before the second asks
	t.Cleanup(func() { dropLease(first) })
	second := newInputLease(path)
	t.Cleanup(func() { dropLease(second) })

	if err := first.hold("telegram:1"); err != nil {
		t.Fatal(err)
	}
	if err := second.hold("cron:x"); err == nil {
		t.Fatal("the second handle took a held lock")
	}
	deadline := time.Now().Add(5 * time.Second)
	for second.hold("cron:x") != nil {
		if time.Now().After(deadline) {
			t.Fatal("the lapsed lease never let go of the lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.mu.Lock()
	held := first.held
	first.mu.Unlock()
	if held {
		t.Error("the lapsed lease still thinks it holds the desktop")
	}
}

// A lock file nobody holds is free, whatever it says: it is the record of a
// Factor that has gone.
func TestLeaseTakesAStaleLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.lock")
	stale := `{"pid": 999999, "who": "a phone call, from a process that crashed", "expires": "2026-12-19T09:00:30Z"}`
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	l := testLease(t, path, newFakeClock())
	if err := l.hold("telegram:1"); err != nil {
		t.Fatalf("a stale lock file kept the desktop: %v", err)
	}
	var owner leaseOwner
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &owner); err != nil || owner.PID != os.Getpid() || owner.Who != "a Telegram chat" {
		t.Errorf("the record was not replaced whole: %q (%v)", data, err)
	}
}

// A home the lock cannot be made in still leaves the lease ordering this
// process's conversations: a read-only disk must not stop the user's work.
func TestLeaseWithoutALockFileStillOrdersThisProcess(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l := testLease(t, filepath.Join(blocker, "desktop.lock"), newFakeClock())
	if err := l.hold("telegram:1"); err != nil {
		t.Fatalf("an unusable lock file stopped the holder: %v", err)
	}
	if !l.warned {
		t.Error("the unusable lock was not reported")
	}
	if err := l.hold("cron:x"); asBusy(t, err).other {
		t.Errorf("refused as another process with no lock held: %v", err)
	}
	if err := l.hold("telegram:1"); err != nil {
		t.Fatalf("the holder was refused: %v", err)
	}
}

func TestDescribeSessionSaysTheChannelOnly(t *testing.T) {
	for key, want := range map[string]string{
		"":                       "a tool call outside any conversation",
		"telegram:5550142":       "a Telegram chat",
		"voice:local:room":       "the spoken conversation at this machine",
		"phone:+15550100":        "a phone call",
		"cli:direct":             "the terminal chat",
		"job:j4-9f2c":            "a background job",
		"cron:backup":            "a scheduled task",
		"system:heartbeat":       "the heartbeat check",
		"a2a:abcd:ctx-1":         "a task from another agent",
		"matrix:!room:server.io": "the matrix conversation",
	} {
		if got := describeSession(key); got != want {
			t.Errorf("describeSession(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestBusyErrorSaysWhatItKnows(t *testing.T) {
	for _, c := range []struct {
		err  busyError
		want []string
	}{
		{busyError{other: true}, []string{"in use by another Factor process.", "lapses a minute after it last acts"}},
		{busyError{other: true, who: "a scheduled task", pid: 77, known: true, left: -time.Second},
			[]string{"a scheduled task in another Factor process (pid 77)", "is lapsing now"}},
		{busyError{who: "a Telegram chat", idle: 300 * time.Millisecond, left: 400 * time.Millisecond, known: true},
			[]string{"acted on the screen just now", "in about a second"}},
	} {
		msg := c.err.Error()
		for _, want := range c.want {
			if !strings.Contains(msg, want) {
				t.Errorf("%+v: lacks %q: %s", c.err, want, msg)
			}
		}
	}
}

// leaseChildEnv makes the test binary a second Factor holding the desktop.
const leaseChildEnv = "FACTOR_DESKTOP_LEASE_CHILD"

// The point of the kernel's lock: a Factor killed mid-task lets go of the
// screen at once, with nothing for the next one to wait out.
func TestLeaseAcrossProcesses(t *testing.T) {
	if path := os.Getenv(leaseChildEnv); path != "" {
		l := newInputLease(path)
		if err := l.hold("telegram:7"); err != nil {
			fmt.Println("refused:", err)
			os.Exit(1)
		}
		fmt.Println("held")
		_, _ = io.Copy(io.Discard, os.Stdin) // hold it until killed
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "desktop.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLeaseAcrossProcesses$")
	cmd.Env = append(os.Environ(), leaseChildEnv+"="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if strings.TrimSpace(line) != "held" {
		t.Fatalf("the child did not take the desktop: %q %v", line, err)
	}

	l := testLease(t, path, &fakeClock{t: time.Now()})
	busy := asBusy(t, l.hold("cron:x"))
	if !busy.other || busy.pid != cmd.Process.Pid || busy.who != "a Telegram chat" || !busy.known {
		t.Errorf("the other process was not named: %+v", busy)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waited = true
	// Windows may release a dead process's locks a moment after it is
	// reaped; Linux and macOS do it as the descriptor closes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := l.hold("cron:x")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lock outlived the process that held it: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Every tool that changes something on the screen waits for the desktop;
// looking, reading and notifying are open to every conversation.
func TestMutatingToolsWaitForTheDesktop(t *testing.T) {
	m := newMachine("linux", "xdotool", "wmctrl", "xclip", "xdg-open", "notify-send")
	m.outputs["wmctrl -l"] = wmctrlOutput
	m.outputs["xclip -selection clipboard -o"] = "copied"
	byName, _ := newTools(t, m)
	holder := tools.WithToolContext(context.Background(), tools.ToolContext{SessionKey: "telegram:1"})
	job := tools.WithToolContext(context.Background(), tools.ToolContext{SessionKey: "job:j1-ab12"})

	if res := byName["mouse"].Execute(holder, map[string]any{"action": "click", "x": 5, "y": 5}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	mutating := []struct {
		tool string
		args map[string]any
	}{
		{"mouse", map[string]any{"action": "click", "x": 5, "y": 5}},
		{"mouse", map[string]any{"action": "click", "element": "e1"}},
		{"type_text", map[string]any{"text": "hi"}},
		{"press_key", map[string]any{"keys": "Return"}},
		{"window_control", map[string]any{"action": "focus", "window": "you@box"}},
		{"clipboard", map[string]any{"action": "set", "text": "x"}},
		{"open", map[string]any{"target": "https://example.com"}},
	}
	for _, c := range mutating {
		m.calls = nil
		res := byName[c.tool].Execute(job, c.args)
		if !res.IsError || !strings.Contains(res.ForLLM, "in use by a Telegram chat") {
			t.Errorf("%s %v from another conversation: %s", c.tool, c.args, res.ForLLM)
		}
		if len(m.calls) != 0 {
			t.Errorf("%s refused, but ran %v", c.tool, m.calls)
		}
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"window_list", map[string]any{}},
		{"desktop_info", map[string]any{}},
		{"clipboard", map[string]any{"action": "get"}},
		{"notify", map[string]any{"title": "done"}},
	} {
		if res := byName[c.tool].Execute(job, c.args); res.IsError {
			t.Errorf("%s was refused to another conversation: %s", c.tool, res.ForLLM)
		}
	}
	for _, c := range mutating {
		if c.args["element"] != nil {
			continue // no tree to take it from; that is another test's refusal
		}
		if res := byName[c.tool].Execute(holder, c.args); res.IsError {
			t.Errorf("%s refused to the holder: %s", c.tool, res.ForLLM)
		}
	}

	freeDesktop(byName)
	if res := byName["mouse"].Execute(job, map[string]any{"action": "click", "x": 5, "y": 5}); res.IsError {
		t.Errorf("the job was kept off a free desktop: %s", res.ForLLM)
	}
}

// The holder's looks between two clicks are part of driving, and keep the
// desktop while its model thinks over what it saw.
func TestLookingKeepsTheDesktopBetweenClicks(t *testing.T) {
	m := newMachine("linux", "xdotool", "wmctrl")
	m.outputs["wmctrl -l"] = wmctrlOutput
	byName, _ := newTools(t, m)
	clock := newFakeClock()
	byName["mouse"].(*mouseTool).lease.now = clock.now
	t.Cleanup(func() { freeDesktop(byName) })
	holder := tools.WithToolContext(context.Background(), tools.ToolContext{SessionKey: "telegram:1"})
	other := tools.WithToolContext(context.Background(), tools.ToolContext{SessionKey: "cron:x"})
	click := map[string]any{"action": "click", "x": 5, "y": 5}

	if res := byName["mouse"].Execute(holder, click); res.IsError {
		t.Fatal(res.ForLLM)
	}
	clock.advance(50 * time.Second)
	byName["window_list"].Execute(holder, map[string]any{})
	clock.advance(50 * time.Second)
	if res := byName["mouse"].Execute(other, click); !res.IsError {
		t.Fatal("the holder's look did not keep the desktop")
	}
	clock.advance(11 * time.Second)
	if res := byName["mouse"].Execute(other, click); res.IsError {
		t.Fatalf("the desktop outlived the holder's minute: %s", res.ForLLM)
	}
}

func TestDesktopRunWaitsForTheDesktop(t *testing.T) {
	w := accountWindow()
	clock := newFakeClock()
	var lease *inputLease
	b := &script{decide: func(step int, _ *decision.Request) (string, string, float64) {
		if step == 0 {
			return opCheck, "Remember me", 0.95
		}
		if step == 1 {
			// A minute passes inside one step, and a chat takes the
			// screen the run had stopped renewing.
			clock.advance(leaseTTL + time.Second)
			if err := lease.hold("telegram:9"); err != nil {
				t.Errorf("the chat could not take a lapsed desktop: %v", err)
			}
		}
		return opExpand, "Advanced", 0.95
	}}
	byName := runTools(t, w, b, nil)
	lease = byName["desktop_run"].(*runTool).lease
	lease.now = clock.now
	t.Cleanup(func() { dropLease(lease) })
	cron := tools.WithToolContext(context.Background(), tools.ToolContext{SessionKey: "cron:x"})

	res := runDesktop(t, byName, cron, map[string]any{})
	if res.IsError || !strings.Contains(res.ForLLM, "desktop_run stopped: the desktop is in use by a Telegram chat") ||
		!strings.Contains(res.ForLLM, "Steps (2)") {
		t.Fatalf("a run that lost the desktop: %s", res.ForLLM)
	}

	acted := len(w.acted)
	res = runDesktop(t, byName, cron, map[string]any{})
	if !res.IsError || !strings.Contains(res.ForLLM, "in use by a Telegram chat") || len(w.acted) != acted {
		t.Errorf("a run started on a desktop somebody else holds: %s (acted %v)", res.ForLLM, w.acted)
	}
}
