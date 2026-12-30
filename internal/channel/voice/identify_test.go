package voice

import (
	"context"
	"math"
	"testing"

	"github.com/cyqlelabs/factor/internal/speakers"
)

func vec(values ...float64) []float64 { return values }

// The branch a similarity alone cannot explain, asserted where it is decided:
// a reading equidistant from two profiles is refused rather than rounded to
// the nearer one, and it carries the runner-up that made it a refusal.
func TestNameVoiceRefusesAReadingBetweenTwoProfiles(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.SpeakerThreshold = defaultSpeakerThreshold
	cfg.UnknownSpeaker = unknownEnroll
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.speakers = speakers.Open(v.home)
	v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0, 0)})
	v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 1, 0)})

	between := speakers.Reading{Seconds: 5, Embedding: vec(1, 1, 0)}
	who := v.nameVoice(context.Background(), between, true)
	if who.via != viaAmbiguous || who.name != "" {
		t.Errorf("a reading between two profiles was named: %+v", who)
	}
	if who.runnerUp == 0 || who.similarity != who.runnerUp {
		t.Errorf("the runner-up did not ride the decision: %+v", who)
	}
	if got := v.speakers.List(); len(got) != 2 {
		t.Errorf("an ambiguous reading minted a profile: %+v", got)
	}

	// Unmistakably the first profile: named, and the store follows it.
	clear := speakers.Reading{Seconds: 5, Embedding: vec(1, 0, 0)}
	if who := v.nameVoice(context.Background(), clear, true); who.name != "speaker-1" || who.via != viaMatch {
		t.Errorf("a clear reading was not named: %+v", who)
	}
}

// Somebody who has only ever introduced themselves on a call is known when they
// first speak at the microphone, and has a voice of the microphone's from then
// on, instead of being enrolled a second time as a stranger.
func TestNameVoiceKnowsSomebodyIntroducedOnACall(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.SpeakerThreshold = defaultSpeakerThreshold
	cfg.UnknownSpeaker = unknownEnroll
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.openSpeakers()
	axis := func(i int) []float64 {
		e := make([]float64, 192) // the size calls are compared in
		e[i] = 1
		return e
	}
	if err := v.speakers.Introduce("Ana", []speakers.Reading{{Embedding: axis(0), Seconds: 5}}); err != nil {
		t.Fatal(err)
	}
	reading := speakers.Reading{Embedding: axis(1), Phoned: axis(0), Seconds: 5}
	brief := reading
	brief.Seconds = 1.5
	if who := v.nameVoice(context.Background(), brief, true); who.name != "Ana" || who.via != viaIntroduced || who.primary {
		t.Errorf("a voice known from a call = %+v", who)
	}
	if v.speakers.HasProfiles() {
		t.Error("a second and a half made a microphone voice")
	}
	v.nameVoice(context.Background(), reading, false)
	if v.speakers.HasProfiles() {
		t.Error("speech that was not for Factor made a microphone voice")
	}
	v.nameVoice(context.Background(), reading, true)
	if who := v.nameVoice(context.Background(), reading, true); who.name != "Ana" || who.via != viaMatch {
		t.Errorf("after that, at the microphone = %+v", who)
	}
	if got := v.speakers.List(); len(got) != 1 {
		t.Errorf("she was enrolled twice: %+v", got)
	}
}

// How much a similarity is worth depends on how much voice it was computed
// over: measured here, a true match under a second and a half falls below
// 0.50 eighteen percent of the time, while past six seconds it never does —
// and a different person has been measured within 0.45 of a profile. So the
// bar a reading has to clear rises as the reading shortens.
func TestMatchBarRisesAsTheReadingShortens(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.SpeakerThreshold = 0.35
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		seconds, want float64
	}{
		{speakerMatchMinSeconds, 0.35 + speakerShortMargin}, // the shortest read at all
		{2.0, 0.35 + speakerShortMargin/2},
		{speakerConfidentSeconds, 0.35}, // long enough to be judged on the threshold
		{30.0, 0.35},
	} {
		if got := v.matchBar(tc.seconds); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("matchBar(%.1fs) = %.3f, want %.3f", tc.seconds, got, tc.want)
		}
	}
}

// A score over the threshold on a reading too brief for that to mean much is
// an unreadable moment, not a stranger — a couple of seconds is the ordinary
// shape of a reply once a conversation is under way, and answering it as
// nobody would move whoever never stopped talking into another session.
func TestNameVoiceDistrustsAWeakScoreOnABriefReading(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.SpeakerThreshold = 0.35
	cfg.UnknownSpeaker = unknownEnroll
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.speakers = speakers.Open(v.home)
	v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0, 0)})

	// Similarity 0.40: over the configured threshold either way.
	weak := vec(0.4, math.Sqrt(1-0.4*0.4), 0)

	brief := v.nameVoice(context.Background(), speakers.Reading{Seconds: 1.2, Embedding: weak}, true)
	if brief.via != viaUnsure || brief.name != "" {
		t.Errorf("a weak score on a brief reading named somebody: %+v", brief)
	}
	if brief.bar <= cfg.SpeakerThreshold {
		t.Errorf("the bar did not rise for a brief reading: %+v", brief)
	}
	if !brief.unreadable() {
		t.Error("an unsure reading has to inherit, not declare a stranger")
	}

	// The same score, on a reading long enough to have earned it.
	settled := v.nameVoice(context.Background(), speakers.Reading{Seconds: 4, Embedding: weak}, true)
	if settled.via != viaMatch || settled.name != "speaker-1" {
		t.Errorf("a long reading over the threshold was not named: %+v", settled)
	}
}
