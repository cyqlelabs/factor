package connections

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// Invitation is how a new agent is let in: where its code goes, how the user is
// asked for the number on its screen, and who hears how it ended.
type Invitation struct {
	Deliver func(code string) error
	// Ask asks the user for the number the agent shows, and reports whether they
	// typed this one. It must never show it: the number tells the agent the user
	// is looking at from somebody else who had the code first.
	Ask    func(ctx context.Context, name, number string) (bool, error)
	Report func(name string, err error)
}

// Invite makes a code for a new agent. It returns once the code is delivered, and
// the pairing goes on by itself.
func (s *Service) Invite(ctx context.Context, inv Invitation) error {
	s.mu.Lock()
	running := s.running
	if running {
		s.pairing++
	}
	s.mu.Unlock()
	if !running {
		return errors.New("outside agents connect while the gateway runs")
	}
	done := func() {
		s.mu.Lock()
		s.pairing--
		s.mu.Unlock()
		s.nudge()
	}
	p, err := s.makeCode(ctx, inv)
	if err != nil {
		done()
		return err
	}
	s.note(activity.Invited, "", "")
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer done()
		name, err := s.receive(p, inv)
		if err != nil {
			s.opts.Record.Log.Add(activity.Entry{Via: via, Event: activity.Refused, Name: name, Reason: err.Error()})
		}
		if s.bg.Err() == nil {
			inv.Report(name, err)
		}
	}()
	return nil
}

func (s *Service) makeCode(ctx context.Context, inv Invitation) (*peer.Pairing, error) {
	if err := s.found(ctx); err != nil {
		return nil, err
	}
	p, err := peer.MakeCode(ctx, s.book.read().Roster.Home, guest.AppID)
	if err != nil {
		return nil, err
	}
	if err := inv.Deliver(p.Code); err != nil {
		return nil, p.Fail(err)
	}
	return p, nil
}

// receive sees an agent in, or turns it away. Nothing lists it before the user
// has typed its number, and a code that did not lead there is spent.
func (s *Service) receive(p *peer.Pairing, inv Invitation) (string, error) {
	theirs, number, err := p.Meet(s.bg, s.id, peer.Envelope{Name: s.opts.Name, Swarm: s.book.read().Roster.Swarm})
	if err != nil {
		return "", p.Fail(err)
	}
	name, done := s.call(theirs.Name)
	defer done()
	err = s.approve(theirs.Key, name, number, inv)
	refusal := ""
	if err != nil {
		refusal = err.Error()
	}
	// The mailbox can be gone by now, which the agent makes up for by asking.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = p.Answer(ctx, refusal)
	p.Done()
	return name, err
}

// call picks what a newcomer is called, and keeps the name for it until done.
func (s *Service) call(raw string) (name string, done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = s.book.read().name(raw, s.asked)
	key := strings.ToLower(name)
	s.asked[key] = true
	return name, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.asked, key)
	}
}

func (s *Service) approve(key, name, number string, inv Invitation) error {
	pub, err := wire.DecodeKey(key)
	if err != nil {
		return err
	}
	id := wire.IDOf(pub)
	known := func(st state) error {
		if st.Agents[id] != nil || slices.Contains(st.Roster.Removed, key) {
			return errors.New("this agent has been here before; it has to come with a new key")
		}
		return nil
	}
	if err := known(s.book.read()); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.bg, s.patience)
	defer cancel()
	right, err := inv.Ask(ctx, name, number)
	switch {
	case s.bg.Err() != nil:
		return errors.New("this Factor stopped before the number was typed")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("nobody typed the number in time")
	case err != nil:
		return fmt.Errorf("the number could not be asked for: %w", err)
	case !right:
		return errors.New("the number was wrong")
	}
	now := s.now()
	if err := s.book.update(func(st *state) error {
		if err := known(*st); err != nil {
			return err
		}
		st.Agents[id] = &Agent{Key: key, Name: name, Since: now, Until: now.AddDate(0, 0, s.cfg.MaxDays)}
		return nil
	}); err != nil {
		return err
	}
	ctx, cancel = context.WithTimeout(s.bg, 30*time.Second)
	defer cancel()
	err = s.open().WaitOnline(ctx)
	if err == nil {
		err = s.settle(ctx)
	}
	if err != nil {
		// Nobody is left half in: the agent was told nothing yet.
		s.refuse(id)
		return fmt.Errorf("the rendezvous was not told: %w", err)
	}
	s.note(activity.Approved, id, "")
	return nil
}
