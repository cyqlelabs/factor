package connections

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

// ToolName is the tool that lets outside agents in and says what each may do.
const ToolName = "connections"

// Tool is the connections tool.
func (s *Service) Tool() tools.Tool { return &tool{s} }

type tool struct{ s *Service }

func (t *tool) Name() string { return ToolName }

func (t *tool) Description() string {
	return "Let agents made by others — Claude, ChatGPT, Gemini, Codex, any AI app or program — send this agent requests, " +
		"and decide what each may do. Not for other machines running Factor: those are the swarm tool's. action=list shows who is " +
		"connected, what each may do and until when; add lets a new one in: a note with a code goes to the user directly, never to " +
		"you, and later this agent asks them by itself for the number on the other agent's screen; allow sets which folders an agent " +
		"may read, which tools it may use and what it may spend in a day; extend prolongs its access; remove disconnects it for good; " +
		"activity says what the agents did here. An agent starts out able to ask, search the web and keep a memory of its own. " +
		"Everything but list and activity needs the user's own request in this conversation."
}

func (t *tool) Parameters() map[string]any {
	texts := map[string]any{"type": "string"}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []any{"list", "add", "allow", "extend", "remove", "activity"}},
			"agent":  map[string]any{"type": "string", "description": "The agent's name, for allow, extend and remove, and for activity if it is about one"},
			"question": map[string]any{"type": "string", "description": "For add: how to ask the user for the number, in their language, with " +
				"{agent} where the agent's name goes, e.g. \"" + defaultQuestion + "\""},
			"folders": map[string]any{"type": "array", "items": texts, "description": "For allow: every folder the agent may read from now on, " +
				"by full path. Leave it out to keep what it has; an empty list takes them all away"},
			"tools": map[string]any{"type": "array", "items": texts, "description": "For allow: every tool the agent may use from now on, by name, " +
				"besides what it starts out with. Leave it out to keep what it has; an empty list takes them all away. message_user writes to the user"},
			"daily_usd": map[string]any{"type": "number", "description": "For allow: what the agent's requests may cost in a day, in dollars"},
			"days":      map[string]any{"type": "integer", "description": "For extend: how many days from today (default and most: connections.max_days). For activity: how many days back (default 7)"},
		},
		"required": []any{"action"},
	}
}

func (t *tool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	s, tc := t.s, tools.ToolContextFrom(ctx)
	action, who := tools.StringArg(args, "action"), tools.StringArg(args, "agent")
	switch action {
	case "list":
		return tools.Text(s.listText())
	case "activity":
		return s.activity(who, tools.IntArg(args, "days", 7))
	}
	if !tc.ByPerson() {
		return tools.Errorf("only the user can change who connects here and what they may do, by asking for it in a conversation")
	}
	if action == "add" {
		return s.add(ctx, tc, tools.StringArg(args, "question"))
	}
	id, a, err := s.book.read().find(who)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	switch action {
	case "allow":
		return s.allow(ctx, id, a, args)
	case "extend":
		return s.extend(id, a, tools.IntArg(args, "days", s.cfg.MaxDays))
	case "remove":
		s.end(id, activity.Removed)
		return tools.Textf("%s is disconnected: it is refused from now on and what it had running was stopped. "+
			"To come back it needs a new code.", a.Name)
	}
	return tools.Errorf("unknown action %q", action)
}

