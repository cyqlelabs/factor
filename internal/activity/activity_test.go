package activity

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "activity")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.Local)
	l := Open(dir, 90)
	l.now = func() time.Time { return now }
	l.Add(Entry{Via: "swarm", Event: Connected, Agent: "a"})
	now = now.AddDate(0, 0, 89)
	l.Add(Entry{Via: "swarm", Event: Request, Agent: "a", Tools: []string{"recall"}, USD: 0.02, Outcome: Answered})
	// A line cut short does not take the others with it.
	f, err := os.OpenFile(filepath.Join(dir, now.Format(dayFormat)+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"at":"2027-`)
	_ = f.Close()

	all, err := l.Since(time.Time{})
	if err != nil || len(all) != 2 || all[0].Event != Connected || all[1].Tools[0] != "recall" || all[1].USD != 0.02 {
		t.Fatalf("the record reads %+v (%v)", all, err)
	}
	if late, _ := l.Since(now); len(late) != 1 {
		t.Errorf("since today: %+v", late)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(f.Name()); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("the record's mode: %v %v", info, err)
		}
	}

	// Past its days an entry goes, and a file that is not a day's stays.
	stray := filepath.Join(dir, "notes.jsonl")
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 2)
	l.Add(Entry{Via: "swarm", Event: Removed, Agent: "a"})
	if left, _ := l.Since(time.Time{}); len(left) != 2 || left[0].Event != Request {
		t.Errorf("after 91 days: %+v", left)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("pruning took another file: %v", err)
	}
}

func TestRecordThatCannotBeWritten(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	Open(filepath.Join(file, "activity"), 1).Add(Entry{Event: Request}) // must not panic
	var none *Log
	none.Add(Entry{Event: Request})
	if got, err := none.Since(time.Time{}); got != nil || err != nil {
		t.Errorf("no log read %v %v", got, err)
	}
}
