// Package speakers knows who is talking. Each profile is one voice — a
// unit-length embedding centroid the speech server computed — persisted under
// Factor's home so the household survives a restart, and shared by the
// microphone and the phone. On the microphone matching is cosine similarity
// against every profile, and what similarity is enough is the channel's
// threshold to hold; a call is judged here (see calls.go).
package speakers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/rogpeppe/go-internal/robustio"
)

// file sits beside config.json, like usage.json and last-channel.json.
const file = "voice-speakers.json"

// learnCap bounds how much one utterance can move a settled profile:
// the running mean becomes an EMA once this many utterances are in.
const learnCap = 20

// RoomSlug is the session the microphone's shared room talks in, so nobody may
// be named into it.
const RoomSlug = "room"

type Profile struct {
	Name string `json:"name"`
	// Primary marks the machine's owner — the first voice enrolled. The
	// primary speaker keeps the channel's original session rather than
	// getting one of their own.
	Primary bool `json:"primary,omitempty"`
	// The voice on the microphone. Empty for somebody only ever introduced on
	// a call.
	Embedding  []float64 `json:"embedding,omitempty"`
	Utterances int       `json:"utterances,omitempty"`
	// Phoned is the microphone's audio put through the phone's filter, and
	// Called is the voice as it came down a real line. A voice is not the same
	// vector on the two, so each is kept apart and neither teaches the other.
	Phoned *Print `json:"phoned,omitempty"`
	Called *Print `json:"called,omitempty"`
}

// Print is one voice over one kind of line.
type Print struct {
	Embedding  []float64 `json:"embedding"`
	Utterances int       `json:"utterances"`
}

// fold is the running mean of a voice with one more utterance in it, an EMA
// once learnCap of them are in.
func fold(centroid []float64, utterances int, embedding []float64) []float64 {
	embedding = unit(embedding)
	if len(centroid) != len(embedding) {
		return embedding
	}
	alpha := 1.0 / float64(min(utterances+1, learnCap))
	out := make([]float64, len(centroid))
	for i := range centroid {
		out[i] = centroid[i] + alpha*(embedding[i]-centroid[i])
	}
	return unit(out)
}

func (p *Print) with(embedding []float64) *Print {
	if len(embedding) == 0 {
		return p
	}
	if p == nil {
		p = &Print{}
	}
	return &Print{Embedding: fold(p.Embedding, p.Utterances, embedding), Utterances: p.Utterances + 1}
}

// Reading is one person's speech inside a recording, as the speech server
// heard it. Seconds is what the embedding was actually computed over — this
// person's speech with the gaps between their sentences and anything somebody
// else was talking over taken out — which is not End-Start, and is the number
// the length bars belong against.
type Reading struct {
	Start     float64   `json:"start"`
	End       float64   `json:"end"`
	Seconds   float64   `json:"seconds"`
	Embedding []float64 `json:"embedding"`
	// Phoned is a microphone reading as a phone line would have carried it.
	Phoned []float64 `json:"phoned_embedding,omitempty"`
}

type Store struct {
	mu   sync.Mutex
	path string
	// enrolled counts every profile ever created, surviving forgets, so a
	// forgotten speaker's number is never reissued to somebody else.
	enrolled int
	// model is the embedding model that produced these centroids. Vectors
	// from two different models are not comparable, so the name has to travel
	// with them.
	model    string
	profiles []*Profile
	// others are the profiles made with every other model.
	others map[string][]*Profile
	// afterCall answers for whoever was on a call, once it is over.
	afterCall func(context.Context) channel.Talker
	// byMicrophone says the microphone chose the model, in this process.
	byMicrophone bool
	renamed      []func(from, to string)
}

// onDisk is the file's shape.
type onDisk struct {
	Enrolled int        `json:"enrolled"`
	Model    string     `json:"model,omitempty"`
	Profiles []*Profile `json:"profiles"`
	// Others are the profiles made with other models, by the model's name.
	Others map[string][]*Profile `json:"other_models,omitempty"`
}

