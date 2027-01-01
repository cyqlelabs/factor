package cron

import (
	"errors"
	"log/slog"
	"time"

	"github.com/cyqlelabs/factor/internal/ledger"
)

// run is a job under way, as it is written down for the process after this
// one.
type run struct {
	Job Job       `json:"job"`
	At  time.Time `json:"at"`
	// Ended says that it came to an end as the process did, with the answer
	// in Result and nobody to carry it.
	Ended  bool   `json:"ended,omitempty"`
	Result string `json:"result,omitempty"`
}

// forgetRun is when a run nobody was told of is no longer brought up.
const forgetRun = 7 * 24 * time.Hour

// errStopped is why a run that the process did not outlive has no answer.
var errStopped = errors.New("it was running when Factor stopped")

// Keep writes every run to path until its answer has been delivered, and
// takes note of those the process before left there. A one-off is off the
// schedule by the time it runs, so one that a crash cut short was a reminder
// that left no trace; and an answer that came as the gateway reloaded went to
// a queue that nothing was reading any more.
func (s *Service) Keep(path string) {
	s.open, s.left = ledger.Open[run](path)
}

// ReportLost tells of the runs the process before this one left. It tells and
// does not run them again: see the package comment.
func (s *Service) ReportLost() {
	for _, entry := range s.left {
		r := entry.Work
		text := r.Result
		if !r.Ended {
			text = failureText(r.Job, errStopped)
		}
		slog.Info("reporting a scheduled task the last process left", "id", r.Job.ID, "ended", r.Ended)
		if text != "" && r.Job.Channel != "" && s.deliver != nil && s.now().Sub(r.At) < forgetRun {
			s.deliver(r.Job.Channel, r.Job.ChatID, text)
		}
		s.open.Close(entry.ID)
	}
	s.left = nil
}
