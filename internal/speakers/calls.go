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
// The averages, and the numbers below, come from 44 speakers of OpenSLR's
// Argentinian Spanish set (SLR61, CC BY-SA 4.0), in households of four people
// of one sex, played through the phone channel's own code in sentences of two
// and a half seconds, each over a random noise and codec. Named, after so many
// sentences of a call:
//
//	                          1      2      4
//	saved at the mic         66%    84%    95%
//	saved on a call          66%    87%    89%
//	somebody not saved        2%     3%     5%
//	by somebody else's name   2%     0%     0%
//
// Compared plainly, without the filter or the averages, one sentence in eleven
// landed on the wrong side of the best bar there was.

//go:embed averages.json
var averagesJSON []byte

var averages = func() (a struct {
	Model  string    `json:"model"`
	Mic    []float64 `json:"mic"`
	Phoned []float64 `json:"phoned"`
	Called []float64 `json:"called"`
}) {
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
	// said both.
	SameCaller = 0.42
	// callMargin is how far ahead of the next profile the winner has to be.
	callMargin = 0.08
	// callLearnBar is for a voice to teach the profile it matched. It is
	// higher because a mistake here is not over when the call is.
	callLearnBar = 0.55
	// unfiltered is how much lower a profile scores that has only been heard
	// at the microphone since before it was also read as a phone would.
	unfiltered = 0.07

	// claimBar is the similarity a voice needs to be saved as somebody who
	// already is. Their own voice clears it 99 times in 100, and nobody should
	// become the owner by giving the owner's name.
	claimBar = 0.35

	// MinSeconds of speech say whose they are, and learnSeconds can teach it.
	MinSeconds   = 1.0
	learnSeconds = 2.0
	// IntroduceSeconds is how much of a voice it takes to save it. From 2.5 s,
	// one sentence in ten was later missed.
	IntroduceSeconds = 3.0
)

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
// vectors: the averages belong to one model, and a store keeps one model's
// voices.
func (s *Store) CallsReadBy(model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if model != averages.Model || (s.model != model && len(s.profiles) > 0) {
		return false
	}
	s.model = model
	return true
}

// OnCall says whose voice a call carried.
func (s *Store) OnCall(embedding []float64) Caller {
	voice := without(embedding, averages.Called)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.judge(func(p *Profile) (float64, bool) { return p.onCall(voice) })
}

// Introduced looks a microphone reading up among the people who have only ever
// been introduced on a call, and so have no voice there to match.
func (s *Store) Introduced(r Reading) Caller {
	voice := without(r.Phoned, averages.Phoned)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.judge(func(p *Profile) (float64, bool) {
		if len(p.Embedding) > 0 || len(voice) == 0 {
			return 0, false
		}
		return p.onCall(voice)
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
func (p *Profile) onCall(voice []float64) (float64, bool) {
	best, ok := -1.0, false
	for _, print := range []struct {
		*Print
		average []float64
	}{{p.Called, averages.Called}, {p.Phoned, averages.Phoned}} {
		if print.Print != nil {
			best, ok = max(best, cosine(voice, without(print.Embedding, print.average))), true
		}
	}
	if !ok && len(p.Embedding) > 0 {
		return cosine(voice, without(p.Embedding, averages.Mic)) + unfiltered, true
	}
	return best, ok
}

// Alike is how close two readings from calls are to one another.
func Alike(a, b []float64) float64 {
	return cosine(without(a, averages.Called), without(b, averages.Called))
}

// Heard folds what a call carried into the profile it was recognized as.
func (s *Store) Heard(c Caller, r Reading) {
	if c.Verdict != Known || c.Similarity < callLearnBar || r.Seconds < learnSeconds {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.find(c.Name)
	if p == nil {
		return
	}
	p.Called = p.Called.with(r.Embedding)
	s.saveLocked()
}

// Introduce saves a voice heard on a call under the name its owner gave: a new
// profile, or how somebody known at the microphone sounds on the phone.
func (s *Store) Introduce(name string, readings []Reading) error {
	name, err := usableName(name)
	if err != nil {
		return err
	}
	var seconds float64
	for _, r := range readings {
		seconds += r.Seconds
	}
	if seconds < IntroduceSeconds {
		return fmt.Errorf("only %.0f of the %.0f seconds of this voice it takes to save it have been heard; "+
			"have them say a little more, then introduce them again", math.Floor(seconds), IntroduceSeconds)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.named(name)
	if p == nil {
		p = &Profile{Name: name}
		s.profiles = append(s.profiles, p)
	} else if !p.soundsLike(&Print{Embedding: Mean(readings)}) {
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
func (p *Profile) soundsLike(called *Print) bool {
	if called == nil {
		return true
	}
	sim, heard := p.onCall(without(called.Embedding, averages.Called))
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
