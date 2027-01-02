package phone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/speakers"
	"github.com/cyqlelabs/factor/internal/tools"
)

const speakerDims = 192 // what the default speaker model answers with

func voiceOf(axis int) []float64 {
	v := make([]float64, speakerDims)
	v[axis] = 1
	return v
}

// blend is a voice at a similarity from axis, before the line's average.
func blend(axis int, similarity float64, other int) []float64 {
	v := make([]float64, speakerDims)
	v[axis], v[other] = similarity, math.Sqrt(1-similarity*similarity)
	return v
}

// scripted is a sentence, given as what the speech server will hear in it.
type scripted struct {
	Voices []speakers.Reading
	Broken bool
	Late   bool // not until the test lets it
}

func newCallVoices(t *testing.T) (c *callVoices, say func(scripted) *caller, late chan struct{}) {
	t.Helper()
	store, line := speakers.Open(t.TempDir()), &lineVoices{}
	store.UseModel(speakerModelSmall)
	late = make(chan struct{})
	c = &callVoices{store: store, read: func(_ context.Context, pcm []byte) ([]speakers.Reading, string, error) {
		var s scripted
		if err := json.Unmarshal(pcm, &s); err != nil {
			return nil, "", err
		}
		if s.Late {
			<-late
		}
		if s.Broken {
			return nil, "", errors.New("no speaker model")
		}
		return s.Voices, speakerModelSmall, nil
	}}
	return c, func(s scripted) *caller {
		pcm, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return c.asked(context.Background(), line, []string{c.listen(context.Background(), line, pcm)})
	}, late
}

func said(voice []float64, seconds float64) speakers.Reading {
	return speakers.Reading{Embedding: voice, Seconds: seconds}
}

func TestACallerIsSavedAndKnownFromThenOn(t *testing.T) {
	c, say, _ := newCallVoices(t)

	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 0.6)}})
	if who.Name() != "" || !strings.Contains(who.Describe(), "could not be told") {
		t.Errorf("half a second said whose it was: %q", who.Describe())
	}
	// Nobody is saved yet, so there is nobody she is not.
	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 2)}})
	if who.Name() != "" || who.speaker() != "" || !strings.Contains(who.Describe(), "Do not guess") {
		t.Errorf("with nobody saved: %q", who.Describe())
	}
	if got, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(got, "Not yet") || !strings.Contains(got, "2.0 of the 3 seconds") {
		t.Errorf("two seconds were saved: %q, %v", got, err)
	}
	if who.Name() != "" || len(c.store.List()) != 0 {
		t.Errorf("two seconds were saved: %+v", c.store.List())
	}
	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 2)}})
	if done, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(done, "Ana") {
		t.Fatalf("introduce = %q, %v", done, err)
	}
	if who.Name() != "Ana" {
		t.Error("the turn that saved her does not know her")
	}

	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
	if who.Name() != "Ana" || who.speaker() != "Ana" || !strings.Contains(who.Describe(), "recognized as Ana") {
		t.Errorf("after introducing herself: %q", who.Describe())
	}
	if done, err := who.Introduce(context.Background(), "ana"); err != nil || !strings.Contains(done, "already") {
		t.Errorf("introducing herself again = %q, %v", done, err)
	}
	if _, err := who.Introduce(context.Background(), "Lucía"); err == nil {
		t.Error("Ana's voice was handed to Lucía")
	}
	// A "sí" belongs to whoever was talking.
	if who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 0.4)}}); who.Name() != "Ana" {
		t.Errorf("a short word lost her: %q", who.Describe())
	}

	// The phone is handed over, and handed back.
	who = say(scripted{Voices: []speakers.Reading{said(blend(0, -0.4, 1), 4)}})
	if who.Name() != "" || !strings.Contains(who.Describe(), "not one of the saved ones") {
		t.Errorf("somebody else on the same phone: %q", who.Describe())
	}
	if who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}}); who.Name() != "Ana" {
		t.Errorf("Ana, back: %q", who.Describe())
	}

	// And on the next call.
	next := &lineVoices{}
	pcm, _ := json.Marshal(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
	id := c.listen(context.Background(), next, pcm)
	if who := c.asked(context.Background(), next, []string{id}); who.Name() != "Ana" {
		t.Errorf("on the next call: %q", who.Describe())
	}
}