var (
	openMu sync.Mutex
	open   = map[string]*Store{}
)

// Open is the store under home, the same one for every channel of this
// process: two copies would each write out the file without the other's voices.
func Open(home string) *Store {
	openMu.Lock()
	defer openMu.Unlock()
	if s, ok := open[home]; ok {
		return s
	}
	s := load(home)
	open[home] = s
	return s
}

// AfterCall has the phone say whose voice a conversation can still have saved
// from the call it placed last. Microphone and phone both offer the tool, and
// it is the store they share.
func (s *Store) AfterCall(f func(context.Context) channel.Talker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterCall = f
}

// talker is whose voice the turn running under ctx can save, or nil.
func (s *Store) talker(ctx context.Context) channel.Talker {
	if t := channel.TalkerFrom(ctx); t != nil {
		return t
	}
	s.mu.Lock()
	f := s.afterCall
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(ctx)
}

// load reads the profiles under home, starting empty when there are
// none — or when the file is beyond reading, which must not take voice down.
func load(home string) *Store {
	s := &Store{path: filepath.Join(home, file)}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return s
	}
	var disk onDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return s
	}
	s.enrolled = disk.Enrolled
	s.model = disk.Model
	s.profiles = disk.Profiles
	s.others = disk.Others
	return s
}

// UseModel records which embedding model the microphone is read with, and
// changes to the profiles made with it.
//
// Two models' vectors are not comparable. Where the dimensions differ the
// cosine is a flat zero, and where they happen to agree it is noise — so a
// profile carried across a model change would never match its owner again,
// and every person in the house would quietly be enrolled a second time while
// their old profile sat there answering nothing. So everybody is introduced
// again to a new model, and what the last one knew is kept for the day it
// comes back.
func (s *Store) UseModel(name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byMicrophone = true
	s.use(name)
}

func (s *Store) use(name string) {
	if s.model == name {
		return
	}
	was, count := s.model, len(s.profiles)
	if count > 0 {
		if s.others == nil {
			s.others = map[string][]*Profile{}
		}
		s.others[was] = s.profiles
	}
	s.model, s.profiles = name, s.others[name]
	delete(s.others, name)
	s.saveLocked()
	if count == 0 || len(s.profiles) > 0 {
		slog.Info("voices are told apart with this embedding model", "model", name, "known", len(s.profiles))
		return
	}
	slog.Warn("the speaker embedding model changed, and the saved voices cannot be compared with what it hears — "+
		"introduce everyone again, the owner first",
		"was", was, "now", name, "set_aside", count)
}

// StartedOver reports whether another model knew voices this one had to be
// introduced to from nothing.
func (s *Store) StartedOver() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.others) > 0
}

