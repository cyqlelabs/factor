package swarm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Recorder runs other agents' requests and keeps the record of them.
type Recorder struct {
	Turns Turns
	Log   *activity.Log
	// Spent is what a session has cost so far; nil where nothing is counted.
	Spent func(sessionKey string) float64
	// Clean takes the private details out of everything sent back and counts them.
	// Nil sends it as it is.
	Clean func(text string) (string, int)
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
	clean := func(text string) string {
		if r.Clean == nil {
			return text
		}
		text, n := r.Clean(text)
		mu.Lock()
		defer mu.Unlock()
		e.Replaced += n
		return text
	}
	if r.Clean != nil {
		rt.Ask = cleanAsker{rt.Ask, clean}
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
		err = errors.New(clean(failure(err).Error()))
	}
	reply = clean(reply)
	mu.Lock()
	defer mu.Unlock()
	r.Log.Add(e)
	return reply, err
}

// cleanAsker cleans a question on its way out.
type cleanAsker struct {
	tools.Asker
	clean func(string) string
}

func (a cleanAsker) Patience() time.Duration {
	if p, ok := a.Asker.(tools.Patient); ok {
		return p.Patience()
	}
	return 0
}

func (a cleanAsker) Ask(ctx context.Context, q tools.Question) (tools.Answer, error) {
	options := q.Options
	q.Prompt, q.Options = a.clean(q.Prompt), make([]string, len(options))
	for i, option := range options {
		q.Options[i] = a.clean(option)
		// Two that read alike once cleaned are still two to choose from.
		if slices.Contains(q.Options[:i], q.Options[i]) {
			q.Options[i] += fmt.Sprintf(" (%d)", i+1)
		}
	}
	answer, err := a.Asker.Ask(ctx, q)
	// The turn reads the option it offered, not the cleaned one.
	if i := slices.Index(q.Options, answer.Text); i >= 0 {
		answer.Text = options[i]
	}
	return answer, err
}