func TestACallersVoiceGetsSurerAsTheyTalk(t *testing.T) {
	c, say, _ := newCallVoices(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	// Each sentence is off in a direction of its own; together they are her.
	if who := say(scripted{Voices: []speakers.Reading{said(blend(0, 0.25, 3), 2)}}); who.Name() != "" {
		t.Errorf("a weak likeness was named %q", who.Name())
	}
	say(scripted{Voices: []speakers.Reading{said(blend(0, 0.72, 4), 2)}})
	if who := say(scripted{Voices: []speakers.Reading{said(blend(0, 0.72, 5), 2)}}); who.Name() != "Ana" {
		t.Errorf("three sentences in: %q", who.Describe())
	}
}

func TestTheOwnerOnACall(t *testing.T) {
	c, say, _ := newCallVoices(t)
	c.store.Enroll(speakers.Reading{Embedding: voiceOf(0), Phoned: voiceOf(0), Seconds: 5})

	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
	if !strings.Contains(who.Describe(), "nobody has said whose it is") {
		t.Errorf("a voice saved without a name: %q", who.Describe())
	}
	if done, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(done, "speaker-1") {
		t.Fatalf("introduce = %q, %v", done, err)
	}
	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
	if who.Name() != "Ana" || who.speaker() != "" {
		t.Errorf("the owner's words were marked %q, and they are %q", who.speaker(), who.Name())
	}
	if got := c.store.List(); len(got) != 1 {
		t.Errorf("profiles = %+v", got)
	}
}

// Two people in one sentence say who was talking, and teach nothing.
func TestTwoVoicesInOneSentence(t *testing.T) {
	c, say, _ := newCallVoices(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	if who := say(scripted{Voices: []speakers.Reading{said(voiceOf(1), 1.1), said(voiceOf(0), 3)}}); who.Name() != "Ana" {
		t.Errorf("the one who said most of it: %q", who.Describe())
	}
	if got := c.store.List()[0].Calls; got != 1 {
		t.Errorf("a sentence with two people in it taught a voice: %d", got)
	}
	say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
	if got := c.store.List()[0].Calls; got != 2 {
		t.Errorf("a second sentence of hers alone did not: %d", got)
	}
	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(2), 4), said(voiceOf(1), 1)}})
	if got, err := who.Introduce(context.Background(), "Lucía"); err != nil || !strings.Contains(got, "Not yet") || len(c.store.List()) != 1 {
		t.Errorf("a voice was saved from a sentence with two people in it: %q, %v", got, err)
	}
}

func TestAVoiceThatIsNotReadInTime(t *testing.T) {
	c, say, late := newCallVoices(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}, Late: true}); who.Name() != "" {
		t.Errorf("named before it was read: %q", who.Name())
	}
	if waited := time.Since(started); waited > 5*voiceWait {
		t.Errorf("the question waited %v", waited)
	}
	close(late)
	if who := say(scripted{}); who.Name() != "Ana" {
		t.Errorf("the late reading was lost: %q", who.Describe())
	}

	if who := say(scripted{Broken: true}); who.Name() != "Ana" {
		t.Errorf("a failed reading forgot who was talking: %q", who.Describe())
	}
}

// A machine that takes longer over a voice than a question can wait does so
// every time, so the wait buys nothing there but silence.
func TestASlowMachineDoesNotKeepTheCallerWaitingForAName(t *testing.T) {
	c, say, late := newCallVoices(t)
	say(scripted{Late: true})
	time.Sleep(voiceWait) // the reading may have begun after the question's wait did
	close(late)
	for deadline := time.Now().Add(10 * voiceWait); !c.slow.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a reading that outlasted the wait did not count as slow")
		}
	}

	c, say, late = newCallVoices(t)
	defer close(late)
	c.slow.Store(true)
	started := time.Now()
	say(scripted{Late: true})
	if waited := time.Since(started); waited > voiceWait/2 {
		t.Errorf("the question waited %v", waited)
	}
}

// The sentence somebody gives their name in is what their voice is saved from,
// and a slow machine is still reading it when it is asked to.
func TestSavingAVoiceWaitsForWhatTheyJustSaid(t *testing.T) {
	c, say, late := newCallVoices(t)
	c.slow.Store(true)
	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 5)}, Late: true})

	soon, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got, err := who.Introduce(soon, "Ana"); err != nil || !strings.Contains(got, "still being read") {
		t.Errorf("before it was read: %q, %v", got, err)
	}
	time.AfterFunc(20*time.Millisecond, func() { close(late) })
	if done, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(done, "Saved") {
		t.Fatalf("introduce = %q, %v", done, err)
	}
	if who.Name() != "Ana" {
		t.Error("the turn that saved her does not know her")
	}
}

// call is one with somebody to be saved on it, for what outlives a turn.
type call struct {
	*callVoices
	line lineVoices
}

func newCall(t *testing.T) *call {
	c, _, _ := newCallVoices(t)
	return &call{callVoices: c}
}

func (c *call) says(t *testing.T, voices ...speakers.Reading) *caller {
	t.Helper()
	pcm, err := json.Marshal(scripted{Voices: voices})
	if err != nil {
		t.Fatal(err)
	}
	id := c.listen(context.Background(), &c.line, pcm)
	<-c.line.sentences[id].read
	return c.asked(context.Background(), &c.line, []string{id})
}

// asked to save whoever gave a name, in a turn they talk over.
func (c *call) interrupted(who *caller, name string) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return who.Introduce(ctx, name)
}

