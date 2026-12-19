package desktop

// One actor on the desktop at a time.
//
// The agent loop allows one live turn per conversation, and that is all it
// promises: a Telegram turn, a spoken one, a delegated job and a scheduled
// task are four conversations, and nothing stopped all four from clicking and
// typing into the one screen at once — nor a `factor chat` in a terminal from
// doing it beside the gateway. Synthesized input has no owner once it is
// sent: a keystroke goes to whichever window has focus, and a click from one
// turn moves the focus another is typing into, so two of them interleaved
// produce a third thing neither asked for. The lease gives the screen a
// holder: the conversation that acted on it last keeps it while it is still
// working, every other one is told who has it and for how long, and looking
// stays open to all of them, since a look changes nothing.
//
// Within a process the lease is a mutex and a clock. Across processes it is
// an advisory lock on ~/.factor/desktop.lock, held exactly as long as the
// lease is: the kernel lets go of it the moment its holder exits, crashes or
// is killed, so a Factor that died mid-task never leaves the screen locked.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/tools"
)

// leaseTTL is how long the desktop stays with the conversation that last used
// it. A turn driving the screen spends most of its time between actions
// waiting on a model: one round trip with a screenshot attached is commonly
// ten to thirty seconds, and a slow or reasoning model takes longer, so
// anything much shorter hands the screen to somebody else in the middle of a
// task. Much longer, and a conversation that has finished keeps every other
// one waiting for nothing: a minute is the length of a pause, not of an
// abandoned task. Looking renews it for the conversation holding it, so the
// gap the minute has to cover is one model call, not the two or three of a
// look, a zoom and a click.
const leaseTTL = 60 * time.Second

// errLockHeld is the cross-process lock taken by another holder.
var errLockHeld = errors.New("the desktop lock is held")

// inputLease is who may send input to the desktop right now.
type inputLease struct {
	mu sync.Mutex
	// path is the cross-process lock file; empty keeps the lease within this
	// process, as in the zero Env.
	path string
	ttl  time.Duration
	now  func() time.Time

	held    bool
	holder  string // the holding session's lease key
	who     string // how the holder is described to everyone else
	last    time.Time
	expires time.Time
	// file is the open lock file while this process holds the lock. Go
	// opens it close-on-exec, so a helper left resident (the clipboard's)
	// cannot carry the lock past its release, and a reload's exec drops it
	// with everything else.
	file   *os.File
	timer  *time.Timer
	warned bool
}

func newInputLease(path string) *inputLease {
	return &inputLease{path: path, ttl: leaseTTL, now: time.Now}
}

// leaseOwner is what the lock file says about its holder, for the process
// that is refused.
type leaseOwner struct {
	PID     int       `json:"pid"`
	Who     string    `json:"who"`
	Expires time.Time `json:"expires"`
}

// busyError is the desktop held by another conversation: one in this process,
// whose last action is known, or one in another Factor process, known only by
// what its lock file says.
type busyError struct {
	who   string
	other bool          // held by another Factor process
	pid   int           // that process, where its lock file said
	idle  time.Duration // since the holder last acted, in this process
	left  time.Duration // until the hold lapses unless the holder acts again
	known bool          // left is known: in this process, or read off the file
}

func (e *busyError) Error() string {
	var b strings.Builder
	switch {
	case !e.other:
		fmt.Fprintf(&b, "the desktop is in use by %s, another conversation of this Factor. It last acted on the screen %s, and its hold", e.who, ago(e.idle))
	case e.who != "" && e.pid > 0:
		fmt.Fprintf(&b, "the desktop is in use by %s in another Factor process (pid %d). Its hold", e.who, e.pid)
	default:
		b.WriteString("the desktop is in use by another Factor process. Its hold")
	}
	switch {
	case !e.known:
		b.WriteString(" lapses a minute after it last acts.")
	case e.left > 0:
		fmt.Fprintf(&b, " lapses in about %s unless it acts again.", seconds(e.left))
	default:
		b.WriteString(" is lapsing now.")
	}
	b.WriteString(" Nothing was sent. Do not retry in a loop: tell the user the screen is busy with that, " +
		"or carry on with something else and try once more after it frees up. Looking (screen_view, screenshot, window_list) still works.")
	return b.String()
}

// seconds says a duration the way a person would, to the second, and never
// as zero: "in 0 seconds" reads as now when the next call may still be early.
func seconds(d time.Duration) string {
	n := int(d.Round(time.Second) / time.Second)
	if n <= 1 {
		return "a second"
	}
	return fmt.Sprintf("%d seconds", n)
}

// ago is how long since something happened, in the same words.
func ago(d time.Duration) string {
	if d < time.Second {
		return "just now"
	}
	return seconds(d) + " ago"
}

// sessionKinds names a conversation by its channel and nothing else. The
// refusal goes to a model in another conversation, perhaps one somebody else
// can hear, and what follows the channel in a session key is a chat id, a
// phone number or a contact's name.
var sessionKinds = map[string]string{
	"telegram": "a Telegram chat",
	"voice":    "the spoken conversation at this machine",
	"phone":    "a phone call",
	"cli":      "the terminal chat",
	"job":      "a background job",
	"cron":     "a scheduled task",
	"system":   "the heartbeat check",
	"a2a":      "a task from another agent",
}

