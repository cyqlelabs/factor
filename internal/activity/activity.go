// Package activity keeps what other agents did here: who was let in, what each
// could do, and every request it made, one JSON line per event. It never holds
// what a request said, or the answer: those are the user's, and the record is
// made to be handed to somebody who checks it.
package activity

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/cost"
)

// What an entry reports.
const (
	Invited   = "invited"
	Approved  = "approved"
	Refused   = "refused"
	Connected = "connected"
	Access    = "access changed"
	Expired   = "expired"
	Removed   = "removed"
	Request   = "request"
)

// How a request ended.
const (
	Answered  = "answered"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Entry is one event.
type Entry struct {
	At time.Time `json:"at"`
	// Via is the way in the agent used: "swarm" or "connections".
	Via   string `json:"via"`
	Event string `json:"event"`
	// Agent is its id, which its key proves; Name is what it is called here.
	Agent string `json:"agent,omitempty"`
	Name  string `json:"name,omitempty"`
	// Access is what it could do here at that moment.
	Access string `json:"access,omitempty"`
	// Reason is why something was refused or failed, in Factor's words.
	Reason string `json:"reason,omitempty"`

	// The rest is a request's.
	Task    string   `json:"task,omitempty"`
	Tools   []string `json:"tools,omitempty"`
	USD     float64  `json:"usd,omitempty"`
	Seconds float64  `json:"seconds,omitempty"`
	Outcome string   `json:"outcome,omitempty"`
	// Replaced counts the private details taken out of what was sent back.
	Replaced int `json:"replaced,omitempty"`
}

// String is the entry in a line for a person to read.
func (e Entry) String() string {
	text := e.At.Format("2006-01-02 15:04 ") + strings.TrimSpace(e.Name+" "+e.Event)
	if e.Event == Request {
		text += fmt.Sprintf(" %s in %.0f s", e.Outcome, e.Seconds)
		if e.USD > 0 {
			text += " for " + cost.FormatUSD(e.USD)
		}
		if len(e.Tools) > 0 {
			text += ", using " + strings.Join(e.Tools, ", ")
		}
		if e.Replaced > 0 {
			text += fmt.Sprintf(", with %d private details taken out", e.Replaced)
		}
	}
	if e.Event == Access || e.Event == Approved {
		text += ": " + e.Access
	}
	if e.Reason != "" {
		text += ": " + e.Reason
	}
	return text
}

// Dir is where the record is kept.
func Dir() string { return filepath.Join(config.Home(), "activity") }

// Log writes the record, a file a day. A nil Log records nothing.
type Log struct {
	dir  string
	keep int
	now  func() time.Time
	mu   sync.Mutex
	day  string
}

// Open keeps the record in dir for the given number of days.
func Open(dir string, days int) *Log { return &Log{dir: dir, keep: days, now: time.Now} }

const dayFormat = "2006-01-02"

// Add writes one entry. A record that cannot be written is reported in the log
// and stops nothing.
func (l *Log) Add(e Entry) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e.At = l.now()
	line, err := json.Marshal(e)
	if err == nil {
		err = l.append(e.At.Format(dayFormat), append(line, '\n'))
	}
	if err != nil {
		slog.Error("the activity of other agents could not be recorded", "event", e.Event, "agent", e.Agent, "error", err)
	}
}

func (l *Log) append(day string, line []byte) error {
	if day != l.day {
		if err := os.MkdirAll(l.dir, 0o700); err != nil {
			return err
		}
		l.prune()
		l.day = day
	}
	f, err := os.OpenFile(filepath.Join(l.dir, day+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// days lists the days on disk, oldest first.
func (l *Log) days() []string {
	entries, _ := os.ReadDir(l.dir) // sorted by name, which a date sorts by too
	var out []string
	for _, e := range entries {
		day, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if _, err := time.Parse(dayFormat, day); ok && err == nil {
			out = append(out, day)
		}
	}
	return out
}

func (l *Log) prune() {
	oldest := l.now().AddDate(0, 0, -l.keep).Format(dayFormat)
	for _, day := range l.days() {
		if day < oldest {
			if err := os.Remove(filepath.Join(l.dir, day+".jsonl")); err != nil {
				slog.Warn("an old activity record could not be removed", "day", day, "error", err)
			}
		}
	}
}

// Since reads the entries from a moment on, oldest first. A line that cannot be
// read, such as one cut short by a power loss, is left out.
func (l *Log) Since(from time.Time) ([]Entry, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Entry
	for _, day := range l.days() {
		if day < from.Format(dayFormat) {
			continue
		}
		f, err := os.Open(filepath.Join(l.dir, day+".jsonl"))
		if err != nil {
			return nil, err
		}
		for sc := bufio.NewScanner(f); sc.Scan(); {
			var e Entry
			if json.Unmarshal(sc.Bytes(), &e) == nil && !e.At.Before(from) {
				out = append(out, e)
			}
		}
		_ = f.Close()
	}
	return out, nil
}