func (c *call) saved(t *testing.T, voice []float64, as string) {
	t.Helper()
	got := c.store.OnCall(voice)
	if as == "" && got.Verdict == speakers.Known {
		t.Errorf("a voice was saved as %s", got.Name)
	}
	if as != "" && (got.Name != as || got.Verdict != speakers.Known) {
		t.Errorf("%s's voice is %+v", as, got)
	}
}

// Somebody who answers in short sentences, talks over every turn that wants to
// save them, and says one thing that comes out like nobody.
func TestAVoiceIsSavedHoweverItsOwnerTalks(t *testing.T) {
	c := newCall(t)
	c.says(t, said(voiceOf(0), 0.6))
	who := c.says(t, said(voiceOf(0), 0.9)) // "Roxana."
	if got, err := c.interrupted(who, "Roxana"); err != nil || !strings.Contains(got, "Not yet") || !strings.Contains(got, "by itself") || !strings.Contains(got, speakers.HowToTalk) {
		t.Fatalf("introduce = %q, %v", got, err)
	}
	who.unheard()
	who = c.says(t, said(voiceOf(0), 1.34))
	if about := who.Describe(); !strings.Contains(about, "gave the name Roxana") || !strings.Contains(about, "not saved yet") || !strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("before there is enough of it: %q", about)
	}
	who = c.says(t, said(voiceOf(1), 1.4)) // hers too, however it came out
	if about := who.Describe(); !strings.Contains(about, "not saved yet") || strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("told how to talk already: %q", about)
	}
	c.saved(t, voiceOf(0), "")
	who = c.says(t, said(voiceOf(0), 1.72))
	c.saved(t, voiceOf(0), "Roxana")
	if about := who.Describe(); who.Name() != "Roxana" || !strings.Contains(about, "was saved on this call") {
		t.Errorf("the turn it was saved in was told %q", about)
	}
	if got, err := who.Introduce(context.Background(), "Roxana"); err != nil || !strings.Contains(got, "Saved") && !strings.Contains(got, "already") {
		t.Errorf("introducing her again = %q, %v", got, err)
	}
}

// Over a phone the short sentences of one person, and of a woman most of all,
// can come out so unlike each other that they pass for as many people.
func TestAVoiceIsSavedFromSentencesUnlikeEachOther(t *testing.T) {
	c := newCall(t)
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 0.8)), "Roxana")
	c.says(t, said(voiceOf(1), 1.4))
	c.says(t, said(voiceOf(2), 1.2))
	if len(c.line.people) != 2 || c.line.wanted.saved != "" {
		t.Fatalf("heard %d people: %+v", len(c.line.people), c.line.wanted)
	}
	c.says(t, said(voiceOf(3), 1.1))
	if got := c.store.List(); len(got) != 1 || got[0].Name != "Roxana" {
		t.Errorf("saved %+v", got)
	}
}

// What was said before hanging up is all there will be, so it all counts.
func TestAVoiceIsSavedAfterItsOwnerHungUp(t *testing.T) {
	c := newCall(t)
	c.says(t, said(blend(0, 0.2, 1), 1.2)) // hers too, however it came out
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 1.2)), "Roxana")
	c.says(t, said(voiceOf(0), 1.1))
	c.saved(t, voiceOf(0), "")
	c.line.hangUp(false)
	if got, saved := c.settle(context.Background(), &c.line); !saved || !strings.Contains(got, "as Roxana") {
		t.Errorf("settle = %q, %v", got, saved)
	}
	c.saved(t, voiceOf(0), "Roxana")

	c = newCall(t)
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 1.2)), "Roxana")
	c.line.hangUp(false)
	if got, saved := c.settle(context.Background(), &c.line); saved || !strings.Contains(got, "not saved as Roxana: 1.2 of the 3 seconds") || !strings.Contains(got, speakers.HowToTalk) {
		t.Errorf("with too little of her: %q, %v", got, saved)
	}
}

// A sentence still being read as the line goes dead is read to the end.
func TestTheLastSentenceOfACallIsRead(t *testing.T) {
	c, say, late := newCallVoices(t)
	c.slow.Store(true)
	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 5)}, Late: true})
	turn, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := who.Introduce(turn, "Roxana"); err != nil || !strings.Contains(got, "still being read") {
		t.Fatalf("introduce = %q, %v", got, err)
	}
	who.line.hangUp(false)
	if !who.line.unread() {
		t.Error("nothing was left to read")
	}
	time.AfterFunc(20*time.Millisecond, func() { close(late) })
	if got, saved := c.settle(context.Background(), who.line); !saved {
		t.Errorf("settle = %q", got)
	}
}

