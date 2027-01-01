package app

import (
	"path/filepath"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/jobs"
)

// KeepUnfinished has the background jobs, the messages being answered and the
// scheduled runs written down until each is done, and reads what the process
// before this one left. The gateway calls it before anything can start work.
// A terminal session does not: what it runs is meant to end with it.
func (a *App) KeepUnfinished() {
	dir := filepath.Join(config.Home(), "unfinished")
	a.Jobs.Keep(filepath.Join(dir, "jobs.json"))
	a.Loop.KeepTurns(filepath.Join(dir, "turns.json"))
	a.Cron.Keep(filepath.Join(dir, "runs.json"))
}

// PickUpUnfinished deals with what the last process left: a message it was
// answering is taken up again, and a job or a scheduled run it cut off is
// reported to whoever was waiting for it. The chats have to be up by then.
func (a *App) PickUpUnfinished() {
	a.Cron.ReportLost()
	a.Loop.CarryOn()
	a.Jobs.ReportLost(func(r jobs.Record) bool {
		log := ""
		if r.Kind == jobs.KindTask {
			log = a.Sessions.Path(jobs.SessionKey(r.ID))
		}
		return publishReport(a.Bus, r.Origin, r.Report(time.Now(), log))
	})
}

// publishReport puts what became of a job into the conversation it was asked
// for in, as a message the agent passes on to the user.
func publishReport(b *bus.MessageBus, origin jobs.Origin, content string) bool {
	return b.PublishInbound(bus.InboundMessage{
		Channel: origin.Channel,
		ChatID:  origin.ChatID,
		Content: "[system] " + content,
		Time:    time.Now(),
		// The room the work was asked for in, so the report is composed under
		// the same scope the asking turn was. The loop widens it again at
		// dispatch if company has arrived since; it never narrows it here.
		Audience: origin.Audience,
		System:   true, // never the user speaking: must not answer a standing ask_user
	})
}
