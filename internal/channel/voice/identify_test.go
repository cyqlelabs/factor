package voice

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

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
	v.speakers.UseModel("redimnet2-b2")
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

// Around the threshold: a voice just short of it is an unreadable moment and
// not a stranger, who would be company in the room and one more profile; and
// one just over it is named and taught nothing.
func TestNameVoiceAroundTheThreshold(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := validConfig()
	cfg.SpeakerThreshold = defaultSpeakerThreshold
	cfg.UnknownSpeaker = unknownEnroll
	v, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.openSpeakers()
	v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0, 0)})

	for _, tc := range []struct {
		similarity float64
		via, name  string
		utterances int
	}{
		{0.62, viaMatch, "speaker-1", 2},
		{0.55, viaMatch, "speaker-1", 1},
		{0.45, viaUnsure, "", 1},
		{0.36, viaUnsure, "", 1},
		{0.30, viaEnrolled, "speaker-2", 1},
	} {
		home := t.TempDir()
		v.speakers = speakers.Open(home)
		v.speakers.Enroll(speakers.Reading{Embedding: vec(1, 0, 0)})
		reading := speakers.Reading{Seconds: 4, Embedding: vec(tc.similarity, math.Sqrt(1-tc.similarity*tc.similarity), 0)}
		who := v.nameVoice(context.Background(), reading, true)
		if who.via != tc.via || who.name != tc.name {
			t.Errorf("at %.2f: %+v, want %s %q", tc.similarity, who, tc.via, tc.name)
		}
		if who.unreadable() != (tc.via == viaUnsure) {
			t.Errorf("at %.2f: inherits whoever was talking = %v", tc.similarity, who.unreadable())
		}
		if got := v.speakers.List()[0].Utterances; got != tc.utterances {
			t.Errorf("at %.2f the profile holds %d sentences, want %d", tc.similarity, got, tc.utterances)
		}
	}
}

// Once the model that knew the household is gone, the first voice saved is the
// owner's, and that is said out loud, once.
func TestVoiceSaysWhoItTakesForTheOwnerAfterAModelChange(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	h.v.speakers.UseModel("the last one")
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 0, 1)})
	if err := h.v.speakers.Rename("speaker-1", "Ana"); err != nil {
		t.Fatal(err)
	}
	h.start()

	h.setEmbedding([]float64{1, 0, 0})
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()
	h.say()
	h.turn(10 * time.Second)
	h.waitQuiet()

	said := 0
	for _, line := range h.synthesized() {
		if strings.HasPrefix(newOwnerLine(""), line) {
			said++
		}
	}
	if said != 1 || !h.v.speakers.IsPrimary("speaker-2") {
		t.Errorf("said %d times, in %q; saved %+v", said, h.synthesized(), h.v.speakers.List())
	}
	if newOwnerLine("es-AR") == newOwnerLine("en") || namesAgainLine("es") == namesAgainLine("en") {
		t.Error("the line is not in the voice's language")
	}
}

// A voice that was saved on hearing it is asked for its name, but not the
// owner's.
func TestTalkerAsksASavedVoiceForItsName(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownEnroll)
	for _, voice := range [][]float64{vec(1, 0, 0), vec(0, 1, 0)} {
		h.v.speakers.Enroll(speakers.Reading{Embedding: voice, Seconds: 4})
	}
	about := func(name string) string {
		h.v.rememberSpeaker(speakerIdentity{name: name, via: viaMatch})
		return (&talker{voice: h.v}).Describe()
	}
	if got := about("speaker-1"); got != "" {
		t.Errorf("of the owner: %q", got)
	}
	if got := about("speaker-2"); !strings.Contains(got, "saved as speaker-2") || !strings.Contains(got, speakers.Something) {
		t.Errorf("of a guest: %q", got)
	}
	if got := about("speaker-2"); got != "" {
		t.Errorf("of a guest who was asked: %q", got)
	}
}