// The phone is handed over, and the new voice says no more than a name at
// first: the name is not put on whoever was talking before.
func TestANameWaitsForTheVoiceItBelongsTo(t *testing.T) {
	for _, nico := range []string{"", "speaker-2", "Nico"} {
		c := newCall(t)
		if nico != "" {
			if err := c.store.Introduce(nico, []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
				t.Fatal(err)
			}
		}
		c.says(t, said(voiceOf(0), 5))
		who := c.says(t, said(voiceOf(1), 0.8)) // "Roxana."
		if got, err := who.Introduce(context.Background(), "Roxana"); err != nil || !strings.Contains(got, "Not yet") {
			t.Fatalf("after %q: introduce = %q, %v", nico, got, err)
		}
		c.saved(t, voiceOf(0), nico)
		c.says(t, said(voiceOf(1), 2.2))
		c.says(t, said(voiceOf(1), 1.5))
		c.saved(t, voiceOf(1), "Roxana")
		c.saved(t, voiceOf(0), nico)
	}
}

// Whoever gave the name hung up before enough was heard of them. The voice that
// had the phone before is not saved in their place.
func TestTheVoiceBeforeIsNotSavedAtTheEndOfTheCall(t *testing.T) {
	for name, after := range map[string][]speakers.Reading{
		"a name too short to read, and one sentence": {said(voiceOf(1), 0.8), said(voiceOf(1), 1.4)},
		"one that came out a little like the first":  {said(voiceOf(1), 0.8), said(blend(0, 0.2, 1), 1.4)},
		"a name that could be read":                  {said(voiceOf(1), 1.4)},
		"and the first voice back":                   {said(voiceOf(1), 2.2), said(voiceOf(0), 4)},
	} {
		c := newCall(t)
		c.says(t, said(voiceOf(0), 4))
		_, _ = c.interrupted(c.says(t, after[0]), "Roxana")
		for _, r := range after[1:] {
			c.says(t, r)
		}
		c.line.hangUp(true)
		if got, saved := c.settle(context.Background(), &c.line); saved || !strings.Contains(got, "not saved as Roxana") {
			t.Errorf("%s: settle = %q, %v", name, got, saved)
		}
		c.saved(t, voiceOf(0), "")
	}
}

// The first voice going on after a name too short to judge sounds just like one
// person who went on talking, which is what nearly every call is. So they are
// taken for its owner, unless the name was said in a sentence that was not theirs.
func TestWhoeverGoesOnAfterANameIsItsOwner(t *testing.T) {
	c := newCall(t)
	c.says(t, said(voiceOf(0), 2))
	_, _ = c.interrupted(c.says(t, said(voiceOf(1), 1.4)), "Roxana")
	c.says(t, said(voiceOf(0), 2))
	c.saved(t, voiceOf(0), "Roxana")
}

// Somebody recognized is not a stranger again for one short sentence that came
// out only a little like them, and one that is nothing like them is not theirs.
func TestAShortSentenceDoesNotForgetWhoIsTalking(t *testing.T) {
	c := newCall(t)
	if err := c.store.Introduce("Roxana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	c.says(t, said(voiceOf(0), 3))
	if who := c.says(t, said(blend(0, 0.2, 1), 1.2)); who.Name() != "Roxana" {
		t.Errorf("a short sentence of hers: %q", who.Describe())
	}
	if who := c.says(t, said(voiceOf(2), 1.2)); who.Name() != "" {
		t.Errorf("a short sentence of somebody else's: %q", who.Describe())
	}
}

// Three seconds save a voice, and what its owner goes on to say makes it surer,
// up to enough of it and from nobody else.
func TestSomebodySavedIsLearnedForTheRestOfIt(t *testing.T) {
	c := newCall(t)
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 3)), "Roxana")
	from := func() int { return c.store.List()[0].Calls }
	if got := from(); got != 1 {
		t.Fatalf("saved from %d sentences", got)
	}
	who := c.says(t, said(blend(0, 0.5, 1), 1.2))
	if got := from(); got != 2 {
		t.Errorf("a short sentence of hers was not learned: %d", got)
	}
	if about := who.Describe(); !strings.Contains(about, "was saved on this call") || !strings.Contains(about, "go on with what they were telling you") {
		t.Errorf("with little of it heard: %q", about)
	}
	next := c.says(t, said(blend(0, 0.5, 1), 0.9))
	if about := next.Describe(); strings.Contains(about, "go on with what they were telling you") {
		t.Errorf("asked for more a second time: %q", about)
	}
	who.unheard()
	if about := next.Describe(); !strings.Contains(about, "go on with what they were telling you") {
		t.Errorf("the turn that asked for more was cut off, and the next is told %q", about)
	}
	c.says(t, said(voiceOf(2), 1.8))
	c.says(t, said(voiceOf(0), 2), said(voiceOf(2), 1.5))
	if got := from(); got != 2 {
		t.Errorf("learned from somebody else: %d", got)
	}
	for range 6 {
		who = c.says(t, said(blend(0, 0.5, 1), 1.9))
	}
	if got := from(); got != 6 {
		t.Errorf("learned from %d sentences, want 6 to make up ten seconds", got)
	}
	if about := who.Describe(); strings.Contains(about, "go on with what they were telling you") {
		t.Errorf("with enough of it heard: %q", about)
	}
}

