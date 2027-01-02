package guest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
)

// State is where a request stands.
type State string

const (
	Working   State = "working"
	Asking    State = "asking" // it has a question, and waits for the answer
	Answered  State = "answered"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

// Reply is where a request stands, and what the Factor says about it: the answer,
// the question, or why there is no answer.
type Reply struct {
	Request string   `json:"request"`
	Chat    string   `json:"chat"` // requests in one chat follow on from each other
	State   State    `json:"state"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
	// Question is what Answer takes: the request, and which of its questions Text is.
	Question string `json:"question,omitempty"`
}

// Ask sends a request and waits for its answer, or its question. started hears of
// the request as soon as the Factor has it, for whoever has to pick it up later.
func (c *Client) Ask(ctx context.Context, text, chat string, started func(Reply)) (Reply, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	msg.ContextID = chat
	return c.send(ctx, msg, started)
}

// extension names what Factor adds to A2A, as internal/a2a has it, which is too much to
// carry into a page.
const extension = "https://fctr.app/a2a/swarm/v1"

// Answer answers a question, and waits for what comes next. Sent again, after the
// connection broke, it gets what came next and is not the answer to that.
func (c *Client) Answer(ctx context.Context, question, text string) (Reply, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	_, number, _ := strings.Cut(question, ".")
	msg.TaskID = taskOf(question)
	if n, err := strconv.Atoi(number); err == nil {
		msg.SetMeta(extension, map[string]any{"question": n})
	}
	r, err := c.send(ctx, msg, nil)
	if number != "" && errors.Is(err, a2a.ErrUnsupportedOperation) {
		// The Factor has an answer to that question, and is working on or done.
		return c.Collect(ctx, question)
	}
	return r, err
}

func (c *Client) send(ctx context.Context, msg *a2a.Message, started func(Reply)) (Reply, error) {
	cl, err := c.dial(ctx)
	if err != nil {
		return Reply{}, err
	}
	var r Reply
	for ev, err := range cl.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: msg}) {
		if err != nil {
			if r.Request == "" {
				return r, err
			}
			break // it has the request, whose answer can be asked for
		}
		first := r.Request == ""
		r.take(ev)
		if first && r.Request != "" && started != nil {
			started(r)
		}
	}
	if r.Request == "" {
		return r, Unsure{errors.New("the Factor did not say what came of the request")}
	}
	return c.wait(ctx, cl, r)
}

// taskOf is the request an ID is for, which may be that of one of its questions.
func taskOf(id string) a2a.TaskID {
	request, _, _ := strings.Cut(id, ".")
	return a2a.TaskID(request)
}

// Collect is where a request stands now. One still running is waited for, as long
// as ctx lasts.
func (c *Client) Collect(ctx context.Context, request string) (Reply, error) {
	cl, err := c.dial(ctx)
	if err != nil {
		return Reply{}, err
	}
	return c.wait(ctx, cl, Reply{Request: string(taskOf(request)), State: Working})
}

// Cancel stops a request.
func (c *Client) Cancel(ctx context.Context, request string) (Reply, error) {
	cl, err := c.dial(ctx)
	if err != nil {
		return Reply{}, err
	}
	task, err := cl.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskOf(request)})
	// The SDK at the other end takes no cancel in the moment a request comes to its
	// question.
	for tries := 0; tries < 10 && ctx.Err() == nil && errors.Is(err, a2a.ErrTaskNotCancelable); tries++ {
		time.Sleep(50 * time.Millisecond)
		task, err = cl.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskOf(request)})
	}
	if errors.Is(err, a2a.ErrTaskNotCancelable) {
		return c.Collect(ctx, request) // it has ended already
	}
	if err != nil {
		return Reply{}, err
	}
	var r Reply
	r.take(task)
	return r, nil
}

// wait follows a request until it ends or asks something, through lost connections
// and the ones the Factor ends, and then tells the Factor that the news arrived.
func (c *Client) wait(ctx context.Context, cl *a2aclient.Client, r Reply) (Reply, error) {
	for r.State == Working {
		task, err := cl.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(r.Request), HistoryLength: new(int)})
		switch {
		case err == nil:
			r.take(task)
		case ctx.Err() != nil:
			return r, ctx.Err()
		case errors.Is(err, ErrGone), errors.Is(err, a2a.ErrTaskNotFound), errors.As(err, new(NotNow)):
			return r, err
		case c.removed():
			return r, ErrGone
		}
		if r.State != Working {
			break
		}
		if err == nil {
			for ev, err := range cl.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: a2a.TaskID(r.Request)}) {
				if err != nil {
					break
				}
				r.take(ev)
			}
		}
		if r.State != Working {
			break
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if r.Request != "" {
		// Without this the Factor has its user told that the news is waiting, which
		// is the worst that losing it does.
		_, _ = c.call(ctx, http.MethodPost, SeenPath+"?task="+url.QueryEscape(r.Request), "")
	}
	return r, nil
}

func (c *Client) dial(ctx context.Context) (*a2aclient.Client, error) {
	hc, base, err := c.reach(ctx)
	if err != nil {
		return nil, err
	}
	return a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{a2a.NewAgentInterface(base, a2a.TransportProtocolJSONRPC)},
		a2aclient.WithJSONRPCTransport(hc))
}

// take updates r with what an event says.
func (r *Reply) take(ev a2a.Event) {
	switch ev := ev.(type) {
	case *a2a.Task:
		r.Request, r.Chat = string(ev.ID), ev.ContextID
		r.status(ev.Status)
		if r.State == Answered {
			for _, artifact := range ev.Artifacts {
				r.Text = textOf(artifact.Parts)
			}
		}
	case *a2a.TaskStatusUpdateEvent:
		r.Request, r.Chat = string(ev.TaskID), ev.ContextID
		r.status(ev.Status)
	}
}

func (r *Reply) status(s a2a.TaskStatus) {
	switch s.State {
	case a2a.TaskStateCompleted:
		r.State = Answered
	case a2a.TaskStateInputRequired:
		r.State = Asking
	case a2a.TaskStateCanceled:
		r.State = Cancelled
	case a2a.TaskStateFailed, a2a.TaskStateRejected:
		r.State = Failed
	default:
		r.State = Working
	}
	r.Text, r.Options, r.Question = "", nil, ""
	if s.Message == nil {
		return
	}
	r.Text = textOf(s.Message.Parts)
	meta, _ := s.Message.Metadata[extension].(map[string]any)
	if number, ok := meta["question"].(float64); ok {
		r.Question = fmt.Sprintf("%s.%.0f", r.Request, number)
	}
	options, _ := meta["options"].([]any)
	for _, option := range options {
		if text, ok := option.(string); ok {
			r.Options = append(r.Options, text)
		}
	}
}

func textOf(parts a2a.ContentParts) string {
	var out []string
	for _, p := range parts {
		if text := p.Text(); text != "" {
			out = append(out, text)
		}
	}
	return strings.Join(out, "\n")
}
