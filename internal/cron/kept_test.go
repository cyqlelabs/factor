package cron

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/ledger"
)

// startOneOff runs a reminder up to the point where its turn has begun.
func startOneOff(t *testing.T, kept string, turn func(ctx context.Context) (string, error), rec *recorder) (stop func(), dir string) {
	t.Helper()
	dir = t.TempDir()
	entered := make(chan struct{})
	s, clock := serviceAt(t, dir, moment(t, beforeNine), func(ctx context.Context, _ Job) (string, error) {
		close(entered)
		return turn(ctx)
	}, rec.deliver)
	s.Keep(kept)
	if _, err := s.AddOnce(moment(t, "2026-01-01T09:00:00Z"), "wake me up", "telegram", "77"); err != nil {
		t.Fatal(err)
	}
	clock.set(moment(t, justAfter))
	stop = runInBackground(t, s)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the reminder never started")
	}
	return stop, dir
}

// A one-off is off the schedule as it runs, so the process that dies with it
// takes the last copy. The next one still has to say what became of it.
func TestAReminderTheProcessDiedOnIsReportedByTheNext(t *testing.T) {
	kept := filepath.Join(t.TempDir(), "runs.json")
	var rec recorder
	stop, dir := startOneOff(t, kept, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, &rec)

	// A power cut is what the file says at this point.
	var later recorder
	crashed, _ := serviceAt(t, dir, moment(t, justAfter), nil, later.deliver)
	crashed.Keep(kept)
	crashed.ReportLost()
	for _, want := range []string{"wake me up", "it was running when Factor stopped", "nothing will try it again"} {
		if got := later.all(); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("after a crash the user is told %q, want %q in it", got, want)
		}
	}

	stop()
	if got := rec.all(); len(got) != 0 {
		t.Errorf("an answer was handed to a process that was going: %q", got)
	}
}

// The answer came as the gateway reloaded, and nothing read the queue any more.
func TestAnAnswerThatCameDuringTheReloadIsDeliveredAfterIt(t *testing.T) {
	kept := filepath.Join(t.TempDir(), "runs.json")
	var rec, later recorder
	stop, dir := startOneOff(t, kept, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "good morning", nil
	}, &rec)
	stop()

	next, _ := serviceAt(t, dir, moment(t, justAfter), nil, later.deliver)
	next.Keep(kept)
	next.ReportLost()
	if got := later.all(); len(got) != 1 || got[0] != "good morning" {
		t.Errorf("delivered %q", got)
	}
	if _, left := ledger.Open[run](kept); len(left) != 0 {
		t.Errorf("still open: %+v", left)
	}
}

func TestARunThatWasAnsweredIsNotReportedAgain(t *testing.T) {
	kept := filepath.Join(t.TempDir(), "runs.json")
	var rec recorder
	stop, _ := startOneOff(t, kept, func(context.Context) (string, error) { return "up you get", nil }, &rec)
	defer stop()
	waitFor(t, func() bool { return len(rec.all()) == 1 }, "the reminder")
	waitFor(t, func() bool { _, left := ledger.Open[run](kept); return len(left) == 0 }, "the run to be closed")
}