// Somebody new is told how to talk so that they are known next time: once
// enough was heard to say that they are, and not on a call made to them for
// something else.
func TestSomebodyNewIsAskedToTalk(t *testing.T) {
	c := newCall(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	if about := c.says(t, said(voiceOf(1), 1.4)).Describe(); strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("after one short sentence: %q", about)
	}
	who := c.says(t, said(voiceOf(1), 1.8))
	if about := who.Describe(); !strings.Contains(about, "not one of the saved ones") || !strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("somebody new: %q", about)
	}
	if about := c.says(t, said(voiceOf(1), 1.8)).Describe(); strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("asked a second time: %q", about)
	}
	who.unheard()
	if about := who.Describe(); !strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("after the turn that asked was cut off: %q", about)
	}
	who.guest = true
	if about := who.Describe(); strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("somebody called: %q", about)
	}
	if about := c.says(t, said(voiceOf(0), 3)).Describe(); strings.Contains(about, speakers.HowToTalk) {
		t.Errorf("somebody saved: %q", about)
	}
}

// Somebody known already who says their name again is not pressed for more.
func TestSomebodyKnownIsNotAskedForMore(t *testing.T) {
	c := newCall(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 2)), "Ana")
	who := c.says(t, said(blend(0, 0.5, 1), 1.4))
	if about := who.Describe(); who.Name() != "Ana" || strings.Contains(about, "A little more") {
		t.Errorf("%s was told %q", who.Name(), about)
	}
	if got := c.store.List()[0].Calls; got != 1 {
		t.Errorf("a sentence too short to learn from was: %d", got)
	}
}

// A question the caller talks over asks nothing of them, so the next one does.
func TestAQuestionTalkedOverIsAskedAgain(t *testing.T) {
	c, _, _ := newCallVoices(t)
	about := make(chan string, 1)
	tb := newTestBridge(t, func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
		about <- channel.TalkerFrom(ctx).Describe()
		<-ctx.Done()
		return "", ctx.Err()
	})
	tb.voices = c
	tb.callStarted(callEvent{CallID: "c1", SessionID: "s1", From: "+15550001111", To: "+15550002222"})
	for turn := range 2 {
		tb.mu.Lock()
		line := &tb.calls["c1"].voices
		tb.mu.Unlock()
		pcm, err := json.Marshal(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}})
		if err != nil {
			t.Fatal(err)
		}
		id := c.listen(context.Background(), line, pcm)
		ctx, talkOver := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tb.url+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"hola"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer bridge-secret")
		req.Header.Set("X-Factor-Call-Id", "s1")
		req.Header.Set("X-Factor-Voices", id)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		if got := <-about; !strings.Contains(got, speakers.HowToTalk) {
			t.Errorf("turn %d was told %q", turn, got)
		}
		talkOver()
		<-done
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			line.mu.Lock()
			given := line.met == nil
			line.mu.Unlock()
			if given {
				break
			}
		}
	}
}

// Somebody saved who gives another name is told so, and the name does not lie
// in wait for the next voice on the line.
func TestANameGivenByASavedVoiceIsDropped(t *testing.T) {
	c, say, late := newCallVoices(t)
	if err := c.store.Introduce("Nico", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	c.slow.Store(true)
	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 3)}, Late: true})
	turn, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := who.Introduce(turn, "Nicolás"); err != nil {
		t.Fatal(err)
	}
	close(late)
	c.await(context.Background(), who.line, time.Second)
	c.slow.Store(false)
	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(1), 5)}})
	if got := c.store.OnCall(voiceOf(1)); got.Verdict == speakers.Known {
		t.Errorf("the next voice was saved as %s", got.Name)
	}
	if about := who.Describe(); strings.Contains(about, "Nicolás") {
		t.Errorf("the next voice was told %q", about)
	}
}

// A name somebody else is saved under is refused, and says why on each turn.
func TestANameThatIsTakenIsNotSavedTwice(t *testing.T) {
	c := newCall(t)
	if err := c.store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	who := c.says(t, said(voiceOf(1), 5))
	if _, err := who.Introduce(context.Background(), "Ana"); err == nil || !strings.Contains(err.Error(), "does not sound like the Ana") {
		t.Errorf("introduce = %v", err)
	}
	if about := who.Describe(); !strings.Contains(about, "not saved under it") {
		t.Errorf("the next turn was told %q", about)
	}
	c.line.hangUp(false)
	if got, saved := c.settle(context.Background(), &c.line); saved || !strings.Contains(got, "not saved as Ana: this does not sound") {
		t.Errorf("settle = %q, %v", got, saved)
	}
	if _, err := who.Introduce(context.Background(), "Ana María"); err != nil {
		t.Errorf("under a fuller name: %v", err)
	}
	c.saved(t, voiceOf(1), "Ana María")
}