// Where nobody is saved until they say who they are, saying it is enough: the
// voice is saved from what it said on the way, and from nothing anybody else
// did.
func TestVoiceSavesSomebodyWhoSaysTheirName(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.enableSpeakerID(unknownAnonymous)
	h.v.speakers.UseModel("the last one")
	h.v.speakers.Enroll(speakers.Reading{Embedding: vec(0, 0, 1)})
	h.start()

	hear := func(readings ...speakers.Reading) {
		t.Helper()
		h.setVoices(readings...)
		h.say()
		h.turn(10 * time.Second)
		h.waitQuiet()
	}
	who := &talker{voice: h.v}
	ana, bob := vec(1, 0, 0), vec(0, 1, 0)

	hear(speakers.Reading{Embedding: ana, Seconds: 2})
	if about := who.Describe(); about != "" {
		t.Errorf("after two seconds of somebody new, the turn is told %q", about)
	}
	if _, err := who.Introduce(context.Background(), "Ana"); err == nil || !strings.Contains(err.Error(), speakers.Something) {
		t.Errorf("a voice was saved from two seconds: %v", err)
	}
	// Somebody else speaking up is not more of the same voice, and what two
	// people said together is nobody's.
	hear(speakers.Reading{Embedding: bob, Seconds: 2})
	if _, err := who.Introduce(context.Background(), "Bob"); err == nil {
		t.Error("two people were saved as one")
	}
	hear(speakers.Reading{Embedding: bob, Seconds: 2}, speakers.Reading{Embedding: ana, Seconds: 2})
	if _, err := who.Introduce(context.Background(), "Bob"); err == nil {
		t.Error("a voice was saved out of a conversation between two")
	}
	hear(speakers.Reading{Embedding: ana, Seconds: 2})
	hear(speakers.Reading{Embedding: vec(0.9, 0.1, 0.1), Seconds: 2})
	if about := who.Describe(); !strings.Contains(about, "not one of the saved ones") || !strings.Contains(about, speakers.Something) {
		t.Errorf("of somebody new, the turn is told %q", about)
	}
	next := &talker{voice: h.v}
	if about := next.Describe(); about != "" {
		t.Errorf("asked who they are already, the turn is told %q", about)
	}
	who.unheard()
	if about := next.Describe(); !strings.Contains(about, speakers.Something) {
		t.Errorf("the turn that asked was cut off, and the next is told %q", about)
	}
	if done, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(done, "the owner") {
		t.Fatalf("Ana, the first to say her name: %q, %v", done, err)
	}
	if got := h.v.speakers.List(); len(got) != 1 || got[0].Name != "Ana" || !got[0].Primary || got[0].Utterances != 2 || who.Name() != "Ana" || who.Describe() != "" {
		t.Errorf("saved %+v, speaking %q", got, who.Name())
	}

	hear(speakers.Reading{Embedding: bob, Seconds: 4})
	if _, err := who.Introduce(context.Background(), "ana"); err == nil || len(h.v.speakers.List()) != 1 {
		t.Errorf("another voice took a name that is taken: %v, %+v", err, h.v.speakers.List())
	}
	h.v.mu.Lock()
	h.v.lastSpeakerAt = time.Now().Add(-2 * speakerStickyWindow)
	h.v.mu.Unlock()
	if _, err := who.Introduce(context.Background(), "Bob"); err == nil {
		t.Error("a voice was saved long after it fell silent")
	}
	hear(speakers.Reading{Embedding: bob, Seconds: 4})
	if done, err := who.Introduce(context.Background(), "Bob"); err != nil || strings.Contains(done, "the owner") {
		t.Errorf("Bob: %q, %v", done, err)
	}
	hear(speakers.Reading{Embedding: bob, Seconds: 4})
	if who.Name() != "Bob" {
		t.Errorf("the next sentence was %q's", who.Name())
	}

	asked := 0
	for _, line := range h.synthesized() {
		if strings.HasPrefix(namesAgainLine(""), line) {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("asked for the names %d times, in %q", asked, h.synthesized())
	}
}
