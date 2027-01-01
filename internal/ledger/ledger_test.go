package ledger

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type errand struct {
	What  string `json:"what"`
	Begun bool   `json:"begun,omitempty"`
}

func ids[T any](entries []Entry[T]) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return strings.Join(out, ",")
}

func TestWhatWasLeftOpenIsFoundByTheNextProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "home", "errands.json")
	first, left := Open[errand](path)
	if len(left) != 0 {
		t.Fatalf("a first start found work: %+v", left)
	}
	first.Put("a", errand{What: "one"})
	first.Put("b", errand{What: "two"})
	first.Put("c", errand{What: "three"})
	first.Put("a", errand{What: "one", Begun: true})
	first.Close("b")
	first.Close("never opened")

	second, left := Open[errand](path)
	if got := ids(left); got != "a,c" {
		t.Fatalf("left open = %s, want a,c", got)
	}
	if !left[0].Work.Begun {
		t.Error("the second record of a replaced nothing")
	}
	second.Close("a")

	// One that was not dealt with is still there for the process after.
	if _, left = Open[errand](path); ids(left) != "c" {
		t.Errorf("left open = %s, want c", ids(left))
	}
}

func TestATerminalSessionKeepsNothing(t *testing.T) {
	var none *Ledger[errand]
	none.Put("a", errand{})
	none.Close("a")
}

func TestAnUnreadableLedgerIsStartedOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "errands.json")
	if err := os.WriteFile(path, []byte(`[{"id":"a","wo`), 0o600); err != nil {
		t.Fatal(err)
	}
	l, left := Open[errand](path)
	if len(left) != 0 {
		t.Fatalf("read %+v out of half a file", left)
	}
	l.Put("b", errand{What: "new"})
	if _, left = Open[errand](path); ids(left) != "b" {
		t.Errorf("left open = %s, want b", ids(left))
	}
}

// The work matters more than the record of it.
func TestALedgerThatCannotBeWrittenDoesNotStopTheWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "errands.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	l, _ := Open[errand](path)
	l.Put("a", errand{})
	l.Close("a")
}

func TestConcurrentWorkIsAllRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "errands.json")
	l, _ := Open[errand](path)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprint(i)
			l.Put(id, errand{What: id})
			if i%2 == 0 {
				l.Close(id)
			}
		}()
	}
	wg.Wait()
	if _, left := Open[errand](path); len(left) != 10 {
		t.Errorf("%d left open, want 10", len(left))
	}
}

func TestAgoIsInTheUnitAPersonWouldUse(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0 seconds", 30 * time.Second: "30 seconds", 5 * time.Minute: "5 minutes",
		30 * time.Hour: "30 hours", 72 * time.Hour: "3 days",
	} {
		if got := Ago(d); got != want {
			t.Errorf("Ago(%s) = %q, want %q", d, got, want)
		}
	}
}