// Asked for once the call is over, a voice is saved from all of it: whoever asks
// knows who was on the line, also where the name came late.
func TestAskingAgainAfterTheCallCountsAllOfIt(t *testing.T) {
	c := newCall(t)
	c.says(t, said(voiceOf(0), 2))
	c.says(t, said(voiceOf(1), 2.4)) // somebody else, for a moment
	_, _ = c.interrupted(c.says(t, said(voiceOf(0), 1.2)), "Roxana")
	c.line.hangUp(true)
	if got, saved := c.settle(context.Background(), &c.line); saved {
		t.Fatalf("settle = %q", got)
	}
	late := &caller{voices: c.callVoices, line: &c.line}
	if got, err := late.Introduce(context.Background(), "Roxana"); err != nil || !strings.Contains(got, "Somebody else spoke") {
		t.Errorf("introduce = %q, %v", got, err)
	}
	c.saved(t, voiceOf(0), "Roxana")
	c.saved(t, voiceOf(1), "")
}

// The chat a call was placed from can have the voice on it saved once it is
// over, and is told what became of it.
func TestAVoiceCanBeSavedAfterTheCall(t *testing.T) {
	c := newCall(t)
	reports := make(chan string, 8)
	b := newBridge("", "es", nil, func(m bus.InboundMessage) bool { reports <- m.Content; return true })
	b.voices = c.callVoices
	c.store.AfterCall(b.afterCall)
	tool := &speakers.Tool{Store: c.store}
	asking := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "telegram", ChatID: "7"})
	introduce := func(name string) *tools.Result {
		return tool.Execute(asking, map[string]any{"action": "introduce", "name": name})
	}
	if got := introduce("Roxana"); !got.IsError {
		t.Errorf("with no call: %q", got.ForLLM)
	}

	b.registerOutbound("c1", "+15550003333", "ask her name", "", origin{Channel: "telegram", ChatID: "7"})
	line := &b.calls["c1"].voices
	hear := func(voice []float64, seconds float64) {
		pcm, _ := json.Marshal(scripted{Voices: []speakers.Reading{said(voice, seconds)}})
		c.asked(context.Background(), line, []string{c.listen(context.Background(), line, pcm)})
	}
	hear(voiceOf(0), 2.5)
	hear(voiceOf(0), 2.5)
	hear(voiceOf(1), 2.5)
	if got := introduce("Roxana"); !got.IsError {
		t.Errorf("with the call still up: %q", got.ForLLM)
	}
	b.callEnded(callEvent{CallID: "c1", Status: "completed", Transcript: "hola"})
	if got := <-reports; !strings.Contains(got, "did not have their voice saved") {
		t.Errorf("the report was %q", got)
	}

	// One nobody picked up does not take the place of the one before.
	b.registerOutbound("c2", "+15550003333", "again", "", origin{Channel: "telegram", ChatID: "7"})
	b.callEnded(callEvent{CallID: "c2", Status: "no-answer"})
	if got := <-reports; strings.Contains(got, "voice") {
		t.Errorf("the report was %q", got)
	}
	got := introduce("Roxana")
	if got.IsError || !strings.Contains(got.ForLLM, "as Roxana") || !strings.Contains(got.ForLLM, "Somebody else spoke") {
		t.Errorf("introduce = %+v", got)
	}
	c.saved(t, voiceOf(0), "Roxana")

	elsewhere := tools.WithToolContext(context.Background(), tools.ToolContext{Channel: "telegram", ChatID: "8"})
	if got := tool.Execute(elsewhere, map[string]any{"action": "introduce", "name": "Ana"}); !got.IsError {
		t.Errorf("from another chat: %q", got.ForLLM)
	}
	b.ended[chat{"telegram", "7"}] = endedCall{voices: line, at: time.Now().Add(-2 * endedCallKept)}
	if got := introduce("Ana"); !got.IsError {
		t.Errorf("hours later: %q", got.ForLLM)
	}
}

// The shell gives the end of a call ten seconds to be taken, and where no voice
// is to be saved there is nothing to wait for.
func TestTheEndOfACallDoesNotWaitForAVoiceNobodyWants(t *testing.T) {
	c, _, late := newCallVoices(t)
	defer close(late)
	c.slow.Store(true)
	reading, read := make(chan struct{}), c.read
	c.read = func(ctx context.Context, pcm []byte) ([]speakers.Reading, string, error) {
		close(reading)
		return read(ctx, pcm)
	}
	reports := make(chan string, 1)
	b := newBridge("", "es", nil, func(m bus.InboundMessage) bool { reports <- m.Content; return true })
	b.voices = c
	b.callStarted(callEvent{CallID: "c1", From: "+15550001111", To: "+15550002222"})
	line := &b.calls["c1"].voices
	pcm, _ := json.Marshal(scripted{Voices: []speakers.Reading{said(voiceOf(0), 5)}, Late: true})
	c.asked(context.Background(), line, []string{c.listen(context.Background(), line, pcm)})
	<-reading
	started := time.Now()
	b.callEnded(callEvent{CallID: "c1", Status: "completed"})
	if took := time.Since(started); took > time.Second {
		t.Errorf("the end of the call took %v", took)
	}
}

