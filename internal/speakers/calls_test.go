package speakers

import (
	"math"
	"strings"
	"testing"
)

// The people in these tests are directions in the model's space, and a line
// moves them all by its own average, which is what a real one does. "mix" puts
// a voice at a known similarity from its owner.

const model = "redimnet2-b3"

var line = averages[model]

// reader is an empty store of a machine that reads voices with that model.
func reader(home string) *Store {
	s := load(home)
	s.UseModel(model)
	return s
}

func person(axis int) []float64 {
	v := make([]float64, len(line.Called))
	v[axis] = 1
	return v
}

func mix(axis int, similarity float64, other int) []float64 {
	v := make([]float64, len(line.Called))
	v[axis], v[other] = similarity, math.Sqrt(1-similarity*similarity)
	return v
}

// over is the unit vector that is voice once the line's average is taken out.
func over(line, voice []float64) []float64 {
	var vv, vl, ll float64
	for i := range voice {
		vv, vl, ll = vv+voice[i]*voice[i], vl+voice[i]*line[i], ll+line[i]*line[i]
	}
	scale := (-vl + math.Sqrt(vl*vl-vv*(ll-1))) / vv
	out := make([]float64, len(voice))
	for i := range voice {
		out[i] = scale*voice[i] + line[i]
	}
	return out
}

func called(voice []float64) []float64 { return over(line.Called, voice) }

func atMic(voice []float64) Reading {
	return Reading{Embedding: voice, Phoned: over(line.Phoned, voice), Seconds: 4}
}

func onCall(voice []float64, seconds float64) Reading {
	return Reading{Embedding: called(voice), Seconds: seconds}
}

func TestSomebodySavedAtTheMicrophoneIsKnownOnACall(t *testing.T) {
	s := reader(t.TempDir())
	owner := s.Enroll(atMic(person(0)))
	other := s.Enroll(atMic(person(1)))

	for _, tc := range []struct {
		what    string
		voice   []float64
		verdict Verdict
		name    string
	}{
		{"the owner", mix(0, 0.60, 5), Known, owner},
		{"the other", mix(1, 0.55, 5), Known, other},
		{"a weak likeness", mix(0, 0.36, 5), Unsure, owner},
		{"nobody saved", mix(0, 0.10, 5), Stranger, owner},
		{"between the two", mix(0, math.Sqrt(0.5), 1), Unsure, ""},
	} {
		got := s.OnCall(called(tc.voice))
		if got.Verdict != tc.verdict || (tc.name != "" && got.Name != tc.name) {
			t.Errorf("%s = %+v, want %s %s", tc.what, got, tc.verdict, tc.name)
		}
	}
	if got := s.OnCall(called(person(0))); !got.Primary {
		t.Error("the owner was not known for the owner")
	}
	// The averages of the lines are what carries this: read plainly, the same
	// voices are further apart than the bar.
	if plain := Cosine(called(mix(0, 0.60, 5)), s.profiles[1].Embedding); plain < 0.1 {
		t.Skipf("the lines have nothing in common here (%.2f), so the test proves less than it says", plain)
	}
}

