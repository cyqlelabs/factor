// Package ledger keeps on disk what this process has taken on and not
// finished, so that the process after it can pick it up or say what became of
// it.
//
// A restart is an ordinary event here — an upgrade, an edited setting, a power
// cut — and the work it lands on is work somebody was told would be done. Held
// in memory alone, a background job or a question being answered ended with
// the process, and nothing was left to say so.
//
// One process writes a ledger at a time: the gateway, which its pid file
// already keeps to one per home. So whatever is found in the file when it is
// opened belongs to a process that is gone.
package ledger

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rogpeppe/go-internal/robustio"
)

// Ledger is the open work of one kind. A nil Ledger keeps nothing, which is
// what a terminal session has: its work is meant to end with it.
type Ledger[T any] struct {
	path string

	mu   sync.Mutex
	open []Entry[T]
}

// Entry is one piece of open work.
type Entry[T any] struct {
	ID   string `json:"id"`
	Work T      `json:"work"`
}

// Open reads the ledger at path and returns what the process before left in
// it, oldest first. Those entries stay in the file until they are closed, so
// one that could not be dealt with this time is found again by the next.
func Open[T any](path string) (*Ledger[T], []Entry[T]) {
	l := &Ledger[T]{path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("reading what was left unfinished", "path", path, "error", err)
		}
		return l, nil
	}
	if err := json.Unmarshal(data, &l.open); err != nil {
		slog.Warn("ignoring an unreadable record of unfinished work", "path", path, "error", err)
		l.open = nil
	}
	return l, append([]Entry[T](nil), l.open...)
}

// Put records work as open, or replaces what was recorded of it. It is on disk
// when Put returns, so the work may begin.
func (l *Ledger[T]) Put(id string, work T) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.open {
		if l.open[i].ID == id {
			l.open[i].Work = work
			l.save()
			return
		}
	}
	l.open = append(l.open, Entry[T]{ID: id, Work: work})
	l.save()
}

// Close takes work off the ledger: it was finished, and whoever was owed the
// outcome has been told.
func (l *Ledger[T]) Close(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.open {
		if l.open[i].ID == id {
			l.open = append(l.open[:i], l.open[i+1:]...)
			l.save()
			return
		}
	}
}

// save writes the file whole and moves it into place, so a crash leaves the
// old one or the new one. A ledger that cannot be written costs the next
// process its account of this one and nothing else, so the work goes on. The
// caller holds mu.
func (l *Ledger[T]) save() {
	if err := l.write(); err != nil {
		slog.Warn("recording unfinished work", "path", l.path, "error", err)
	}
}

func (l *Ledger[T]) write() error {
	data, err := json.Marshal(l.open)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		// Renamed before its contents were on disk, a file can come out of a
		// power cut empty.
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return robustio.Rename(tmp, l.path)
}

// Ago is how long ago something was left, in the unit a person would use.
func Ago(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf("%d seconds", max(int(d.Seconds()), 0))
	case d < 2*time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
