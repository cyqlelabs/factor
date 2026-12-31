package speakers

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
)

// Recognizing a voice on a call. A phone line cuts everything above 4 kHz and
// codes the rest, which moves every voice the same way: one person at the
// microphone and on the phone can be further apart than two people on the
// phone. Two things bring them back together. The microphone's audio is also
// read through the phone's filter as it teaches a profile (Print, Phoned), and
// the average voice of a line is subtracted before two voices are compared, so
// what is left is the person.
//
// The averages come from 40 speakers of OpenSLR's Argentinian Spanish set
// (SLR61, CC BY-SA 4.0), their sentences put through a simulated call: the
// phone's band, a random noise and one of its codecs. The numbers below were
// checked on half of those people with averages from the other half, in
// households of four of one sex and sentences of two and a half seconds. In
// percent, named after so many sentences of a call, with the largest model,
// the middle one and the smallest:
//
//	                          1           2             4
//	saved at the mic     100/99/92   100/100/100   100/100/100
//	saved on a call       99/96/86   100/99/97     100/100/98
//	somebody not saved     1/1/1       1/1/2         2/1/2
//	by another's name          0             0             0
//
// Without the averages, and with as many strangers named, the smallest model
// misses seven more first sentences in a hundred.

//go:embed averages.json
var averagesJSON []byte

// lines is the average voice of each kind of line, as one model hears it.
type lines struct {
	Phoned []float64 `json:"phoned"`
	Called []float64 `json:"called"`
}

var averages = func() (a map[string]lines) {
	if err := json.Unmarshal(averagesJSON, &a); err != nil {
		panic(err)
	}
	return a
}()

const (
	// callBar is the similarity a voice needs to be named. It is set for the
	// first two sentences together: a caller left unnamed for one is asked who
	// they are, and one given somebody else's name is not.
	callBar = 0.50
	// strangerBar is where a voice stops resembling anybody saved. Between the
	// two it could be either, and nobody is named.
	strangerBar = 0.25
	// SameCaller is how alike two sentences of one call are when one person
	// said both. Short ones often fall under it, and few under OtherCaller,
	// where nine in ten sentences of somebody else are.
	SameCaller  = 0.42
	OtherCaller = 0.25
	// callMargin is how far ahead of the next profile the winner has to be.
	callMargin = 0.08
	// callLearnBar is for a voice to teach the profile it matched. It is
	// higher because a mistake here is not over when the call is.
	callLearnBar = 0.55
	// claimBar is the similarity a voice needs to be saved as somebody who
	// already is. Their own voice always cleared it, and nobody should
	// become the owner by giving the owner's name.
	claimBar = 0.35

	// MinSeconds of speech say whose they are, and learnSeconds can teach it.
	MinSeconds   = 1.0
	learnSeconds = 2.0
	// IntroduceSeconds is how much of a voice it takes to save it. From 2.5 s,
	// one sentence in ten was later missed.
	IntroduceSeconds = 3.0
)

// HowToTalk is what to ask of somebody whose voice is being learned, for the
// model to put in the words of the conversation. What counts is how much of it
// is heard, in one breath or in many: on a call, with the smallest model, women
// saved from eight seconds were known by two sentences of the next call 88
// times in 100, and from three seconds 68. A noisy line took 14 off that. And a
// question that can be answered with a "yes" is.
const HowToTalk = "to go somewhere quiet, with nobody else talking, and " + Something

// Something is the part of it for somebody at the microphone, who has to stay
// there.
const Something = "tell you something easy in two or three sentences, such as what they did today"

// Verdict is how a voice on a call compares with the saved ones.
type Verdict string

const (
	Known    Verdict = "known"
	Unsure   Verdict = "unsure"
	Stranger Verdict = "stranger"
)

// Caller is whose voice a call carried. Name is the closest profile, which is
// who it is only when the verdict is Known.
type Caller struct {
	Verdict    Verdict
	Name       string
	Primary    bool
	Similarity float64
	RunnerUp   float64
}

// CallsReadBy reports whether calls can be recognized from this model's
// vectors: it needs the averages, and the saved voices have to be its own. The
// microphone decides whose they are, where there is one.
func (s *Store) CallsReadBy(model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := averages[model]; !ok || (s.model != model && s.byMicrophone) {
		return false
	}
	s.use(model)
	return true
}

// OnCall says whose voice a call carried.
func (s *Store) OnCall(embedding []float64) Caller {
	s.mu.Lock()
	defer s.mu.Unlock()
	average := averages[s.model]
	voice := without(embedding, average.Called)
	return s.judge(func(p *Profile) (float64, bool) { return p.onCall(voice, average) })
}