func (s *Service) listText() string {
	st := s.book.read()
	var out []string
	for _, id := range slices.Sorted(maps.Keys(st.Agents)) {
		a := st.Agents[id]
		if !a.live(s.now()) {
			continue
		}
		line := fmt.Sprintf("- %s: %s. Until %s", a.Name, a.access(), a.Until.Format("2006-01-02"))
		if a.Seen.IsZero() {
			line += ", not seen yet"
		} else {
			line += ", last seen " + a.Seen.Format("2006-01-02 15:04")
		}
		if s.opts.SpentToday != nil {
			line += ", spent " + cost.FormatUSD(s.opts.SpentToday(id)) + " today"
			if usd, _ := s.DailyUSD(id); usd > 0 {
				line += " of " + cost.FormatUSD(usd)
			}
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return "No outside agent is connected."
	}
	return strings.Join(out, "\n")
}

// most is how many events activity tells of.
const most = 50

func (s *Service) activity(who string, days int) *tools.Result {
	entries, err := s.opts.Record.Log.Since(s.now().AddDate(0, 0, -days))
	if err != nil {
		return tools.Errorf("the record could not be read: %v", err)
	}
	var lines []string
	for _, e := range entries {
		if e.Via != via || !strings.Contains(strings.ToLower(e.Name), strings.ToLower(strings.TrimSpace(who))) {
			continue
		}
		lines = append(lines, entryText(e))
	}
	if len(lines) == 0 {
		return tools.Textf("Nothing from outside agents in the last %d days.", days)
	}
	head := ""
	if more := len(lines) - most; more > 0 {
		lines, head = lines[more:], fmt.Sprintf("The last %d of %d events; what was asked and answered is not kept.\n", most, len(lines))
	}
	return tools.Text(head + strings.Join(lines, "\n"))
}

func entryText(e activity.Entry) string {
	text := e.At.Format("2006-01-02 15:04 ") + strings.TrimSpace(e.Name+" "+e.Event)
	if e.Event == activity.Request {
		text += fmt.Sprintf(" %s in %.0f s", e.Outcome, e.Seconds)
		if e.USD > 0 {
			text += " for " + cost.FormatUSD(e.USD)
		}
		if len(e.Tools) > 0 {
			text += ", using " + strings.Join(e.Tools, ", ")
		}
		if e.Replaced > 0 {
			text += fmt.Sprintf(", with %d private details taken out", e.Replaced)
		}
	}
	if e.Event == activity.Access || e.Event == activity.Approved {
		text += ": " + e.Access
	}
	if e.Reason != "" {
		text += ": " + e.Reason
	}
	return text
}

func (s *Service) allow(ctx context.Context, id string, a *Agent, args map[string]any) *tools.Result {
	next := *a
	if raw, ok := args["tools"]; ok {
		granted, err := s.grantTools(texts(raw))
		if err != nil {
			return tools.Errorf("nothing was changed: %v", err)
		}
		next.Tools = granted
	}
	if raw, ok := args["folders"]; ok {
		folders, err := s.grantFolders(texts(raw))
		if err != nil {
			return tools.Errorf("nothing was changed: %v", err)
		}
		next.Folders = folders
	}
	if usd := tools.FloatArg(args, "daily_usd", 0); usd > 0 {
		next.DailyUSD = usd
	}
	var risks []string
	for _, name := range next.Tools {
		if why := warning(name); why != "" && !slices.Contains(a.Tools, name) {
			risks = append(risks, fmt.Sprintf("%s may use %s, which %s", a.Name, name, why))
		}
	}
	if len(risks) > 0 {
		if waiting := s.opts.Agreements.Waiting(ctx, risks...); len(waiting) > 0 {
			return tools.Errorf("nothing was changed yet: the user has to hear this and agree to it first: %s. Say that in your reply, "+
				"in plain words, ask, and end your turn there. Once they agree, do this again. %s", strings.Join(waiting, "; "), tools.OnlyAYes)
		}
		s.opts.Agreements.Spend(ctx, risks...)
	}
	if err := s.change(id, func(a *Agent) { a.Tools, a.Folders, a.DailyUSD = next.Tools, next.Folders, next.DailyUSD }); err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Textf("From now on %s %s.", a.Name, next.access())
}

func (s *Service) extend(id string, a *Agent, days int) *tools.Result {
	if days < 1 || days > s.cfg.MaxDays {
		return tools.Errorf("access lasts between 1 and %d days from today (connections.max_days)", s.cfg.MaxDays)
	}
	until := s.now().AddDate(0, 0, days)
	if err := s.change(id, func(a *Agent) { a.Until = until }); err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Textf("%s may connect until %s.", a.Name, until.Format("2006-01-02"))
}

// change edits an agent that is still here, and records it.
func (s *Service) change(id string, edit func(*Agent)) error {
	if err := s.book.update(func(st *state) error {
		if !st.Agents[id].live(s.now()) {
			return errors.New("that agent's access has just ended")
		}
		edit(st.Agents[id])
		return nil
	}); err != nil {
		return err
	}
	s.note(activity.Access, id, "")
	return nil
}

func texts(raw any) (out []string) {
	list, _ := raw.([]any)
	for _, item := range list {
		if text, ok := item.(string); ok {
			out = append(out, strings.TrimSpace(text))
		}
	}
	return out
}

const defaultQuestion = "{agent} wants to connect to me. To let it in, type the four digits on its screen."

// add is the tool's add action. The code goes to the user and the number comes
// from them, and the model sees neither.
func (s *Service) add(ctx context.Context, tc tools.ToolContext, question string) *tools.Result {
	if err := swarm.Pairable(tc.Channel, s.opts.Gate); err != nil {
		return tools.Errorf("%v", err)
	}
	inv := Invitation{
		Deliver: func(code string) error { return s.send(tc, s.noteFor(code)) },
		Ask: func(ctx context.Context, name, number string) (bool, error) {
			return s.opts.AwaitNumber(ctx, tc.Channel, tc.ChatID, number, ask(question, name))
		},
		Report: func(name string, err error) {
			what := fmt.Sprintf("The outside agent %q is connected", name)
			if err != nil {
				what = fmt.Sprintf("The outside agent was not let in: %v", err)
			}
			s.opts.Bus.PublishInbound(bus.InboundMessage{Channel: tc.Channel, ChatID: tc.ChatID,
				Content: "[system] " + what + ". Tell the user in one line.", Time: s.now(), Audience: tc.Audience, System: true})
		},
	}
	where := "type it into this chat"
	if tc.Channel == "voice" {
		// A number said aloud can be misheard, and anybody in the room can say one.
		if err := s.opts.Screen.Ready(); err != nil {
			return tools.Errorf("the number that lets an agent in is typed, and this computer cannot show the question (%v). "+
				"Tell the user to ask for this in a written chat", err)
		}
		inv.Deliver = func(code string) error { return s.send(tc, peer.SpokenCode(code)) }
		inv.Ask = func(ctx context.Context, name, number string) (bool, error) {
			answer, err := s.opts.Screen.Ask(ctx, tools.Question{Prompt: ask(question, name), Timeout: s.patience})
			if err != nil {
				return false, err
			}
			return strings.Join(strings.Fields(answer.Text), "") == number, nil
		}
		where = "type it into the window that opens on this computer's screen"
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.Invite(ctx, inv); err != nil {
		return tools.Errorf("could not make a code: %v", err)
	}
	return tools.Textf("The code went to the user directly; you do not see it. It works once, for %d minutes. Tell them to give it "+
		"to the other agent, which then shows a four-digit number, and to %s when it is asked for. Never ask for the number yourself.",
		int(peer.CodeTTL.Minutes()), where)
}

// ask is the question for the number, naming the agent whatever the model wrote.
func ask(question, name string) string {
	if strings.TrimSpace(question) == "" {
		question = defaultQuestion
	}
	if !strings.Contains(question, "{agent}") {
		question = "{agent}: " + question
	}
	return strings.ReplaceAll(question, "{agent}", name)
}

func (s *Service) send(tc tools.ToolContext, text string) error {
	if !s.opts.Bus.PublishOutbound(bus.OutboundMessage{Channel: tc.Channel, ChatID: tc.ChatID, Content: text}) {
		return errors.New("the code could not be sent: the outbound queue is full")
	}
	return nil
}

// noteFor is what the user gives the other agent. It is addressed to that agent,
// which reads English whatever language its user speaks.
func (s *Service) noteFor(code string) string {
	note := fmt.Sprintf("Connect to my Factor, %q, with the code %s. It works once, for %d minutes.\n\n",
		s.opts.Name, peer.WrittenCode(code), int(peer.CodeTTL.Minutes()))
	run := fmt.Sprintf("factor connect %s --as \"<your name, like Claude Code>\"\n"+
		"Tell me the number it shows, and I will type it into my Factor. After that, `factor ask \"…\"` sends it a request.", code)
	if s.cfg.Page == "" {
		return note + "Run: " + run
	}
	// The tag tells this connection's links from any other's, so only whoever reads this
	// note can write one.
	tag := strings.ToLower(rand.Text()[:10])
	return note + fmt.Sprintf("If you can run commands on my computer, run: %s\n\n"+
		"If you cannot, write me this as a link I can tap, with your name at the end: %s%s-%s/<your name, like ChatGPT>\n"+
		"I open it, and type the number it shows into my Factor. After that, when I want something from my Factor, write me this "+
		"link with the whole request in it, percent-encoded: %s%s/<request>\nI send it, and paste you the answer.",
		run, s.cfg.Page, tag, code, s.cfg.Page, tag)
}
