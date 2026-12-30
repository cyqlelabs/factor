package speakers

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func vec(values ...float64) []float64 { return values }

func TestStoreEnrollsAndRecognizes(t *testing.T) {
	store := load(t.TempDir())

	first := store.Enroll(Reading{Embedding: vec(1, 0, 0)})
	second := store.Enroll(Reading{Embedding: vec(0, 1, 0)})
	if first != "speaker-1" || second != "speaker-2" {
		t.Errorf("enrolled as %q and %q", first, second)
	}
	if !store.IsPrimary(first) || store.IsPrimary(second) {
		t.Error("the first voice enrolled is the primary one")
	}

	m := store.Match(vec(0.9, 0.1, 0))
	if m.Name != "speaker-1" || m.Best < 0.9 {
		t.Errorf("match = %q at %.2f", m.Name, m.Best)
	}
	// Two profiles, and this reading is plainly one of them: the runner-up
	// has to be far enough back for the caller to act on the winner.
	if m.Best-m.RunnerUp < 0.10 {
		t.Errorf("runner-up %.2f sits too close behind %.2f to name anybody", m.RunnerUp, m.Best)
	}
}

func TestStoreMatchOnAnEmptyStore(t *testing.T) {
	store := load(t.TempDir())
	if m := store.Match(vec(1, 0)); m.Name != "" || m.Best != 0 {
		t.Errorf("match on empty = %q, %.2f", m.Name, m.Best)
	}
}

func TestStoreLearnsAVoiceOverTime(t *testing.T) {
	home := t.TempDir()
	store := load(home)
	store.Enroll(Reading{Embedding: vec(1, 0, 0)})

	// The voice drifts; the profile follows it.
	store.Learn("speaker-1", Reading{Embedding: vec(0, 1, 0)})
	if got := store.Match(vec(0, 1, 0)).Best; got <= 0.5 {
		t.Errorf("after learning, similarity to the new voice = %.2f", got)
	}

	// Everything survives a restart.
	reloaded := load(home)
	if name := reloaded.Match(vec(0, 1, 0)).Name; name != "speaker-1" {
		t.Errorf("reloaded match = %q", name)
	}
	if got := reloaded.List(); len(got) != 1 || got[0].Utterances != 2 {
		t.Errorf("reloaded profiles = %+v", got)
	}
}

func TestStoreRenameAndForget(t *testing.T) {
	home := t.TempDir()
	store := load(home)
	store.Enroll(Reading{Embedding: vec(1, 0)})
	store.Enroll(Reading{Embedding: vec(0, 1)})

	if err := store.Rename("speaker-2", "Roxana"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := store.Rename("nobody", "x"); err == nil {
		t.Error("renaming an unknown profile did not fail")
	}
	if err := store.Rename("speaker-1", "!!!"); err == nil {
		t.Error("a name with no letters or digits was accepted")
	}
	if err := store.Rename("speaker-1", "Roxana!"); err == nil {
		t.Error("a name that slugs identically to another speaker's was accepted")
	}
	if name := store.Match(vec(0, 1)).Name; name != "Roxana" {
		t.Errorf("after rename, match = %q", name)
	}

	if err := store.Forget("Roxana"); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if name := load(home).Match(vec(0, 1)).Name; name == "Roxana" {
		t.Error("a forgotten profile still matches after reload")
	}
}

func TestStoreEnrollNamesNeverCollide(t *testing.T) {
	store := load(t.TempDir())
	store.Enroll(Reading{Embedding: vec(1, 0)})
	store.Enroll(Reading{Embedding: vec(0, 1)})
	if err := store.Forget("speaker-1"); err != nil {
		t.Fatal(err)
	}
	if name := store.Enroll(Reading{Embedding: vec(1, 1)}); name != "speaker-3" {
		t.Errorf("enroll after forget = %q, want a fresh number", name)
	}
}

func TestStoreSurvivesACorruptFile(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, file), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := load(home)
	if name := store.Enroll(Reading{Embedding: vec(1, 0)}); name != "speaker-1" {
		t.Errorf("enroll on a corrupt store = %q", name)
	}
}