// Introduced looks a microphone reading up among the people who have only ever
// been introduced on a call, and so have no voice there to match.
func (s *Store) Introduced(r Reading) Caller {
	s.mu.Lock()
	defer s.mu.Unlock()
	average := averages[s.model]
	voice := without(r.Phoned, average.Phoned)
	return s.judge(func(p *Profile) (float64, bool) {
		if len(p.Embedding) > 0 || len(voice) == 0 {
			return 0, false
		}
		return p.onCall(voice, average)
	})
}

func (s *Store) judge(score func(*Profile) (float64, bool)) Caller {
	c := Caller{Verdict: Stranger, Similarity: -1, RunnerUp: -1}
	for _, p := range s.profiles {
		sim, ok := score(p)
		switch {
		case !ok:
		case sim > c.Similarity:
			c.Name, c.Primary, c.Similarity, c.RunnerUp = p.Name, p.Primary, sim, c.Similarity
		case sim > c.RunnerUp:
			c.RunnerUp = sim
		}
	}
	switch {
	case c.Similarity >= callBar && c.Similarity-c.RunnerUp >= callMargin:
		c.Verdict = Known
	case c.Similarity >= strangerBar:
		c.Verdict = Unsure
	}
	return c
}

// onCall is how close a voice is to this profile as a phone would carry it.
func (p *Profile) onCall(voice []float64, average lines) (float64, bool) {
	best, ok := -1.0, false
	for _, print := range []struct {
		*Print
		average []float64
	}{{p.Called, average.Called}, {p.Phoned, average.Phoned}} {
		if print.Print != nil {
			best, ok = max(best, Cosine(voice, without(print.Embedding, print.average))), true
		}
	}
	return best, ok
}

// Alike is how close two readings from calls are to one another.
func (s *Store) Alike(a, b []float64) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	average := averages[s.model].Called
	return Cosine(without(a, average), without(b, average))
}

// Heard folds what a call carried into the profile it was recognized as.
func (s *Store) Heard(c Caller, r Reading) {
	if c.Verdict == Known && c.Similarity >= callLearnBar && r.Seconds >= learnSeconds {
		s.Teach(c.Name, r)
	}
}

// Teach adds to how somebody sounds on calls, where the call itself says that
// it was them.
func (s *Store) Teach(name string, r Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.named(name); p != nil {
		p.Called = p.Called.with(r.Embedding)
		s.saveLocked()
	}
}

// Introduce saves a voice heard on a call under the name its owner gave: a new
// profile, or how somebody known at the microphone sounds on the phone.
func (s *Store) Introduce(name string, readings []Reading) error {
	name, err := UsableName(name)
	if err != nil {
		return err
	}
	var seconds float64
	for _, r := range readings {
		seconds += r.Seconds
	}
	if seconds < IntroduceSeconds {
		return fmt.Errorf("only %.1f of the %.0f seconds of this voice it takes to save it have been heard",
			math.Floor(seconds*10)/10, IntroduceSeconds)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.named(name)
	if p == nil {
		p = &Profile{Name: name}
		s.profiles = append(s.profiles, p)
	} else if !p.soundsLike(&Print{Embedding: Mean(readings)}, averages[s.model]) {
		return notThem(p.Name)
	}
	for _, r := range readings {
		p.Called = p.Called.with(r.Embedding)
	}
	s.saveLocked()
	slog.Info("a voice was introduced on a call", "speaker", p.Name, "seconds", int(seconds))
	return nil
}

// soundsLike reports whether a voice off a call may be this person's, for one
// that claims to be. With nothing to compare, the claim stands.
func (p *Profile) soundsLike(called *Print, average lines) bool {
	if called == nil {
		return true
	}
	sim, heard := p.onCall(without(called.Embedding, average.Called), average)
	return !heard || sim >= claimBar
}

func notThem(name string) error {
	return fmt.Errorf("this does not sound like the %s already saved: ask whether they are somebody else "+
		"with the same name, and save them under a fuller one", name)
}

// Mean is one voice over several readings, each counting for its length.
func Mean(readings []Reading) []float64 {
	var sum []float64
	for _, r := range readings {
		v := unit(r.Embedding)
		if sum == nil {
			sum = make([]float64, len(v))
		}
		for i := range min(len(v), len(sum)) {
			sum[i] += v[i] * r.Seconds
		}
	}
	return unit(sum)
}

// without is a voice with the average of its line taken out.
func without(embedding, average []float64) []float64 {
	if len(embedding) != len(average) {
		return nil
	}
	out := unit(embedding)
	for i := range out {
		out[i] -= average[i]
	}
	return out
}

// Named reports whether a profile is a person's, as against the "speaker-3" it
// was enrolled as.
func Named(name string) bool {
	number, enrolled := strings.CutPrefix(name, "speaker-")
	return !enrolled || slices.ContainsFunc([]rune(number), func(r rune) bool { return r < '0' || r > '9' })
}
