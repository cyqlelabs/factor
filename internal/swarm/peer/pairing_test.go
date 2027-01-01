package peer

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"salsa.debian.org/vasudev/gospake2"

	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

const testApp = "fctr.app/test"

// met is how one side of a Meet ended.
type met struct {
	theirs Envelope
	number string
	err    error
}

func meet(ctx context.Context, p *Pairing, id *Identity, name string) <-chan met {
	out := make(chan met, 1)
	go func() {
		theirs, number, err := p.Meet(ctx, id, Envelope{Name: name})
		out <- met{theirs, number, err}
	}()
	return out
}

func TestMeet(t *testing.T) {
	url := newRendezvous(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	factor, _ := NewIdentity()
	agent, _ := NewIdentity()
	for _, refusal := range []string{"", "the number was wrong"} {
		made, err := MakeCode(ctx, url, testApp)
		if err != nil {
			t.Fatal(err)
		}
		here := meet(ctx, made, factor, "Office")
		taken, err := TakeCode(ctx, url, testApp, made.Code)
		if err != nil {
			t.Fatal(err)
		}
		there := <-meet(ctx, taken, agent, "Claude")
		f := <-here
		if f.err != nil || there.err != nil {
			t.Fatal(f.err, there.err)
		}
		if f.number != there.number || len(f.number) != 4 || strings.Trim(f.number, "0123456789") != "" {
			t.Errorf("one side shows %q and the other %q", f.number, there.number)
		}
		if f.theirs.Name != "Claude" || f.theirs.Key != wire.EncodeKey(agent.Public) || there.theirs.Name != "Office" {
			t.Errorf("met %+v and %+v", f.theirs, there.theirs)
		}
		if err := made.Answer(ctx, refusal); err != nil {
			t.Fatal(err)
		}
		if err := taken.Verdict(ctx); (refusal == "") != (err == nil) ||
			refusal != "" && (!errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), refusal)) {
			t.Errorf("answered %q, heard %v", refusal, err)
		}
		made.Done()
		taken.Done()
	}
}

func TestACodeIsForOneKindOfPairing(t *testing.T) {
	AttachWait = 300 * time.Millisecond
	t.Cleanup(func() { AttachWait = 5 * time.Second })
	url := newRendezvous(t)
	p, err := MakeCode(context.Background(), url, testApp)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Done()
	for _, try := range []struct{ app, code string }{{"fctr.app/other", p.Code}, {testApp, "not a code"}} {
		if _, err := TakeCode(context.Background(), url, try.app, try.code); err == nil {
			t.Errorf("code %q opened a pairing of kind %q", try.code, try.app)
		}
	}
	if _, err := MakeCode(context.Background(), "ws://127.0.0.1:1", testApp); err == nil {
		t.Error("made a code with no rendezvous")
	}
}

