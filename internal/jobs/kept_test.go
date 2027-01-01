package jobs

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/ledger"
)

// leftIn is what the next process finds.
func leftIn(t *testing.T, path string) map[string]Record {
	t.Helper()
	_, left := ledger.Open[Record](path)
	out := map[string]Record{}
	for _, e := range left {
		out[e.ID] = e.Work
	}
	return out
}

// An upgrade lands on a job the user was told they would hear about. The next
// process has to find it, with how far it got.
func TestAJobCutOffByARestartIsLeftForTheNextProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	ctx, restart := context.WithCancel(context.Background())
	defer restart()
	notified := newNotifyRecorder()
	e := NewEngine(ctx, t.TempDir(), nil, nil, notified.notify)
	e.Keep(path)

	origin := Origin{Channel: "telegram", ChatID: "7", SessionKey: "telegram:7", Audience: "shared"}
	job, err := e.Start(KindExec, "back up", shellPick("echo half way; sleep 60", "echo half way & ping -n 60 127.0.0.1 >NUL"), origin)
	if err != nil {
		t.Fatal(err)
	}
	// Even a process that is stopped dead leaves it behind.
	if got := leftIn(t, path)[job.ID]; got.State != StateRunning || got.Origin != origin {
		t.Fatalf("while it runs the file says %+v", got)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(job.OutputTail(), "half way"); {
		if time.Now().After(deadline) {
			t.Fatal("the job printed nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	restart()
	e.Wait()

	next := NewEngine(context.Background(), t.TempDir(), nil, nil, nil)
	next.Keep(path)
	var told []Record
	next.ReportLost(func(r Record) bool { told = append(told, r); return true })
	if len(told) != 1 {
		t.Fatalf("the next process was left %d jobs, want 1", len(told))
	}
	r := told[0]
	if r.ID != job.ID || r.Origin != origin || r.State != StateCancelled || !strings.Contains(r.Output, "half way") {
		t.Errorf("record = %+v", r)
	}
	if left := leftIn(t, path); len(left) != 0 {
		t.Errorf("a job that was told of is still there: %+v", left)
	}
	if len(notified.jobs) != 0 {
		t.Error("the process that was going told of it too")
	}
}

func TestAJobThatEndedIsNotLeftBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	notified := newNotifyRecorder()
	e := NewEngine(context.Background(), t.TempDir(), nil,
		func(ctx context.Context, prompt, _, _ string) (string, error) {
			if prompt == "wait" {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "done", nil
		}, notified.notify)
	e.Keep(path)

	if _, err := e.Start(KindTask, "quick", "go", Origin{}); err != nil {
		t.Fatal(err)
	}
	notified.wait(t)
	long, err := e.Start(KindTask, "long", "wait", Origin{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Cancel(long.ID); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if left := leftIn(t, path); len(left) != 0 {
		t.Errorf("left behind: %+v", left)
	}
}

// A job that finished in the moment the process was going did finish, and
// nobody had been told.
func TestAJobThatFinishedAsTheProcessWentIsReportedAsFinished(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	ctx, restart := context.WithCancel(context.Background())
	e := NewEngine(ctx, t.TempDir(), nil,
		func(context.Context, string, string, string) (string, error) {
			restart()
			return "the report", nil
		}, nil)
	e.Keep(path)
	job, err := e.Start(KindTask, "research", "look it up", Origin{})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	got := leftIn(t, path)[job.ID]
	if got.State != StateDone || got.Output != "the report" {
		t.Fatalf("record = %+v", got)
	}
	report := got.Report(time.Now(), "")
	if !strings.Contains(report, "the report") || strings.Contains(report, "offer to start it again") {
		t.Errorf("report = %s", report)
	}
}

func TestALostJobNobodyTookIsKeptAndAnOldOneIsNot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	l, _ := ledger.Open[Record](path)
	l.Put("old", Record{ID: "old", Started: time.Now().Add(-lostAfter - time.Hour)})
	l.Put("new", Record{ID: "new", Started: time.Now().Add(-time.Hour)})

	e := NewEngine(context.Background(), t.TempDir(), nil, nil, nil)
	e.Keep(path)
	var offered []string
	e.ReportLost(func(r Record) bool { offered = append(offered, r.ID); return false })
	if strings.Join(offered, ",") != "new" {
		t.Errorf("offered %v, want only the new one", offered)
	}
	if left := leftIn(t, path); len(left) != 1 || left["new"].ID != "new" {
		t.Errorf("left for the next start: %+v", left)
	}
}

func TestReportSaysHowItWasCutOff(t *testing.T) {
	now := time.Now()
	r := Record{ID: "j1-ab", Kind: KindTask, Description: "find flats", Payload: strings.Repeat("ñ", payloadShown+10),
		State: StateCancelled, Started: now.Add(-3 * time.Hour)}
	cut := r.Report(now, "/w/sessions/job_j1-ab.jsonl")
	for _, want := range []string{"j1-ab", "find flats", "3 hours ago", "has not been started again",
		"/w/sessions/job_j1-ab.jsonl", "offer to start it again", "ñ…"} {
		if !strings.Contains(cut, want) {
			t.Errorf("the report does not say %q:\n%s", want, cut)
		}
	}
	r.State, r.Kind, r.Payload = StateRunning, KindExec, "make"
	if dead := r.Report(now, ""); !strings.Contains(dead, "How far it got is not known") || !strings.Contains(dead, "Command:\nmake") {
		t.Errorf("after a power cut it says:\n%s", dead)
	}
}
