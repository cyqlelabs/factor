package app

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/jobs"
	"github.com/cyqlelabs/factor/internal/ledger"
)

// A delegated task answers only at its end, so one that was cut off has no
// output to show. Its conversation has everything it did, and the report has to
// say where that is.
func TestALostTaskIsReportedToItsChatWithItsConversation(t *testing.T) {
	a := newTestApp(t, testConfig(t))
	left, _ := ledger.Open[jobs.Record](filepath.Join(config.Home(), "unfinished", "jobs.json"))
	left.Put("j1-ab", jobs.Record{ID: "j1-ab", Kind: jobs.KindTask, Description: "find flats", Payload: "look",
		State: jobs.StateRunning, Started: time.Now().Add(-time.Hour),
		Origin: jobs.Origin{Channel: "telegram", ChatID: "7", Audience: "shared"}})

	a.KeepUnfinished()
	a.PickUpUnfinished()
	select {
	case msg := <-a.Bus.Inbound():
		if msg.SessionKey() != "telegram:7" || msg.Audience != "shared" || !msg.System {
			t.Errorf("the report went out as %+v", msg)
		}
		if want := a.Sessions.Path("job:j1-ab"); !strings.Contains(msg.Content, want) || !strings.HasPrefix(msg.Content, "[system] ") {
			t.Errorf("the report does not name %s:\n%s", want, msg.Content)
		}
	default:
		t.Fatal("nobody was told of the job")
	}

	// From here on the gateway writes down what it starts.
	job, err := a.Jobs.Start(jobs.KindTask, "another", "look", jobs.Origin{Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	a.Jobs.Wait()
	if _, still := ledger.Open[jobs.Record](filepath.Join(config.Home(), "unfinished", "jobs.json")); len(still) != 0 {
		t.Errorf("job %s ended and is still open: %+v", job.ID, still)
	}
	a.Loop.WaitBackground(5 * time.Second)
}
