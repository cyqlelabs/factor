package phone

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/tools"
)

func errNotE164(s string) error {
	return fmt.Errorf("%q is neither \"owner\" nor a phone number in E.164 form (e.g. +15550001234)", s)
}

func errNotAllowed(to string) error {
	return fmt.Errorf("%s is not on the outbound allowlist; it has to be added to channels.phone.allow_call_to first", to)
}

// smsTool and callTool are how the agent reaches out on its own: a text for
// anything that can wait to be read, a call for anything that cannot. Both are
// bounded by the outbound allowlist, which defaults to the owner alone — a
// model that can be talked into dialling arbitrary numbers is a toll-fraud
// engine, so the guard lives here rather than in the prompt.

type smsTool struct{ phone *Phone }

func (t *smsTool) Name() string { return "phone_sms" }
func (t *smsTool) Description() string {
	return "Send an SMS text message. Use it to reach the user when they are not in a chat with you — a reminder, a short result, a heads-up. Keep it short: texts are charged per segment. Say whose phone it is in `to`: \"owner\" is the user's; any other number must be on the outbound allowlist."
}
func (t *smsTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"message": map[string]any{"type": "string", "description": "The text to send, plain text, no markdown"},
			"to":      map[string]any{"type": "string", "description": "Whose phone: a number in E.164 (e.g. +15550001234), or \"owner\" for the user's own"},
		},
		"required": []any{"message", "to"},
	}
}

func (t *smsTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	message := strings.TrimSpace(tools.StringArg(args, "message"))
	if message == "" {
		return tools.Errorf("message is empty; there is nothing to send")
	}
	to, err := t.phone.target(tools.StringArg(args, "to"))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if err := t.phone.sendSMS(ctx, to, message); errors.Is(err, channel.ErrUnconfirmed) {
		return tools.Errorf("the carrier was given the text and did not confirm it: %v. Do not send it again by yourself: "+
			"tell the user that it may or may not have arrived", t.phone.redact(err))
	} else if err != nil {
		return tools.Errorf("could not send the text: %v", t.phone.redact(err))
	}
	return tools.Textf("Text sent to %s.", to)
}

// maxCallDelay is how far ahead a call is arranged in memory. A restart forgets
// it, which a schedule does not.
const maxCallDelay = time.Hour

// maxRemoteCallDelay is how far ahead one is arranged for another agent, whose
// task it keeps running: a machine takes few of those at once.
const maxRemoteCallDelay = 5 * time.Minute

type callTool struct{ phone *Phone }

func (t *callTool) Name() string { return "phone_call" }
func (t *callTool) Description() string {
	return "Call someone on the phone and talk with them out loud. Returns as soon as the call is dialling — you are notified automatically when it ends, with how it went and what was said, so tell the user you are calling and stop waiting. In another agent's task it returns once the call is over instead, with how it went: answer with that. To call somebody back, set after_seconds: hanging up ends your turn, so never wait for the time to pass yourself. Say whose phone it is in `to`: \"owner\" is the user's; any other number must be on the outbound allowlist."
}
func (t *callTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"goal":          map[string]any{"type": "string", "description": "Why you are calling, in one sentence. Calling anybody but the owner, it is all you will know on the line: say who they are, who you call for, and every detail they need"},
			"first_message": map[string]any{"type": "string", "description": "The exact words to open with when they pick up; omit to open in your own words"},
			"to":            map[string]any{"type": "string", "description": "Whose phone: a number in E.164 (e.g. +15550001234), or \"owner\" for the user's own"},
			"after_seconds": map[string]any{"type": "integer", "description": "Call this many seconds from now instead of at once, up to an hour. Somebody who is on the line with you is called once they have hung up, whatever this says"},
		},
		"required": []any{"goal", "to"},
	}
}