func describeSession(key string) string {
	if key == "" {
		return "a tool call outside any conversation"
	}
	kind, _, _ := strings.Cut(key, ":")
	if d, ok := sessionKinds[kind]; ok {
		return d
	}
	return "the " + kind + " conversation"
}

// leaseKey is the holder a session key counts as. The voice channel runs one
// microphone under several keys — the owner's, a recognized guest's, the
// shared room's — and which one a turn lands on changes when somebody walks
// in; refusing the person at the machine because the room flipped between
// two of their own sentences would be the lease getting in the way of the
// conversation it exists to protect.
func leaseKey(key string) string {
	if key == "voice" || strings.HasPrefix(key, "voice:") {
		return "voice"
	}
	return key
}

// hold takes the desktop for key, or renews it for the session already
// holding it, and reports who has it when somebody else does.
func (l *inputLease) hold(key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	lk := leaseKey(key)
	if l.held && l.holder != lk && now.Before(l.expires) {
		return &busyError{who: l.who, idle: now.Sub(l.last), left: l.expires.Sub(now), known: true}
	}
	if l.file == nil && l.path != "" {
		if err := l.lockLocked(now); err != nil {
			var busy *busyError
			if errors.As(err, &busy) {
				return busy
			}
			// A lock that cannot be taken at all — a read-only home, a full
			// disk — must not stop the user's own work: the lease still
			// orders this process's conversations, and the reason is logged
			// once rather than on every click.
			if !l.warned {
				slog.Warn("desktop lock unavailable; other Factor processes will not be kept off the screen", "path", l.path, "err", err)
				l.warned = true
			}
		}
	}
	if !l.held || l.holder != lk {
		slog.Debug("desktop lease taken", "by", describeSession(key))
	}
	l.held, l.holder, l.who = true, lk, describeSession(key)
	l.last, l.expires = now, now.Add(l.ttl)
	l.writeOwnerLocked()
	l.armLocked()
	return nil
}

// touch renews the lease for key if key holds it, and takes nothing: a look
// is part of driving for the conversation that is driving, and nobody's
// business otherwise.
func (l *inputLease) touch(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if !l.held || l.holder != leaseKey(key) || !now.Before(l.expires) {
		return
	}
	l.last, l.expires = now, now.Add(l.ttl)
	l.writeOwnerLocked()
	l.armLocked()
}

// lockLocked opens the lock file and takes the cross-process lock, or reports
// the process holding it.
func (l *inputLease) lockLocked(now time.Time) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := lockFile(f); err != nil {
		var owner leaseOwner
		if errors.Is(err, errLockHeld) {
			data, _ := io.ReadAll(io.LimitReader(f, 4096))
			_ = json.Unmarshal(data, &owner)
		}
		_ = f.Close()
		if !errors.Is(err, errLockHeld) {
			return err
		}
		return &busyError{who: owner.Who, other: true, pid: owner.PID,
			left: owner.Expires.Sub(now), known: !owner.Expires.IsZero()}
	}
	l.file = f
	return nil
}

// writeOwnerLocked records the holder in the lock file. It is best effort: the
// lock is what excludes, and the record only lets the refused process say who
// it was refused by.
func (l *inputLease) writeOwnerLocked() {
	if l.file == nil {
		return
	}
	data, err := json.Marshal(leaseOwner{PID: os.Getpid(), Who: l.who, Expires: l.expires})
	if err != nil {
		return
	}
	if err := l.file.Truncate(0); err != nil {
		return
	}
	_, _ = l.file.WriteAt(data, 0)
}

// armLocked makes sure the lease is let go of when it lapses, even if nobody
// in this process asks for it again: another process can only see the lock,
// and a lock kept past the lease would keep it off the screen for as long as
// this process lives.
func (l *inputLease) armLocked() {
	wait := l.expires.Sub(l.now())
	if l.timer == nil {
		l.timer = time.AfterFunc(wait, l.lapse)
		return
	}
	l.timer.Reset(wait)
}

// lapse lets go of a lease nobody renewed in time.
func (l *inputLease) lapse() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return
	}
	if left := l.expires.Sub(l.now()); left > 0 {
		l.timer.Reset(left)
		return
	}
	l.releaseLocked()
}

func (l *inputLease) releaseLocked() {
	if l.held {
		slog.Debug("desktop lease lapsed", "was", l.who)
	}
	l.held, l.holder, l.who = false, "", ""
	if l.timer != nil {
		l.timer.Stop()
	}
	if l.file != nil {
		_ = unlockFile(l.file)
		_ = l.file.Close()
		l.file = nil
	}
}

// claim takes or renews the desktop for the conversation the call belongs to.
func (d *deps) claim(ctx context.Context) error {
	return d.lease.hold(tools.ToolContextFrom(ctx).SessionKey)
}

// looking renews the desktop for the conversation holding it.
func (d *deps) looking(ctx context.Context) {
	d.lease.touch(tools.ToolContextFrom(ctx).SessionKey)
}