func TestIntroducingSomebodyOnACall(t *testing.T) {
	home := t.TempDir()
	s := reader(home)
	s.Enroll(atMic(person(0)))
	if err := s.Rename("speaker-1", "Ana"); err != nil {
		t.Fatal(err)
	}

	if err := s.Introduce("Lucía", []Reading{onCall(person(1), 1.5)}); err == nil || !strings.Contains(err.Error(), "only 1.5 of the 3 seconds") {
		t.Errorf("a voice was saved from a second and a half: %v", err)
	}
	if err := s.Introduce("  ", []Reading{onCall(person(1), 5)}); err == nil {
		t.Error("a voice was saved without a name")
	}
	if err := s.Introduce("Lucía", []Reading{onCall(person(1), 1.6), onCall(person(1), 1.6)}); err != nil {
		t.Fatal(err)
	}
	if got := s.OnCall(called(mix(1, 0.6, 5))); got.Verdict != Known || got.Name != "Lucía" || got.Primary {
		t.Errorf("after introducing herself = %+v", got)
	}
	// She is known when she sits down at the microphone, and only there does
	// she get a voice of the microphone's.
	reading := atMic(person(1))
	if m := s.Match(reading.Embedding); m.Name == "Lucía" {
		t.Errorf("a voice from a call was compared as if from the microphone: %+v", m)
	}
	if got := s.Introduced(reading); got.Verdict != Known || got.Name != "Lucía" {
		t.Errorf("at the microphone = %+v", got)
	}
	s.Learn("Lucía", reading)
	if m := s.Match(reading.Embedding); m.Name != "Lucía" || m.Best < 0.99 {
		t.Errorf("after speaking at the microphone = %+v", m)
	}
	if got := s.Introduced(reading); got.Verdict == Known {
		t.Error("somebody the microphone knows was still looked up from their calls")
	}

	// Saying the owner's name does not make anybody the owner.
	if err := s.Introduce("ana", []Reading{onCall(person(3), 6)}); err == nil {
		t.Error("a stranger was saved as somebody who already is")
	}
	if err := s.Introduce("Ana", []Reading{onCall(mix(0, 0.5, 6), 6)}); err != nil {
		t.Errorf("the owner's own voice was refused: %v", err)
	}
	if got := load(home).OnCall(called(mix(1, 0.6, 5))); got.Name != "Lucía" {
		t.Errorf("after a restart = %+v", got)
	}
}

// Nothing learned on one line touches how a voice sounds on the other.
func TestACallTeachesOnlyTheVoiceOnCalls(t *testing.T) {
	s := reader(t.TempDir())
	name := s.Enroll(atMic(person(0)))
	mic, phoned := s.profiles[0].Embedding, s.profiles[0].Phoned

	hear := func(similarity, seconds float64) int {
		r := onCall(mix(0, similarity, 5), seconds)
		s.Heard(s.OnCall(r.Embedding), r)
		return s.List()[0].Calls
	}
	if got := hear(0.9, 1.2); got != 0 {
		t.Errorf("a second of speech taught it: %d", got)
	}
	if got := hear(0.3, 5); got != 0 {
		t.Errorf("a voice that was not recognized taught it: %d", got)
	}
	if got := hear(0.9, 3); got != 1 {
		t.Errorf("her own voice did not teach it: %d", got)
	}
	s.Heard(Caller{Verdict: Known, Name: name, Similarity: callLearnBar - 0.01}, onCall(person(0), 5))
	if got := s.List()[0].Calls; got != 1 {
		t.Errorf("a borderline voice taught it: %d", got)
	}
	s.Heard(Caller{Verdict: Known, Name: "gone", Similarity: 1}, onCall(person(0), 5))
	if &s.profiles[0].Embedding[0] != &mic[0] || s.profiles[0].Phoned != phoned {
		t.Error("a call changed the microphone's voice")
	}
}

// Enrolled at the microphone before anybody asked, and introduced on a call
// since: once named, the two are one person.
func TestNamingJoinsTheTwoHalvesOfOnePerson(t *testing.T) {
	s := reader(t.TempDir())
	if err := s.Introduce("Ana", []Reading{onCall(person(0), 5)}); err != nil {
		t.Fatal(err)
	}
	stranger := s.Enroll(atMic(person(9)))
	if err := s.Rename(stranger, "Ana"); err == nil {
		t.Error("a voice that is not Ana's was joined to hers")
	}
	if err := s.Forget(stranger); err != nil {
		t.Fatal(err)
	}
	from := s.Enroll(atMic(mix(0, 0.4, 7)))
	var told []string
	s.OnRename(func(from, to string) { told = append(told, from+">"+to) })
	if err := s.Rename(from, "Ana"); err != nil {
		t.Fatal(err)
	}
	got := s.List()
	if len(got) != 1 || got[0].Name != "Ana" || !got[0].Primary || got[0].Calls != 1 || got[0].Utterances != 1 {
		t.Errorf("joined = %+v", got)
	}
	if len(told) != 1 || told[0] != from+">Ana" {
		t.Errorf("told of %v", told)
	}
	// Two people the microphone tells apart are never joined.
	third := s.Enroll(atMic(person(4)))
	if err := s.Rename(third, "Ana"); err == nil {
		t.Error("two voices were given one name")
	}
}