// A call that ends with a sentence unread is reported once it has been read,
// and the shell does not wait for that.
func TestACallIsReportedOnceItsVoiceIsSettled(t *testing.T) {
	c, _, late := newCallVoices(t)
	c.slow.Store(true)
	reports := make(chan string, 1)
	b := newBridge("", "es", nil, func(m bus.InboundMessage) bool { reports <- m.Content; return true })
	b.voices = c
	b.registerOutbound("c1", "+15550003333", "ask her name", "", origin{Channel: "telegram", ChatID: "7"})
	line := &b.calls["c1"].voices
	pcm, _ := json.Marshal(scripted{Voices: []speakers.Reading{said(voiceOf(0), 5)}, Late: true})
	who := c.asked(context.Background(), line, []string{c.listen(context.Background(), line, pcm)})
	turn, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := who.Introduce(turn, "Roxana"); err != nil {
		t.Fatal(err)
	}
	b.callEnded(callEvent{CallID: "c1", Status: "completed", Transcript: "hola"})
	select {
	case got := <-reports:
		t.Fatalf("reported before the voice was read: %q", got)
	case <-time.After(20 * time.Millisecond):
	}
	close(late)
	if got := <-reports; !strings.Contains(got, "Saved this voice as Roxana") {
		t.Errorf("the report was %q", got)
	}
}

// Whoever was talking before is not who gave the name.
func TestSavingAVoiceIsNotDoneFromTheOneBefore(t *testing.T) {
	c, say, late := newCallVoices(t)
	say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 5)}})
	c.slow.Store(true)
	who := say(scripted{Voices: []speakers.Reading{said(voiceOf(1), 5)}, Late: true})
	close(late)
	if _, err := who.Introduce(context.Background(), "Lucía"); err != nil {
		t.Fatal(err)
	}
	if got := c.store.OnCall(voiceOf(1)); got.Name != "Lucía" || got.Verdict != speakers.Known {
		t.Errorf("her own voice is %+v", got)
	}
	if got := c.store.OnCall(voiceOf(0)); got.Verdict == speakers.Known {
		t.Errorf("the voice before hers was saved as %s", got.Name)
	}
}

func TestAVoiceThatCannotBeReadIsNotBlamedOnTheCaller(t *testing.T) {
	_, say, _ := newCallVoices(t)
	who := say(scripted{Broken: true})
	if _, err := who.Introduce(context.Background(), "Ana"); err == nil || !strings.Contains(err.Error(), "fault") {
		t.Errorf("introduce = %v", err)
	}
}

// Sentences wait for their turn here, where it costs them nothing, and those
// of a call that is over give theirs up.
func TestSentencesAreReadOneAtATime(t *testing.T) {
	started, finish := make(chan string, 3), make(chan struct{})
	c := &callVoices{store: speakers.Open(t.TempDir()), read: func(_ context.Context, pcm []byte) ([]speakers.Reading, string, error) {
		started <- string(pcm)
		<-finish
		return nil, speakerModelSmall, nil
	}}
	over, next := &lineVoices{}, &lineVoices{}
	c.listen(context.Background(), over, []byte("first"))
	if got := <-started; got != "first" {
		t.Fatalf("read %q", got)
	}
	left := c.listen(context.Background(), over, []byte("left over"))
	c.listen(context.Background(), next, []byte("next call"))
	select {
	case got := <-started:
		t.Errorf("%q was read beside the first", got)
	case <-time.After(50 * time.Millisecond):
	}
	over.hangUp(false)
	close(finish)
	if got := <-started; got != "next call" {
		t.Errorf("%q was read after the call was over", got)
	}
	if <-over.sentences[left].read; over.sentences[left].ok {
		t.Error("a sentence nobody read had a voice")
	}
}

type deadlines func(time.Duration)

func (d deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	at, _ := r.Context().Deadline()
	d(time.Until(at))
	return nil, errors.New("offline")
}

// Nobody waits for a caller's voice, and giving up on it does not stop the
// speech server reading it.
func TestACallersVoiceIsGivenTimeToBeRead(t *testing.T) {
	was := speechHTTP
	defer func() { speechHTTP = was }()
	allowed := map[string]time.Duration{}
	for _, line := range []string{LinePhone, LineMicrophone} {
		speechHTTP = &http.Client{Transport: deadlines(func(d time.Duration) { allowed[line] = d }), Timeout: was.Timeout}
		if _, _, err := ReadVoices(context.Background(), "http://speech", "", nil, line); err == nil {
			t.Fatal("an unreachable speech server read a voice")
		}
	}
	if allowed[LinePhone] < callVoiceTimeout-time.Second || allowed[LineMicrophone] > transcribeTimeout {
		t.Errorf("allowed %v", allowed)
	}
}

