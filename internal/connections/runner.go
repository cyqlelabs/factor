package connections

import (
	"context"
	"errors"
	"strings"
	"time"

	fa2a "github.com/cyqlelabs/factor/internal/a2a"
	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/tools"
)

// answerWait is how long a question waits for whoever is at the other agent, who
// may have put their phone away: the longest ask_user waits for anybody.
const answerWait = 15 * time.Minute

// Run implements a2a.Runner: one request, as a turn of a guest.
func (s *Service) Run(ctx context.Context, t fa2a.Turn) (string, error) {
	a := s.book.read().Agents[t.Peer]
	if !a.live(s.now()) {
		return "", errors.New("this agent's access has ended")
	}
	folders := func() []string {
		if a := s.book.read().Agents[t.Peer]; a.live(s.now()) {
			return a.Folders
		}
		return nil
	}
	reply, err := s.opts.Record.Run(tools.WithFolders(ctx, folders), agent.RemoteTurn{
		Peer:    t.Peer,
		Name:    a.Name,
		Context: t.Context,
		Task:    t.Task,
		Content: t.Text,
		Ask:     asker{s: s, name: a.Name, t: t},
		Allowed: func(tool string) bool {
			a := s.book.read().Agents[t.Peer]
			return a.live(s.now()) && a.allows(tool)
		},
		Guest:   true,
		Outside: true,
		Folders: a.Folders,
	}, activity.Entry{Via: via, Access: a.access()})
	if ctx.Err() == nil {
		s.waitsFor(t.Peer, a.Name, t.Task, false)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(reply) == "" {
		return "", errors.New("the turn ended without an answer")
	}
	return reply, nil
}

// asker sends a request's questions back to the agent it came from.
type asker struct {
	s    *Service
	name string
	t    fa2a.Turn
}

// Patience implements tools.Patient.
func (asker) Patience() time.Duration { return answerWait }

func (a asker) Ask(ctx context.Context, q tools.Question) (tools.Answer, error) {
	a.s.waitsFor(a.t.Peer, a.name, a.t.Task, true)
	defer a.s.unseen.seen(a.t.Peer, a.t.Task)
	return swarm.AskBack(a.t.Ask).Ask(ctx, q)
}
