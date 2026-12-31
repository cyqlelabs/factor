package speakers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Tool manages the saved voices. It exists where a channel tells voices apart,
// and it is how a voice gets its real name: the person telling the agent who
// they are is what turns "speaker-2" into "Roxana".
type Tool struct{ Store *Store }

func (t *Tool) Name() string { return "voice_speakers" }

func (t *Tool) Description() string {
	return "Manage the voices this machine recognizes, at the microphone and on phone calls. Use action=list " +
		"to see the saved voices; action=introduce when the person speaking to you now has just said their own " +
		"name (name is what they said), to save their voice and know them from then on — never for somebody " +
		"they are talking about. Do it in the same turn they say it, however little they have said, and before you " +
		"ask them for more: it then goes on by itself with what they say next, and without it nothing is saved. " +
		"It takes them talking, so ask whoever is to be saved for their name and, just as much, " + HowToTalk +
		". That whole request goes into the first_message of a call you place for it, and into what you write when " +
		"asked what they have to do. When the report of a call you placed says that a voice you were asked to save was " +
		"not, it saves the voice of whoever answered; action=rename to change the name of a " +
		"saved voice; action=forget to delete one. " +
		"A new name takes their conversation with it, from their next utterance on."
}

func (t *Tool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "introduce", "rename", "forget"},
				"description": "What to do with the saved voices",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "introduce: the name the person speaking gave. rename and forget: the saved voice to act on",
			},
			"new_name": map[string]any{
				"type":        "string",
				"description": "rename: the person's name",
			},
		},
		"required": []string{"action"},
	}
}

func (t *Tool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	name := strings.TrimSpace(tools.StringArg(args, "name"))
	action := tools.StringArg(args, "action")
	if action != "introduce" && tools.ToolContextFrom(ctx).Audience == tools.AudienceGuest {
		return tools.Errorf("the person on the line is not the user: only their own voice can be saved, with action=introduce")
	}
	if name == "" && action != "list" {
		return tools.Errorf("name is required")
	}
	switch action {
	case "list":
		return tools.Textf("%s", t.list(channel.TalkerFrom(ctx)))
	case "introduce":
		talker := t.Store.talker(ctx)
		if talker == nil {
			return tools.Errorf("nobody's voice was heard in this conversation, nor on a call placed from it in the last hour, so there is none to save")
		}
		done, err := talker.Introduce(ctx, name)
		if err != nil {
			return tools.Errorf("%v", err)
		}
		return tools.Textf("%s", done)
	case "rename":
		newName := strings.TrimSpace(tools.StringArg(args, "new_name"))
		if newName == "" {
			return tools.Errorf("new_name is required")
		}
		if err := t.Store.Rename(name, newName); err != nil {
			return tools.Errorf("%v", err)
		}
		return tools.Textf("%s is now %s.", name, newName)
	case "forget":
		if err := t.Store.Forget(name); err != nil {
			return tools.Errorf("%v", err)
		}
		slog.Info("speaker forgotten", "speaker", name)
		return tools.Textf("Forgot the voice of %s.", name)
	default:
		return tools.Errorf("unknown action (want list, introduce, rename, or forget)")
	}
}

func (t *Tool) list(talker channel.Talker) string {
	var b strings.Builder
	if names := t.Store.SetAside(); len(names) > 0 {
		b.WriteString("Known to the model that told voices apart before, and strangers to this one until they are " +
			"introduced again: " + strings.Join(names, ", ") + "\n")
	}
	profiles := t.Store.List()
	if len(profiles) == 0 {
		b.WriteString("No voices are saved yet.")
	}
	for _, p := range profiles {
		b.WriteString("- " + p.Name)
		if p.Primary {
			b.WriteString(" (primary)")
		}
		fmt.Fprintf(&b, " — %d utterances at the microphone, %d on calls\n", p.Utterances, p.Calls)
	}
	if talker != nil && talker.Name() != "" {
		b.WriteString("Speaking now: " + talker.Name())
	}
	return strings.TrimSpace(b.String())
}