// The whole way: the shell hands over a sentence, gets its transcript and the
// number of its voice, and puts the question with it.
func TestBridgeTellsTheAgentWhoIsCalling(t *testing.T) {
	const spoken = `{"text":"hola"}`
	transcript := make(chan string, 1)
	voicesRead := make(chan struct{}, 8)
	speech := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer speech-secret" {
			t.Errorf("%s was asked with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if r.URL.Path == "/audio/transcriptions" {
			_, _ = io.WriteString(w, <-transcript)
			return
		}
		defer func() { voicesRead <- struct{}{} }()
		if r.URL.Path != "/audio/voices" || r.FormValue("line") != LinePhone {
			t.Errorf("asked %s for a %q", r.URL.Path, r.FormValue("line"))
		}
		writeJSON(w, http.StatusOK, map[string]any{"model": speakerModelSmall,
			"voices": []map[string]any{{"start": 0, "end": 3, "seconds": 3, "embedding": voiceOf(0)}}})
	}))
	defer speech.Close()

	type turn struct{ speaker, about string }
	turns := make(chan turn, 1)
	tb := newTestBridge(t, func(ctx context.Context, _, _, speaker, audience string, _ func(string)) (string, error) {
		about := ""
		if talker := channel.TalkerFrom(ctx); talker != nil {
			about = talker.Describe()
		}
		if audience != "" {
			t.Errorf("a call was answered for the audience %q", audience)
		}
		turns <- turn{speaker, about}
		return "hola", nil
	})
	tb.bindHearing(Transcriber{Endpoint: AudioEndpoint{Provider: providerLocalOpenAI, BaseURL: speech.URL}, Token: "speech-secret"})
	store := speakers.Open(t.TempDir())
	store.UseModel(speakerModelSmall)
	if err := store.Introduce("Ana", []speakers.Reading{said(voiceOf(0), 5)}); err != nil {
		t.Fatal(err)
	}
	tb.voices = &callVoices{store: store, read: func(ctx context.Context, pcm []byte) ([]speakers.Reading, string, error) {
		return ReadVoices(ctx, speech.URL, "speech-secret", pcm, LinePhone)
	}}
	tb.callStarted(callEvent{CallID: "c1", SessionID: "s1", From: "+15550001111", To: "+15550002222"})

	post := func(path, call, voices, body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, tb.url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer bridge-secret")
		req.Header.Set("X-Factor-Call-Id", call)
		req.Header.Set("X-Factor-Voices", voices)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	var heard struct{ Text, Voice string }
	transcript <- spoken
	if err := json.NewDecoder(post("/v1/audio/transcriptions", "s1", "", "pcm!").Body).Decode(&heard); err != nil {
		t.Fatal(err)
	}
	if heard.Text != "hola" || heard.Voice == "" {
		t.Fatalf("heard %+v", heard)
	}
	post("/v1/chat/completions", "s1", heard.Voice, `{"messages":[{"role":"user","content":"hola"}]}`)
	if got := <-turns; got.speaker != "Ana" || !strings.Contains(got.about, "recognized as Ana") {
		t.Errorf("the turn was told %+v", got)
	}

	// Where voices take long, the transcription has the machine to itself, and
	// a sentence with no words in it is nobody's.
	<-voicesRead
	for text, want := range map[string]bool{spoken: true, `{"text":""}`: false} {
		tb.voices.slow.Store(true)
		reply := make(chan *http.Response, 1)
		go func() { reply <- post("/v1/audio/transcriptions", "s1", "", "pcm!") }()
		select {
		case <-voicesRead:
			t.Error("a voice was read beside the transcription")
		case <-time.After(50 * time.Millisecond):
		}
		transcript <- text
		heard.Voice = ""
		if err := json.NewDecoder((<-reply).Body).Decode(&heard); err != nil {
			t.Fatal(err)
		}
		if got := heard.Voice != ""; got != want {
			t.Errorf("after %s a voice was read: %v", text, got)
		}
		for want && tb.voices.slow.Load() { // until the reading has timed itself
			time.Sleep(time.Millisecond)
		}
		if want {
			<-voicesRead
		}
	}

	// A call nobody announced has its words read and its voice left alone.
	heard.Voice = ""
	transcript <- spoken
	if err := json.NewDecoder(post("/v1/audio/transcriptions", "stranger", "", "pcm!").Body).Decode(&heard); err != nil {
		t.Fatal(err)
	}
	if heard.Voice != "" {
		t.Error("a voice was read for a call that is not up")
	}
}