// SetAside names the people another model knew and this one has not been
// introduced to.
func (s *Store) SetAside() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, profiles := range s.others {
		for _, p := range profiles {
			if Named(p.Name) && s.named(p.Name) == nil && !slices.Contains(names, p.Name) {
				names = append(names, p.Name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// Match is how one embedding scored against the store: the closest
// profile, how close it was, and how close the next one got.
//
// The runner-up is not a diagnostic — it decides. Measured in this house the
// two distributions overlap: the same person has matched their own profile at
// 0.36 and a different person has come within 0.45 of one, so a score above
// the threshold is not on its own evidence of who was talking. What separates
// a real match from a coin flip is the distance back to the second-closest
// profile.
type Match struct {
	Name     string
	Best     float64
	RunnerUp float64
}

// Match scores an embedding against every profile. The name is "" when none
// exist, and runnerUp is 0 with fewer than two — a lone profile has nothing
// to be confused with.
func (s *Store) Match(embedding []float64) Match {
	embedding = unit(embedding)
	s.mu.Lock()
	defer s.mu.Unlock()
	var m Match
	for _, p := range s.profiles {
		if len(p.Embedding) == 0 {
			continue
		}
		sim := Cosine(embedding, p.Embedding)
		switch {
		case m.Name == "" || sim > m.Best:
			if m.Name != "" {
				m.RunnerUp = m.Best
			}
			m.Name, m.Best = p.Name, sim
		case sim > m.RunnerUp:
			m.RunnerUp = sim
		}
	}
	return m
}

// Scores is every profile's similarity to one embedding, formatted for a
// debug line — "roxana=0.81 speaker-1=0.42", ordered best first. It exists
// for tuning speaker_threshold: the decision reports its winner, and this
// reports how far behind the runners-up were.
func (s *Store) Scores(embedding []float64) string {
	embedding = unit(embedding)
	s.mu.Lock()
	type score struct {
		name string
		sim  float64
	}
	scored := make([]score, 0, len(s.profiles))
	for _, p := range s.profiles {
		scored = append(scored, score{p.Name, Cosine(embedding, p.Embedding)})
	}
	s.mu.Unlock()
	if len(scored) == 0 {
		return "no profiles enrolled"
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].sim > scored[j].sim })
	var b strings.Builder
	for i, sc := range scored {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s=%.2f", sc.name, sc.sim)
	}
	return b.String()
}

// Learn folds one more utterance off the microphone into a known voice, and
// what a phone would have made of it into how that voice is known on a call.
func (s *Store) Learn(name string, r Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.find(name)
	if p == nil {
		return
	}
	p.Embedding = fold(p.Embedding, p.Utterances, r.Embedding)
	p.Utterances++
	p.Phoned = p.Phoned.with(r.Phoned)
	s.saveLocked()
}

// Enroll creates a profile for a voice heard for the first time. The first
// voice the machine's microphone ever hears is its owner's: that profile is
// primary.
func (s *Store) Enroll(r Reading) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enrolled++
	p := &Profile{
		Name:       fmt.Sprintf("speaker-%d", s.enrolled),
		Primary:    !slices.ContainsFunc(s.profiles, func(p *Profile) bool { return p.Primary }),
		Embedding:  unit(r.Embedding),
		Utterances: 1,
		Phoned:     (*Print)(nil).with(r.Phoned),
	}
	s.profiles = append(s.profiles, p)
	s.saveLocked()
	return p.Name
}

// Rename gives a profile a person's name. Where that person was already
// introduced on the other kind of line, the two profiles are one person and
// become one.
func (s *Store) Rename(from, to string) error {
	to, err := UsableName(to)
	if err != nil {
		return err
	}
	if err := s.rename(from, to); err != nil {
		return err
	}
	// A rename moves a person's conversation to a new session key, so it
	// belongs in the log beside the turns on either side of it.
	slog.Info("speaker renamed", "from", from, "to", to)
	s.mu.Lock()
	follow := slices.Clone(s.renamed)
	s.mu.Unlock()
	for _, f := range follow {
		f(from, to)
	}
	return nil
}

// OnRename has f told of every rename, for whoever remembers a voice by name.
func (s *Store) OnRename(f func(from, to string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renamed = append(s.renamed, f)
}

func (s *Store) rename(from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.find(from)
	if p == nil {
		return fmt.Errorf("no speaker named %q", from)
	}
	// Names key sessions by their slug, so two names must not collapse into
	// one: "Ana!" beside "Ana" would silently share a conversation.
	if other := s.named(to); other != nil && other != p {
		if (len(p.Embedding) == 0) == (len(other.Embedding) == 0) {
			return fmt.Errorf("%q would share a session with the speaker named %q", to, other.Name)
		}
		mic, called := p, other
		if len(p.Embedding) == 0 {
			mic, called = other, p
		}
		if !mic.soundsLike(called.Called, averages[s.model]) {
			return notThem(other.Name)
		}
		p.absorb(other)
		s.profiles = slices.DeleteFunc(s.profiles, func(q *Profile) bool { return q == other })
	}
	p.Name = to
	s.saveLocked()
	return nil
}

// absorb takes over the voices of a profile that is the same person's.
func (p *Profile) absorb(other *Profile) {
	if len(p.Embedding) == 0 {
		p.Embedding, p.Utterances, p.Phoned = other.Embedding, other.Utterances, other.Phoned
	}
	if p.Called == nil {
		p.Called = other.Called
	}
	p.Primary = p.Primary || other.Primary
}

// UsableName is a name as a voice is saved under it, or why none can be.
func UsableName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch Slug(name) {
	case "":
		return "", fmt.Errorf("a speaker needs a name with letters or digits in it")
	case RoomSlug:
		// The shared room holds a session under this slug, so a speaker
		// renamed into it would inherit the whole room's conversation.
		return "", fmt.Errorf("%q is reserved for the shared-room conversation", name)
	}
	return name, nil
}

func (s *Store) Forget(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.profiles {
		if p.Name == name {
			s.profiles = append(s.profiles[:i], s.profiles[i+1:]...)
			s.saveLocked()
			return nil
		}
	}
	return fmt.Errorf("no speaker named %q", name)
}

// HasProfiles reports whether the microphone has a voice to go by. The room
// reads it to decide what an unmatched voice means: with a profile on file the
// owner would have matched, so an unmatched voice is somebody else; with none,
// it is simply the first voice this machine ever heard.
func (s *Store) HasProfiles() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.profiles, func(p *Profile) bool { return len(p.Embedding) > 0 })
}

