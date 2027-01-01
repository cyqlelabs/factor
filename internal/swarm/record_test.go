package swarm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/tools"
)

// A recorder that cleans what goes out does it to answers, errors and questions,
// and the turn still hears which option was picked.
func TestWhatGoesOutIsCleaned(t *testing.T) {
	log := activity.Open(t.TempDir(), 1)
	r := Recorder{Log: log, Turns: &fakeTurns{}, Clean: func(text string) (string, int) {
		n := strings.Count(text, "@")
		for _, name := range []string{"ana@x", "eva@x"} {
			text = strings.ReplaceAll(text, name, "{email}")
		}
		return text, n
	}}
	run := func(turn func(ctx context.Context, rt agent.RemoteTurn) (string, error)) (string, activity.Entry, error) {
		t.Helper()
		r.Turns.(*fakeTurns).run = turn
		reply, err := r.Run(t.Context(), agent.RemoteTurn{Peer: "p", Name: "Claude", Ask: second{}}, activity.Entry{})
		all, _ := log.Since(time.Time{})
		return reply, all[len(all)-1], err
	}
	reply, e, err := run(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		if p, ok := rt.Ask.(tools.Patient); !ok || p.Patience() != time.Hour {
			t.Error("the asker lost its patience")
		}
		got, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "ana@x or eva@x?", Options: []string{"ana@x", "eva@x"}})
		return "wrote to " + got.Text, err
	})
	if err != nil || reply != "wrote to {email}" || e.Replaced != 5 {
		t.Errorf("answered %q, %v, with %d taken out", reply, err, e.Replaced)
	}
	var picked string
	_, _, _ = run(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		got, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "?", Options: []string{"ana@x", "eva@x"}})
		picked = got.Text
		return "", err
	})
	if picked != "eva@x" {
		t.Errorf("the second of two options that read alike came back as %q", picked)
	}
	_, _, err = run(func(context.Context, agent.RemoteTurn) (string, error) { return "", errors.New("no mail for ana@x") })
	if err == nil || strings.Contains(err.Error(), "@") {
		t.Errorf("failed with %v", err)
	}
}

// second picks the second option it is offered.
type second struct{}

func (second) Patience() time.Duration { return time.Hour }
func (second) Ask(_ context.Context, q tools.Question) (tools.Answer, error) {
	if slices.Contains(q.Options, "ana@x") || q.Options[0] == q.Options[1] {
		return tools.Answer{}, errors.New("offered " + strings.Join(q.Options, ", "))
	}
	return tools.Answer{Text: q.Options[1]}, nil
}
