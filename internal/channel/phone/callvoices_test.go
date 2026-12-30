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

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/speakers"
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
	if _, err := who.Introduce(context.Background(), "Ana"); err == nil {
		t.Error("half a second was saved as somebody")
	}
	// Nobody is saved yet, so there is nobody she is not.
	who = say(scripted{Voices: []speakers.Reading{said(voiceOf(0), 2)}})
	if who.Name() != "" || who.speaker() != "" || !strings.Contains(who.Describe(), "Do not guess") {
		t.Errorf("with nobody saved: %q", who.Describe())
	}
	if _, err := who.Introduce(context.Background(), "Ana"); err == nil || !strings.Contains(err.Error(), "a little more") {
		t.Errorf("two seconds were saved: %v", err)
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
	if _, err := who.Introduce(context.Background(), "Lucía"); err == nil {
		t.Error("a voice was saved from a sentence with two people in it")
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
	if _, err := who.Introduce(soon, "Ana"); err == nil || !strings.Contains(err.Error(), "still being read") {
		t.Errorf("before it was read: %v", err)
	}
	time.AfterFunc(20*time.Millisecond, func() { close(late) })
	if done, err := who.Introduce(context.Background(), "Ana"); err != nil || !strings.Contains(done, "Saved") {
		t.Fatalf("introduce = %q, %v", done, err)
	}
	if who.Name() != "Ana" {
		t.Error("the turn that saved her does not know her")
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
	over.over.Store(true)
	close(finish)
	if got := <-started; got != "next call" {
		t.Errorf("%q was read after the call was over", got)
	}
	if _, ok := <-over.sentences[left]; ok {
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