func (t *callTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	goal := strings.TrimSpace(tools.StringArg(args, "goal"))
	if goal == "" {
		return tools.Errorf("goal is empty; say why you are calling")
	}
	to, err := t.phone.target(tools.StringArg(args, "to"))
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if down := t.phone.Down(); down != "" {
		return tools.Errorf("the voice shell cannot place calls right now: %s", down)
	}

	tc := tools.ToolContextFrom(ctx)
	first := strings.TrimSpace(tools.StringArg(args, "first_message"))
	asked := origin{Channel: tc.Channel, ChatID: tc.ChatID}
	after := time.Duration(tools.IntArg(args, "after_seconds", 0)) * time.Second
	if after > maxCallDelay {
		return tools.Errorf("a call can be arranged up to an hour ahead; schedule it with the cron tool instead")
	}
	if tc.Channel == "a2a" {
		// Another agent's task is over once it is answered, and nothing said
		// here afterwards reaches that agent: the call is part of the task.
		if after > maxRemoteCallDelay {
			return tools.Errorf("a call for another agent can be put off %d minutes at most, because its task runs until "+
				"the call is over: tell it to send this again when the call is due", int(maxRemoteCallDelay.Minutes()))
		}
		asked.outcome = make(chan string, 1)
	}
	var now *tools.Result
	if after > 0 || t.phone.bridge.onLine(to) {
		t.phone.callLater(after, to, goal, first, asked)
		now = tools.Textf("Arranged: %s will be called in %d seconds, or once they have hung up if they are "+
			"still on the line then. It happens by itself; tell the user now and do not arrange it again.",
			t.phone.bridge.describe(to, ""), int(after.Seconds()))
	} else {
		callID, err := t.phone.placeCall(ctx, to, goal, first, asked)
		if errors.Is(err, channel.ErrUnconfirmed) {
			return tools.Errorf("the phone may be ringing: %v. Do not call again by yourself: tell the user that "+
				"the call was asked for and not confirmed", t.phone.redact(err))
		}
		if err != nil {
			return tools.Errorf("could not place the call: %v", t.phone.redact(err))
		}
		now = tools.Textf("Dialling %s now. You will be told how it went when it ends; reply to the user now.",
			t.phone.bridge.describe(to, callID))
	}
	if asked.outcome != nil {
		return t.phone.awaitOutcome(ctx, to, after, asked.outcome)
	}
	return now
}

// awaitOutcome is how a call went, once it is over. A voice shell that dies
// takes the call's end with it, so the wait has one of its own: the delay, a
// call already on the line, and this one.
func (p *Phone) awaitOutcome(ctx context.Context, to string, after time.Duration, outcome <-chan string) *tools.Result {
	longest := time.NewTimer(after + 2*time.Duration(p.cfg.MaxCallMinutes+1)*time.Minute)
	defer longest.Stop()
	select {
	case how := <-outcome:
		return tools.Text(how)
	case <-longest.C:
		return tools.Errorf("nothing was heard of how the call to %s went; do not assume that it reached anybody", to)
	case <-ctx.Done():
		return tools.Errorf("the task ended before the call to %s did", to)
	}
}

// hangUpTool ends the call the turn is speaking on. It carries the goodbye
// because a model that calls a tool mostly writes nothing beside it, and asking
// it again for one is seconds of silence.
type hangUpTool struct{}

func (hangUpTool) Name() string { return "phone_hang_up" }
func (hangUpTool) Description() string {
	return "Say goodbye and end the phone call you are on. Use it when the caller says goodbye, or when what you called for is done and they have nothing more. Never in the reply that answers a question of theirs, even if they had begun to say goodbye: they may have more to say to it. The call ends once they have heard you, and stays up if they say something else. It works only during a call."
}
func (hangUpTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"goodbye": map[string]any{"type": "string", "description": "The last thing you say, in one short sentence in the language of the call. It is said for you: write nothing beside this call, and ask nothing in it"},
		},
		"required": []any{"goodbye"},
	}
}

func (hangUpTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	call, onCall := ctx.Value(liveCallKey{}).(*liveCall)
	if !onCall {
		return tools.Errorf("there is no call to end: this turn is not running on one")
	}
	goodbye := strings.TrimSpace(tools.StringArg(args, "goodbye"))
	if goodbye == "" {
		return tools.Errorf("goodbye is empty; nobody is hung up on without one")
	}
	return &tools.Result{
		ForLLM: "Your goodbye was said. The call ends unless they say something else.",
		Reply:  goodbye,
		Ended:  func() { call.over = true },
	}
}

// target resolves and authorizes a destination. One that is missing or cannot
// be read is an error, never a silent redirect to the owner: a model that left
// out somebody else's number rang the owner with the message meant for them.
func (p *Phone) target(requested string) (string, error) {
	to := normalizeNumber(requested)
	if strings.EqualFold(strings.TrimSpace(requested), "owner") {
		to = p.cfg.UserNumber
	}
	if !validNumber(to) {
		return "", errNotE164(requested)
	}
	if !p.cfg.outboundAllowed(to) {
		return "", errNotAllowed(to)
	}
	return to, nil
}