func (s *Store) IsPrimary(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.find(name)
	return p != nil && p.Primary
}

// Info is a profile without its embedding — what lists and tools see.
type Info struct {
	Name       string `json:"name"`
	Primary    bool   `json:"primary,omitempty"`
	Utterances int    `json:"utterances"`
	Calls      int    `json:"calls,omitempty"`
}

func (s *Store) List() []Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	infos := make([]Info, 0, len(s.profiles))
	for _, p := range s.profiles {
		info := Info{Name: p.Name, Primary: p.Primary, Utterances: p.Utterances}
		if p.Called != nil {
			info.Calls = p.Called.Utterances
		}
		infos = append(infos, info)
	}
	return infos
}

// Summary names the enrolled voices in one log-line string, the primary one
// marked: "nicolas*, roxana (12 utterances each)" is unreadable, so it stays
// to names — "none" when nobody is enrolled yet.
func (s *Store) Summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.profiles) == 0 {
		return "none"
	}
	names := make([]string, 0, len(s.profiles))
	for _, p := range s.profiles {
		name := fmt.Sprintf("%s(%d)", p.Name, p.Utterances)
		if p.Primary {
			name += "*"
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

// named finds a profile by the session its name keys, which "Ana" and "ana!"
// share.
func (s *Store) named(name string) *Profile {
	for _, p := range s.profiles {
		if Slug(p.Name) == Slug(name) {
			return p
		}
	}
	return nil
}

func (s *Store) find(name string) *Profile {
	for _, p := range s.profiles {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// saveLocked writes the store out; a write that fails costs recognition
// history, not the conversation.
func (s *Store) saveLocked() {
	raw, err := json.MarshalIndent(
		onDisk{Enrolled: s.enrolled, Model: s.model, Profiles: s.profiles, Others: s.others}, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = robustio.Rename(tmp, s.path)
}

// Cosine is the similarity of two vectors; the store keeps its centroids at
// unit length, so against them it is a plain dot product with a guard.
func Cosine(a, b []float64) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// unit scales a vector to length one, in a copy.
func unit(v []float64) []float64 {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	out := make([]float64, len(v))
	if sum == 0 {
		return out
	}
	norm := math.Sqrt(sum)
	for i, x := range v {
		out[i] = x / norm
	}
	return out
}

// Slug turns a profile name into the session-key suffix: lowercase,
// accents folded, anything else a dash — so "Ana María" keys as "ana-maria".
func Slug(name string) string {
	folded := strings.NewReplacer(
		"á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n",
		"à", "a", "è", "e", "ì", "i", "ò", "o", "ù", "u", "ç", "c",
	).Replace(strings.ToLower(name))
	var b strings.Builder
	lastDash := true
	for _, r := range folded {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteRune('-')
			lastDash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}
