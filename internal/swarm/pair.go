package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/user"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

// pairAppID namespaces the swarm's mailboxes on a rendezvous.
const pairAppID = "fctr.app/swarm/pair/v1"

// Codes never pass through the model. The agent that makes one sends it to
// the user itself and tells the model only that it did; the agent that takes
// one asks the user for it directly and hands it to the pairing unread. A
// model provider that saw a live code could claim the mailbox first.

// SetAsker is how the join action asks the user for a code without the
// model seeing the answer: the same routes ask_user takes.
func (s *Service) SetAsker(ask func(ctx context.Context) tools.Asker) { s.asker = ask }

// SetPairingGate adds a condition a channel must meet before it may pair:
// on Telegram, an allow_from list.
func (s *Service) SetPairingGate(gate func(channel string) error) { s.gate = gate }

// grantSentence says what a new member will be allowed to do here, which is
// said when a code is handed out or accepted.
func grantSentence() string {
	who := "the user Factor runs as"
	if u, err := user.Current(); err == nil {
		who = u.Username
		if u.Uid == "0" {
			who = "root"
		}
	}
	return fmt.Sprintf("It will be able to run commands on this machine, as %s.", who)
}

// roleSentence is grantSentence for the role a new machine is given here.
func roleSentence(role string) string {
	if role == RoleGuest {
		return "It joins as a guest: here it may only ask, search the web and use a memory space of its own."
	}
	return grantSentence()
}

func (s *Service) mine() peer.Envelope {
	env := peer.Envelope{Name: s.Name()}
	if st := s.book.Read(); st.Joined() {
		env.Swarm, env.Rendezvous = st.Roster.Swarm, st.Roster.Home
	}
	return env
}

// conclude acts on a finished exchange: a member admits a newcomer, a
// newcomer waits to see itself on the roster. It returns what to call the
// other machine.
func (s *Service) conclude(ctx context.Context, theirs peer.Envelope, role string) (string, error) {
	pub, err := DecodeKey(theirs.Key)
	if err != nil {
		return "", err
	}
	id := IDOf(pub)
	st := s.book.Read()
	switch {
	case st.Joined() && theirs.Swarm == "":
		if err := s.Admit(ctx, theirs.Key, theirs.Name, role); err != nil {
			return "", err
		}
	case st.Joined() && theirs.Swarm == st.Roster.Swarm:
	case st.Joined():
		return "", errors.New("both machines already belong to a swarm; remove one from its swarm first")
	case theirs.Swarm == "":
		return "", errors.New("neither machine is in a swarm; add the other machine from this one instead")
	default:
		if err := s.await(ctx, theirs, id); err != nil {
			return "", err
		}
	}
	return s.book.Read().Label(id), nil
}

// await is the newcomer's half of a pairing: it records the swarm it is
// joining and waits to see itself on that swarm's roster.
func (s *Service) await(ctx context.Context, theirs peer.Envelope, id string) error {
	if err := s.book.Update(func(st *State) error {
		st.Joining, st.Rendezvous = theirs.Swarm, theirs.Rendezvous
		st.call(id, theirs.Name)
		return nil
	}); err != nil {
		return err
	}
	s.relink()
	// The sponsor's commit can be pushed before this side has recorded the
	// swarm it joins, and a push for a swarm nobody is joining is refused;
	// so the roster is asked for until it lists this agent.
	deadline := time.Now().Add(time.Minute)
	for !s.book.Read().Joined() {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return errors.New("paired, but the swarm's roster has not arrived yet; it will once this agent reaches the rendezvous")
		}
		if _, link, _ := s.net(); link != nil && link.Online() {
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if r, err := link.Fetch(fctx, theirs.Swarm); err == nil {
				s.adopt(r, true)
			}
			cancel()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// relink points the link at the rendezvous the swarm meets at, reconnecting
// if it was connected somewhere else or not at all.
func (s *Service) relink() {
	want := s.rendezvousURL()
	if _, link, _ := s.net(); link != nil && link.URL() == strings.TrimRight(want, "/") {
		return
	}
	s.disconnect()
	s.Connect()
}

// Invite makes a code for a new machine and hands it to deliver, which puts
// it in front of the user. The pairing then waits in the background, up to
// the code's lifetime, and report is told how it ended.
func (s *Service) Invite(ctx context.Context, role string, deliver func(code string) error, report func(name string, err error)) error {
	if s.guest() {
		return errGuest
	}
	if err := s.Found(ctx); err != nil {
		return err
	}
	p, err := peer.MakeCode(ctx, s.rendezvousURL(), pairAppID)
	if err != nil {
		return err
	}
	if err := deliver(p.Code); err != nil {
		_ = p.Fail(err)
		return err
	}
	s.note(activity.Invited, "", "")
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.bg, peer.CodeTTL)
		defer cancel()
		theirs, err := p.Exchange(ctx, s.id, s.mine())
		if err != nil {
			s.note(activity.Refused, "", err.Error())
			report("", err)
			return
		}
		name, err := s.conclude(ctx, theirs, role)
		if err != nil {
			s.note(activity.Refused, "", err.Error())
		} else {
			p.Done()
		}
		report(name, err)
	}()
	return nil
}