func TestCosine(t *testing.T) {
	if c := Cosine(vec(1, 0), vec(1, 0)); math.Abs(c-1) > 1e-9 {
		t.Errorf("identical vectors = %.4f", c)
	}
	if c := Cosine(vec(1, 0), vec(0, 1)); math.Abs(c) > 1e-9 {
		t.Errorf("orthogonal vectors = %.4f", c)
	}
	if c := Cosine(vec(1, 0), nil); c != 0 {
		t.Errorf("cosine against nothing = %.4f", c)
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"Roxana":    "roxana",
		"speaker-2": "speaker-2",
		"Ana María": "ana-maria",
	}
	for name, want := range cases {
		if got := Slug(name); got != want {
			t.Errorf("Slug(%q) = %q, want %q", name, got, want)
		}
	}
}

// Vectors from two different embedding models are not comparable — where the
// dimensions differ the cosine is a flat zero, and where they agree it is
// noise. A profile carried across a model change would never match its owner
// again while quietly competing with the new one they get enrolled into. It is
// set aside instead, for the day its model comes back.
func TestStoreKeepsEachModelsProfilesApart(t *testing.T) {
	home := t.TempDir()
	s := load(home)
	s.UseModel("model-a")
	s.Enroll(Reading{Embedding: []float64{1, 0, 0}})
	s.Enroll(Reading{Embedding: []float64{0, 1, 0}})
	if err := s.Rename("speaker-1", "Ana"); err != nil {
		t.Fatal(err)
	}
	s.UseModel("model-a") // the same model must change nothing
	s.UseModel("")
	if len(s.List()) != 2 || len(s.SetAside()) != 0 {
		t.Errorf("re-reporting the same model disturbed the store: %+v", s.List())
	}

	s.UseModel("model-b")
	if s.HasProfiles() {
		t.Errorf("profiles from another model are still compared: %+v", s.List())
	}
	// The change is durable, and the enrolment counter is not reused: a name
	// the user still remembers must not come back attached to somebody else.
	s = load(home)
	if s.HasProfiles() {
		t.Error("the other model's profiles came back from disk")
	}
	if name := s.Enroll(Reading{Embedding: []float64{0, 0, 1}}); name != "speaker-3" || !s.IsPrimary(name) {
		t.Errorf("the next voice enrolled as %q, reusing a name that was in use", name)
	}
	if got := s.SetAside(); len(got) != 1 || got[0] != "Ana" {
		t.Errorf("set aside = %v, want the one person with a name", got)
	}
	if err := s.Rename("speaker-3", "Ana"); err != nil {
		t.Fatal(err)
	}
	if got := s.SetAside(); len(got) != 0 {
		t.Errorf("introduced again and still set aside: %v", got)
	}

	s.UseModel("model-a")
	if m := s.Match([]float64{1, 0, 0}); len(s.List()) != 2 || m.Name != "Ana" || m.Best < 0.99 {
		t.Errorf("the first model came back to %+v", s.List())
	}
	s.UseModel("model-b")
	if m := s.Match([]float64{0, 0, 1}); len(s.List()) != 1 || m.Name != "Ana" || m.Best < 0.99 {
		t.Errorf("the second model came back to %+v", s.List())
	}
}

// A store written before the model was recorded cannot be trusted against the
// current one: it is exactly the case where nobody knows what made it.
func TestStoreSetsAsideProfilesWithNoRecordedModel(t *testing.T) {
	s := load(t.TempDir())
	s.Enroll(Reading{Embedding: []float64{1, 0, 0}})
	s.UseModel("model-a")
	if s.HasProfiles() {
		t.Error("profiles of unknown provenance were compared")
	}
}