// The microphone's model is the one everybody is saved with, and calls follow
// it. Without a microphone, the calls' own is.
func TestCallsAreReadByTheModelTheVoicesWereSavedWith(t *testing.T) {
	s := load(t.TempDir())
	if s.CallsReadBy("nemo_en_titanet_small") {
		t.Error("a model with no averages was accepted")
	}
	if !s.CallsReadBy(model) || !s.CallsReadBy("redimnet2-b2") || !s.CallsReadBy(model) {
		t.Error("a store that only hears calls did not follow the model they are read with")
	}
	s.UseModel("redimnet2-b2")
	s.Enroll(Reading{Embedding: person(0)})
	if s.CallsReadBy(model) {
		t.Error("voices saved by one model were compared with another's")
	}
	if !s.CallsReadBy("redimnet2-b2") || !s.HasProfiles() {
		t.Error("calls did not follow the microphone's model")
	}
	if got := s.OnCall([]float64{1, 0}); got.Verdict != Stranger {
		t.Errorf("a vector of another size = %+v", got)
	}
}

// One person speaking twice, against two people, with what the line does to
// both taken out.
func TestAlike(t *testing.T) {
	s := reader(t.TempDir())
	if same := s.Alike(called(person(0)), called(mix(0, 0.6, 5))); same < SameCaller {
		t.Errorf("one voice against itself = %.2f", same)
	}
	if apart := s.Alike(called(person(0)), called(person(1))); apart > 0.1 {
		t.Errorf("two voices = %.2f", apart)
	}
}

// Every model Factor picks for itself can tell callers apart, and no average is
// long enough to swallow the voice it is taken out of.
func TestTheAveragesFitTheirModels(t *testing.T) {
	for _, picked := range []string{"redimnet2-b2", model, "redimnet2-b6"} {
		if _, ok := averages[picked]; !ok {
			t.Errorf("%s has no averages", picked)
		}
	}
	for name, a := range averages {
		if len(a.Called) == 0 || len(a.Called) != len(a.Phoned) {
			t.Errorf("%s: averages of %d and %d", name, len(a.Phoned), len(a.Called))
		}
		for _, average := range [][]float64{a.Phoned, a.Called} {
			var square float64
			for _, x := range average {
				square += x * x
			}
			if square <= 0 || square >= 1 {
				t.Errorf("%s: an average of length %.2f", name, math.Sqrt(square))
			}
		}
	}
}

func TestOpenGivesEveryChannelTheSameStore(t *testing.T) {
	home := t.TempDir()
	phone, microphone := Open(home), Open(home)
	if phone != microphone {
		t.Error("two stores would write over each other")
	}
	if phone == Open(t.TempDir()) {
		t.Error("two homes share a store")
	}
}

func TestNamed(t *testing.T) {
	for name, want := range map[string]bool{"speaker-7": false, "Ana": true, "speaker-Ana": true, "speaker-7b": true} {
		if Named(name) != want {
			t.Errorf("Named(%q) = %v", name, !want)
		}
	}
}

func TestMeanCountsASentenceForItsLength(t *testing.T) {
	got := Mean([]Reading{{Embedding: []float64{2, 0}, Seconds: 3}, {Embedding: []float64{0, 1}, Seconds: 1}})
	if want := 3 / math.Sqrt(10); math.Abs(got[0]-want) > 1e-9 {
		t.Errorf("mean = %v", got)
	}
}