// Join enters a code another machine made: it joins that machine's swarm, or,
// when this agent is a member and the other machine is new, admits it.
func (s *Service) Join(ctx context.Context, code, role string) (name string, err error) {
	base := s.rendezvousURL()
	if base == "" {
		return "", errors.New("no rendezvous is configured (swarm.rendezvous)")
	}
	undo := s.comeOnline()
	defer func() {
		if err != nil {
			undo()
		}
	}()
	p, err := peer.TakeCode(ctx, base, pairAppID, code)
	if err != nil {
		return "", err
	}
	theirs, err := p.Exchange(ctx, s.id, s.mine())
	if err != nil {
		return "", err
	}
	if name, err = s.conclude(ctx, theirs, role); err != nil {
		_ = p.Fail(err)
		return "", err
	}
	p.Done()
	return name, nil
}

// comeOnline opens the link for a pairing that may make this agent a member,
// so it can be reached the moment the sponsor's commit lists it: the members
// ask a newcomer its name and its addresses as soon as they see it. It
// returns what closes the link again when the pairing ends with this agent in
// no swarm.
func (s *Service) comeOnline() (undo func()) {
	if s.book.Read().Roster != nil {
		return func() {}
	}
	s.dial()
	return s.dropIfAlone
}

// dropIfAlone closes the link of an agent in no swarm, which the rendezvous
// would only cut off again and again.
func (s *Service) dropIfAlone() {
	if st := s.book.Read(); st.Roster == nil && st.Joining == "" {
		s.disconnect()
	}
}

// JoinByCode makes the code on this machine, for a member to enter, and
// waits for one to: the way a TV shows a code to link an account. factor init
// uses it on a new machine, where typing is easier on the member's side.
func (s *Service) JoinByCode(ctx context.Context, base string, show func(code string)) (name string, err error) {
	if base == "" {
		return "", errors.New("say which rendezvous to pair through")
	}
	if err := s.book.Update(func(st *State) error {
		st.Rendezvous = base
		return nil
	}); err != nil {
		return "", err
	}
	undo := s.comeOnline()
	defer func() {
		if err != nil {
			undo()
		}
	}()
	p, err := peer.MakeCode(ctx, base, pairAppID)
	if err != nil {
		return "", err
	}
	show(p.Code)
	theirs, err := p.Exchange(ctx, s.id, s.mine())
	if err != nil {
		return "", err
	}
	if name, err = s.conclude(ctx, theirs, RoleMember); err != nil {
		_ = p.Fail(err)
		return "", err
	}
	p.Done()
	return name, nil
}

func (s *Service) pairable(tc tools.ToolContext) error { return Pairable(tc.Channel, s.gate) }