func TestAWrongCode(t *testing.T) {
	url := newRendezvous(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	made, err := MakeCode(ctx, url, testApp)
	if err != nil {
		t.Fatal(err)
	}
	factor, _ := NewIdentity()
	agent, _ := NewIdentity()
	taken, err := TakeCode(ctx, url, testApp, number(made.Code)+"-00000000")
	if err != nil {
		t.Fatal(err)
	}
	here, there := meet(ctx, made, factor, ""), meet(ctx, taken, agent, "")
	if f := <-here; !errors.Is(f.err, errWrongCode) {
		t.Errorf("the one who made the code: %v", f.err)
	}
	if g := <-there; g.err == nil {
		t.Error("the one who guessed it got through")
	}
}

// middle is somebody between the two who knows the code: with each of them it
// runs the pairing by hand, so it may send what it likes when it likes.
type middle struct {
	*Pairing
	t      *testing.T
	ctx    context.Context
	theirs Envelope
}

// intrude takes the code and runs it as far as learning the other's key and
// commitment, with nothing of its own given away yet.
func intrude(t *testing.T, ctx context.Context, url, code string) *middle {
	t.Helper()
	p, err := TakeCode(ctx, url, testApp, code)
	if err != nil {
		t.Fatal(err)
	}
	m := &middle{Pairing: p, t: t, ctx: ctx}
	spake := gospake2.SPAKE2Symmetric(gospake2.NewPassword(p.Code), gospake2.NewIdentityS(p.app))
	m.must(p.rc.AddMessage(ctx, "pake", hex.EncodeToString(spake.Start())))
	return m.agree(spake)
}

// number is the half of a code that finds the mailbox.
func number(code string) string {
	plate, _, _ := strings.Cut(code, "-")
	return plate
}

func (m *middle) agree(spake gospake2.SPAKE2) *middle {
	body, err := m.next(m.ctx, "pake")
	m.must(err)
	other, _ := hex.DecodeString(body)
	m.key, err = spake.Finish(other)
	m.must(err)
	return m
}

func (m *middle) must(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

// learn reads the envelope the other side sent.
func (m *middle) learn() {
	body, err := m.next(m.ctx, "envelope")
	m.must(err)
	m.theirs, err = openEnvelope(m.key, m.other, body)
	m.must(err)
}

// pose sends an envelope of its own.
func (m *middle) pose(id *Identity, name, commit string) {
	env := Envelope{Key: wire.EncodeKey(id.Public), Name: name, Commit: commit,
		Proof: proofOf(id, m.key)}
	sealed, err := seal(m.key, m.side, env)
	m.must(err)
	m.must(m.rc.AddMessage(m.ctx, "envelope", sealed))
}

func (m *middle) reveals() (value []byte) {
	m.must(m.receive(m.ctx, "reveal", &value))
	return value
}

// Somebody who knows the code takes Factor's mailbox, takes the same number
// again to wait for the agent in, and picks the key it shows each of them as late
// as the pairing lets it, out of many. The two numbers agree no more often than
// chance.
func TestTheNumberCannotBeSteered(t *testing.T) {
	url := newRendezvous(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	factor, _ := NewIdentity()
	agent, _ := NewIdentity()
	keys := make([]*Identity, 32)
	for i := range keys {
		keys[i], _ = NewIdentity()
	}
	const rounds = 40
	same := 0
	for round := range rounds {
		made, err := MakeCode(ctx, url, testApp)
		if err != nil {
			t.Fatal(err)
		}
		here := meet(ctx, made, factor, "Office")
		toFactor := intrude(t, ctx, url, made.Code)
		toFactor.learn()

		// The mailbox is free once two sides have met in it, and its number goes to
		// whoever asks next: a new one under the old code, for the agent to find.
		spake := gospake2.SPAKE2Symmetric(gospake2.NewPassword(made.Code), gospake2.NewIdentityS(testApp))
		again, err := MakeCode(ctx, url, testApp)
		for ; err == nil && number(again.Code) != number(made.Code); again, err = MakeCode(ctx, url, testApp) {
			again.Done()
		}
		if err != nil {
			t.Fatal(err)
		}
		again.Code = made.Code
		toAgent := &middle{Pairing: again, t: t, ctx: ctx}
		toAgent.must(again.rc.AddMessage(ctx, "pake", hex.EncodeToString(spake.Start())))
		taken, err := TakeCode(ctx, url, testApp, made.Code)
		if err != nil {
			t.Fatal(err)
		}
		there := meet(ctx, taken, agent, "Claude")
		toAgent.agree(spake).learn()

		// It finishes with Factor first, passing the agent's commitment on, so
		// Factor's value is known to it before it shows the agent a key.
		value := []byte("what the middle would reveal")
		toFactor.pose(keys[0], "Claude", commitment(value))
		factors := toFactor.reveals()
		toFactor.must(toFactor.send(ctx, "reveal", value))
		f := <-here
		if f.err != nil {
			t.Fatal(f.err)
		}
		// Every key it holds is tried against the agent's value as it guesses it.
		guess := make([]byte, 32)
		pick := keys[round%len(keys)]
		for _, k := range keys {
			if numberOf(toAgent.key, map[string][]byte{toAgent.theirs.Key: guess, wire.EncodeKey(k.Public): factors}) == f.number {
				pick = k
			}
		}
		toAgent.pose(pick, "Office", commitment(factors))
		toAgent.must(toAgent.send(ctx, "reveal", factors))
		g := <-there
		if g.err != nil {
			t.Fatal(g.err)
		}
		if f.number == g.number {
			same++
		}
		toFactor.Done()
		toAgent.Done()
		made.Done()
		taken.Done()
	}
	// Two or more by chance is one run in a hundred thousand.
	if same > 1 {
		t.Errorf("the numbers agreed in %d of %d pairings with somebody in the middle", same, rounds)
	}
}

func TestAValueChangedAfterTheFact(t *testing.T) {
	url := newRendezvous(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	factor, _ := NewIdentity()
	mallory, _ := NewIdentity()
	for name, commit := range map[string]string{"another value": commitment([]byte("one")), "no commitment": ""} {
		made, err := MakeCode(ctx, url, testApp)
		if err != nil {
			t.Fatal(err)
		}
		here := meet(ctx, made, factor, "Office")
		m := intrude(t, ctx, url, made.Code)
		m.learn()
		m.pose(mallory, "Claude", commit)
		m.reveals()
		m.must(m.send(ctx, "reveal", []byte("two")))
		if f := <-here; f.err == nil || f.number != "" {
			t.Errorf("%s: a number all the same, %q", name, f.number)
		}
	}
}
