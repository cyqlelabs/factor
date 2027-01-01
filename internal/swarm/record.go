package swarm

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
)

// Recorder runs other agents' requests and keeps the record of them.
type Recorder struct {
	Turns Turns
	Log   *activity.Log
	// Spent is what a session has cost so far; nil where nothing is counted.
	Spent func(sessionKey string) float64
}

// Run runs rt and adds it to the record under e, which says who asked and what
// they could do. What was said, either way, is never part of it.
func (r Recorder) Run(ctx context.Context, rt agent.RemoteTurn, e activity.Entry) (string, error) {
	var mu sync.Mutex
	rt.Used = func(tool string) {
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(e.Tools, tool) {
			e.Tools = append(e.Tools, tool)
		}
	}
	session := agent.RemoteSession(rt.Peer, rt.Context)
	spent := func() float64 {
		if r.Spent == nil {
			return 0
		}
		return r.Spent(session)
	}
	started, before := time.Now(), spent()
	reply, err := r.Turns.ProcessRemote(ctx, rt)

	e.Event, e.Agent, e.Name, e.Task, e.Outcome = activity.Request, rt.Peer, rt.Name, rt.Task, activity.Answered
	e.Seconds, e.USD = time.Since(started).Seconds(), spent()-before
	if err != nil {
		e.Outcome = activity.Failed
		if errors.Is(ctx.Err(), context.Canceled) {
			e.Outcome = activity.Cancelled
		} else if known := knownFailure(err); known != nil {
			e.Reason = known.Error()
		}
		err = failure(err)
	}
	mu.Lock()
	defer mu.Unlock()
	r.Log.Add(e)
	return reply, err
}
