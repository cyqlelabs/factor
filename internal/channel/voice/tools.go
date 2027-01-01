package voice

import (
	"context"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/tools"
)

// sayTool is how a turn that is not a spoken conversation — a task another
// agent handed this machine, a written chat, a scheduled task — says
// something out loud here. Without it, a task asking to be read out on this
// machine had no way to reach the speakers but its own: the model tried to
// install espeak-ng, lifted the speech server's token out of /proc to
// synthesise a WAV, and played it through the media player.
type sayTool struct {
	voice *Voice
}

func (t *sayTool) Name() string { return "voice_say" }

func (t *sayTool) Description() string {
	return "Say something out loud on this machine's speakers, in Factor's own voice. Use it when a turn " +
		"whose reply is not already spoken — a task from another agent, a written chat — is asked to " +
		"say, announce or read something aloud here. Never install a " +
		"synthesizer or play an audio file for this. In a spoken conversation, a phone call included, just answer: " +
		"the reply is already spoken, and a caller does not hear these speakers. It returns once the words have been heard out."
}

func (t *sayTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"message": map[string]any{
				"type":        "string",
				"description": "What to say, written as it should be heard: plain sentences, no markdown",
			},
			"at_home": map[string]any{
				"type": "boolean",
				"description": "Only for a turn on a phone call: true when the caller asked for this to be said " +
					"at home, where they cannot hear it",
			},
		},
		"required": []string{"message"},
	}
}

func (t *sayTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	message := strings.TrimSpace(tools.StringArg(args, "message"))
	if message == "" {
		return tools.Errorf("message is required")
	}
	tc := tools.ToolContextFrom(ctx)
	outlet := tc.Outlet
	if outlet == "" {
		outlet = tc.Channel
	}
	if outlet == t.voice.Name() {
		// A spoken turn holds the floor until it answers, so waiting for the
		// floor here would wait for itself; a scheduled one reporting to the
		// speakers would say it twice.
		return tools.Errorf("this turn's reply is already spoken — say it in your reply")
	}
	if tc.Channel == "phone" && !tools.BoolArg(args, "at_home", false) {
		// Told so in words alone, the model still took these speakers for the
		// line now and then, and the caller heard silence.
		return tools.Errorf("the caller cannot hear these speakers, so nothing was said — answer them in " +
			"your reply, or set at_home if they asked for this to be said at home")
	}
	if tc.Audience == "" && t.voice.Audience("") == tools.AudienceShared {
		return tools.Errorf("somebody else is in the room here and this turn may hold private details, so " +
			"nothing was said aloud — say so, or put it in writing")
	}
	if t.voice.runCtx == nil || t.voice.runCtx.Err() != nil {
		return tools.Errorf("the voice channel is not running, so nothing was said aloud")
	}
	if err := t.voice.speakWhenIdle(ctx, tools.Signed(ctx, message)); err != nil {
		return tools.Errorf("it was not said aloud in full: %v", err)
	}
	return tools.Textf("Said aloud on this machine's speakers.")
}

// roomTool is how the conversation itself corrects the room. Sound can only
// report people who make it: somebody who walks in and listens is invisible
// to every acoustic signal, and somebody who leaves is announced by nothing
// at all. Both of those are routinely said out loud — "Roxana just got here",
// "she's gone, it's just me" — so the model is the sensor for them, and this
// is where what it heard becomes state.
type roomTool struct {
	voice *Voice
}

func (t *roomTool) Name() string { return "room" }

func (t *roomTool) Description() string {
	return "Report who else is within earshot, so replies and memory stay scoped to the room. " +
		"Use action=company when someone joins or you learn a person is present who has not spoken " +
		"(names optional); action=alone when the user says everyone has left; action=left with a name " +
		"for one person leaving; action=status to check. alone and left take quote: the user's own " +
		"words, said on the microphone just now, that say so — they are checked, and a room is never " +
		"emptied on an inference or on something said earlier in the conversation. While company is " +
		"present the conversation runs in a shared session and only shared memory is recalled, so " +
		"nothing said in private is repeated out loud. Call it as soon as you learn the room changed, " +
		"not at the end of the turn."
}

func (t *roomTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"company", "alone", "left", "status"},
				"description": "What changed about who is in the room",
			},
			"names": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Who joined, for company; who left, for left",
			},
			"quote": map[string]any{
				"type":        "string",
				"description": "For alone and left: the user's words, from what they just said, that say the person is gone",
			},
		},
		"required": []string{"action"},
	}
}

func (t *roomTool) Execute(_ context.Context, args map[string]any) *tools.Result {
	r := t.voice.room
	if r == nil {
		return tools.Errorf("room isolation is off (channels.voice.room_isolation)")
	}
	now := time.Now()
	rescoped := false
	switch tools.StringArg(args, "action") {
	case "company":
		r.declare(true, stringsArg(args, "names"), now)
		// Recording the company is not the same as being discreet about it.
		// This turn was assembled for an empty room — its context holds
		// whatever private memory was recalled into it — so it ends here and
		// the question is asked again under the shared session. Nothing it
		// was about to say is spoken.
		rescoped = t.voice.rescopeTurn()
	case "alone":
		if res := t.saidSo(args); res != nil {
			return res
		}
		r.declare(false, nil, now)
	case "left":
		names := stringsArg(args, "names")
		if len(names) == 0 {
			return tools.Errorf("names is required for action=left; use action=alone if everyone has gone")
		}
		if res := t.saidSo(args); res != nil {
			return res
		}
		for _, n := range names {
			r.forget(n)
		}
	case "status":
	default:
		return tools.Errorf("unknown action; use company, alone, left, or status")
	}
	st := r.snapshot(now)
	if !st.Shared {
		return tools.Textf("The room is private: nobody but the user is within earshot.")
	}
	if rescoped {
		return tools.Textf("Noted: the room is shared with %s. This turn was assembled while the room "+
			"was private, so it ends here and the user's question is being asked again under the shared "+
			"scope — say nothing more.", strings.Join(st.Present, ", "))
	}
	return tools.Textf("The room is shared with %s. Replies are audible to them, and only shared "+
		"memory is being recalled. Nothing announces a departure to the microphone, so if the "+
		"user says nobody else is here, they are right and this state is stale: correct it with "+
		"action=alone, or action=left naming who went, quoting the words they just said.", strings.Join(st.Present, ", "))
}

// saidSo is the provenance check on emptying the room: the quoted words have
// to be ones the user said on the microphone within the last couple of
// minutes. Anything else — a model's inference, a line from earlier in the
// history that still reads as fresh — is refused, because a room wrongly
// called private says a secret to a guest, and on this machine the room was
// once emptied on the strength of a "we're alone" said two requests before.
func (t *roomTool) saidSo(args map[string]any) *tools.Result {
	quote := tools.StringArg(args, "quote")
	if strings.TrimSpace(quote) == "" {
		return tools.Errorf("quote is required: the user's words, from what they just said, that say the room emptied")
	}
	if !t.voice.saidRecently(quote) {
		return tools.Errorf("the user did not say %q on the microphone just now, so the room stays as it is; "+
			"only their own words, said now, can empty it", quote)
	}
	return nil
}

// stringsArg reads a JSON array of strings, which arrives as []any.
func stringsArg(args map[string]any, key string) []string {
	raw, _ := args[key].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
