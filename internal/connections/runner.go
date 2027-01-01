package connections

import (
	"context"
	"errors"
	"slices"
	"strings"

	fa2a "github.com/cyqlelabs/factor/internal/a2a"
	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/swarm"
)

// Run implements a2a.Runner: one request, as a turn of a guest.
func (s *Service) Run(ctx context.Context, t fa2a.Turn) (string, error) {
	a := s.book.read().Agents[t.Peer]
	if !a.live(s.now()) {
		return "", errors.New("this agent's access has ended")
	}
	reply, err := s.opts.Record.Run(ctx, agent.RemoteTurn{
		Peer:    t.Peer,
		Name:    a.Name,
		Context: t.Context,
		Task:    t.Task,
		Content: t.Text,
		Ask:     swarm.AskBack(t.Ask),
		Allowed: func(tool string) bool { return slices.Contains(swarm.GuestTools, tool) },
		Guest:   true,
	}, activity.Entry{Via: via, Access: a.access()})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(reply) == "" {
		return "", errors.New("the turn ended without an answer")
	}
	return reply, nil
}

// access says what an agent may do, as the user and the agent's own page read it.
func (a *Agent) access() string { return "may ask, search the web and keep a memory of its own" }