// Pairable refuses pairing from where it must not start. gate, which may be nil,
// adds a condition of the channel's own.
func Pairable(channel string, gate func(channel string) error) error {
	if !bus.External(channel) {
		return errors.New("pairing starts from a chat or the microphone, where the code can reach the user")
	}
	if channel == "phone" {
		return errors.New("pairing over a phone call is not supported; use a chat or the microphone")
	}
	if gate != nil {
		return gate(channel)
	}
	return nil
}

// invite is the tool's invite action.
func (s *Service) invite(ctx context.Context, tc tools.ToolContext, role string) *tools.Result {
	if err := s.pairable(tc); err != nil {
		return tools.Errorf("%v", err)
	}
	if s.bus == nil {
		return tools.Errorf("this agent has no way to send the code")
	}
	deliver := func(code string) error {
		text := peer.WrittenCode(code)
		if tc.Channel == "voice" {
			text = peer.SpokenCode(code)
		}
		if !s.bus.PublishOutbound(bus.OutboundMessage{Channel: tc.Channel, ChatID: tc.ChatID, Content: text}) {
			return errors.New("the code could not be sent: the outbound queue is full")
		}
		return nil
	}
	report := func(name string, err error) {
		content := fmt.Sprintf("[system] The new machine %q joined the swarm. Tell the user.", name)
		if err != nil {
			content = fmt.Sprintf("[system] Adding the new machine to the swarm failed: %v. Tell the user.", err)
		}
		s.bus.PublishInbound(bus.InboundMessage{Channel: tc.Channel, ChatID: tc.ChatID, Content: content,
			Time: s.now(), Audience: tc.Audience, System: true})
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.Invite(ctx, role, deliver, report); err != nil {
		return tools.Errorf("could not make a code: %v", err)
	}
	return tools.Textf("A pairing code went to the user directly; you do not see it. On the new machine they "+
		"say \"join the swarm\" in their own words, then give it the code within %d minutes. Tell them that, "+
		"and this: %s", int(peer.CodeTTL.Minutes()), roleSentence(role))
}

// join is the tool's join action: it asks the user for the code itself.
func (s *Service) join(ctx context.Context, tc tools.ToolContext, prompt, role string) *tools.Result {
	if err := s.pairable(tc); err != nil {
		return tools.Errorf("%v", err)
	}
	if s.asker == nil {
		return tools.Errorf("this agent has no way to ask for the code")
	}
	asker := s.asker(ctx)
	if asker == nil {
		return tools.Errorf("this agent has no way to ask for the code")
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "Swarm code?"
	}
	actx, stopAsking := context.WithTimeout(ctx, 3*time.Minute)
	answer, err := asker.Ask(actx, tools.Question{Prompt: prompt, Timeout: 3 * time.Minute})
	stopAsking()
	if err != nil {
		return tools.Errorf("no code came: %v", err)
	}
	if answer.Dismissed || strings.TrimSpace(answer.Text) == "" {
		return tools.Errorf("the user gave no code")
	}
	code, err := peer.NormalizeCode(answer.Text)
	if err != nil {
		return tools.Errorf("the code was not understood (%v); ask the user to read it again digit by digit", err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	name, err := s.Join(ctx, code, role)
	if err != nil {
		return tools.Errorf("pairing failed: %v", err)
	}
	st := s.book.Read()
	return tools.Textf("Paired with %q: this agent and it are in one swarm of %d. %s", name, len(st.Roster.Members), roleSentence(role))
}

// TelegramGate refuses pairing over a Telegram bot that answers anyone: with
// no allow_from list, whoever finds the bot could add a machine to the swarm.
func TelegramGate(section json.RawMessage) func(channel string) error {
	return func(channel string) error {
		if channel != "telegram" {
			return nil
		}
		var tg struct {
			AllowFrom []string `json:"allow_from"`
		}
		_ = json.Unmarshal(section, &tg)
		if len(tg.AllowFrom) == 0 {
			return errors.New("pairing over Telegram needs channels.telegram.allow_from, so only the user's own chat can add a machine")
		}
		return nil
	}
}
