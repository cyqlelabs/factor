package jobs

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/ledger"
)

// Record is a job as it is written down, for the process that comes after the
// one running it.
type Record struct {
	ID          string    `json:"id"`
	Kind        Kind      `json:"kind"`
	Description string    `json:"description"`
	Payload     string    `json:"payload"`
	State       State     `json:"state"`
	Started     time.Time `json:"started"`
	Finished    time.Time `json:"finished,omitzero"`
	Origin      Origin    `json:"origin"`
	Output      string    `json:"output,omitempty"`
}

func (j *Job) record() Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Record{
		ID: j.ID, Kind: j.Kind, Description: j.Description, Payload: j.Payload,
		State: j.State, Started: j.Started, Finished: j.Finished, Origin: j.Origin,
		Output: j.output.String(),
	}
}

// lostAfter is how long what became of a job is still worth telling.
const lostAfter = 7 * 24 * time.Hour

// Keep writes every job this engine runs to path until whoever asked for it has
// been told how it ended, and takes note of those the process before left
// there. A job's user was promised a word when it was done. An upgrade or an
// edited setting ends the process the job runs in, and used to end the job
// and the promise with it, without anybody being told.
//
// Only the gateway keeps its jobs. Call it before the first one starts.
func (e *Engine) Keep(path string) {
	kept, left := ledger.Open[Record](path)
	e.kept = kept
	for _, entry := range left {
		if age := time.Since(entry.Work.Started); age > lostAfter {
			slog.Info("forgetting a job cut off long ago", "id", entry.ID, "age", age.Round(time.Hour))
			kept.Close(entry.ID)
			continue
		}
		e.lost = append(e.lost, entry.Work)
	}
}

// ReportLost hands over the jobs the process before this one left behind. One
// that tell does not take is kept for the next start.
func (e *Engine) ReportLost(tell func(Record) bool) {
	for _, r := range e.lost {
		slog.Info("reporting a job the last process left behind", "id", r.ID, "state", r.State)
		if tell(r) {
			e.kept.Close(r.ID)
		}
	}
	e.lost = nil
}

// payloadShown bounds how much of a command or a task its report repeats.
const payloadShown = 1500

// Report says what became of a job whose process is gone. Nothing is started
// again here: a backup that was half way, or a message that had gone out, is
// not something to do twice without asking. log is where a delegated task wrote
// down what it did as it went, blank where there is none to read.
func (r Record) Report(now time.Time, log string) string {
	var b strings.Builder
	label := fmt.Sprintf("Background job %s (%s, %q), started %s ago,", r.ID, r.Kind, r.Description, ledger.Ago(now.Sub(r.Started)))
	switch r.State {
	case StateDone, StateFailed:
		fmt.Fprintf(&b, "%s finished with state %s just as Factor restarted, so this report comes late.", label, r.State)
	case StateCancelled:
		fmt.Fprintf(&b, "%s was cut off when Factor restarted. It did not finish, and it has not been started again.", label)
	default:
		fmt.Fprintf(&b, "%s was running when Factor was stopped without warning, as by a power cut. How far it got is not known, and it has not been started again.", label)
	}
	payload := r.Payload
	if runes := []rune(payload); len(runes) > payloadShown {
		payload = string(runes[:payloadShown]) + "…"
	}
	what := "Command"
	if r.Kind == KindTask {
		what = "Task"
	}
	fmt.Fprintf(&b, "\n%s:\n%s", what, payload)
	if out := strings.TrimSpace(r.Output); out != "" {
		fmt.Fprintf(&b, "\nOutput tail:\n%s", out)
	}
	if r.State == StateDone || r.State == StateFailed {
		b.WriteString("\n\nReport the outcome to the user concisely.")
		return b.String()
	}
	if log != "" {
		fmt.Fprintf(&b, "\nWhat it had done by then is in %s, one message a line.", log)
	}
	b.WriteString("\n\nTell the user that it did not finish, and offer to start it again. " +
		"Do not start it on your own: part of it may already be done.")
	return b.String()
}
