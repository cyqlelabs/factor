package phone

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/speakers"
)

// voiceWait is how long a question waits to know whose voice asked it. The
// reading starts with the transcription and is nearly always done first.
const voiceWait = 400 * time.Millisecond

// introduceWait is how long saving a voice waits for what its owner has just
// said to be read. The sentence that gives a name is the one it is saved from,
// and an old processor reads it slower than it was said.
const introduceWait = 20 * time.Second

// callVoices reads whose voice each sentence of a call is, beside its
// transcription. The shell gets a number back with the transcript and hands it
// in again with the question, because sentences are read more than once and
// several can end up in one question.
type callVoices struct {
	store *speakers.Store
	read  func(ctx context.Context, pcm []byte) ([]speakers.Reading, string, error)

	next    atomic.Int64
	failing atomic.Bool
	// reading is held by the sentence being read. The speech server reads one
	// at a time too, and waiting in its queue used up a reading's deadline: it
	// was given up on, the server read it all the same, and those behind it
	// were late in turn.
	reading sync.Mutex
	// slow says the last reading took longer than a question waits for one. On
	// such a machine it would also hold up the transcription, so sentences are
	// transcribed first and read after, and no question waits.
	slow atomic.Bool
}

// lineVoices is who has been heard on one call.
type lineVoices struct {
	mu        sync.Mutex
	sentences map[string]chan sentenceVoice
	due       []string // asked with, and not read yet
	people    []*person
	current   *person
	over      atomic.Bool // hung up: what is left to read is of no use
}

// sentenceVoice is the voice that said most of a sentence. alone says there was
// no other in it, which is what it takes for a voice to be saved from it.
type sentenceVoice struct {
	speakers.Reading
	alone bool
}

// person is one voice on a call, with a name or without.
type person struct {
	heard []sentenceVoice
	who   speakers.Caller
}

// maxHeard is how many sentences of one voice are kept: enough to settle whose
// it is, and to save it.
const maxHeard = 12

// listen starts reading a sentence, and returns the number it goes by.
func (c *callVoices) listen(ctx context.Context, line *lineVoices, pcm []byte) string {
	id := strconv.FormatInt(c.next.Add(1), 10)
	read := make(chan sentenceVoice, 1)
	line.mu.Lock()
	if line.sentences == nil {
		line.sentences = map[string]chan sentenceVoice{}
	}
	line.sentences[id] = read
	line.mu.Unlock()
	go func() {
		defer close(read)
		c.reading.Lock()
		defer c.reading.Unlock()
		if line.over.Load() {
			return
		}
		started := time.Now()
		voice, ok := c.main(ctx, pcm)
		c.slow.Store(time.Since(started) > voiceWait)
		if ok {
			read <- voice
		}
	}()
	return id
}

func (c *callVoices) main(ctx context.Context, pcm []byte) (sentenceVoice, bool) {
	readings, model, err := c.read(ctx, pcm)
	if err == nil && len(readings) > 0 && !c.store.CallsReadBy(model) {
		err = fmt.Errorf("the saved voices, or the averages calls are compared with, are not %s's", model)
	}
	if err != nil {
		if ctx.Err() == nil && !c.failing.Swap(true) {
			slog.Warn("cannot tell voices apart on calls until this is fixed", "error", err)
		}
		return sentenceVoice{}, false
	}
	c.failing.Store(false)
	var voice sentenceVoice
	for _, r := range readings {
		if r.Seconds > voice.Seconds {
			voice.Reading = r
		}
	}
	voice.alone = len(readings) == 1
	return voice, voice.Seconds >= speakers.MinSeconds
}

// asked says who put a question, from the sentences in it. One still being
// read when the wait is over counts for the next question.
func (c *callVoices) asked(ctx context.Context, line *lineVoices, sentences []string) *caller {
	line.mu.Lock()
	line.due = append(line.due, sentences...)
	line.mu.Unlock()
	wait := voiceWait
	if c.slow.Load() {
		wait = 0
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	c.collect(ctx, line)
	line.mu.Lock()
	defer line.mu.Unlock()
	return &caller{voices: c, line: line, person: line.current}
}

// collect hears the sentences asked with so far, waiting for those still being
// read until ctx is over, and reports whether that was all of them.
func (c *callVoices) collect(ctx context.Context, line *lineVoices) bool {
	line.mu.Lock()
	due := line.due
	line.due = nil
	line.mu.Unlock()
	all := true
	for _, id := range due {
		line.mu.Lock()
		read := line.sentences[id]
		line.mu.Unlock()
		if read == nil {
			continue
		}
		voice, ok, late := sentenceVoice{}, false, false
		select {
		case voice, ok = <-read:
		case <-ctx.Done():
			select {
			case voice, ok = <-read:
			default:
				late = true
			}
		}
		if ok {
			c.hear(line, voice)
		}
		line.mu.Lock()
		if late {
			line.due = append(line.due, id)
			all = false
		} else {
			delete(line.sentences, id)
		}
		line.mu.Unlock()
	}
	return all
}

// hear puts a sentence with the rest of what its voice has said on this call,
// so whose it is gets surer as they talk.
func (c *callVoices) hear(line *lineVoices, voice sentenceVoice) {
	line.mu.Lock()
	defer line.mu.Unlock()
	alone := c.store.OnCall(voice.Embedding)
	line.current = line.whose(c.store, voice, alone)
	p := line.current
	if len(p.heard) == maxHeard {
		p.heard = p.heard[1:]
	}
	p.heard = append(p.heard, voice)
	p.who = c.store.OnCall(p.mean())
	// One sentence is not enough to learn from: a stranger who sounds like
	// somebody saved mostly stops doing so by the next.
	if voice.alone && len(p.heard) > 1 && alone.Name == p.who.Name && p.who.Verdict == speakers.Known {
		c.store.Heard(alone, voice.Reading)
	}
	slog.Info("a caller's voice", "verdict", p.who.Verdict, "closest", p.who.Name,
		"similarity", hundredths(p.who.Similarity), "runner_up", hundredths(p.who.RunnerUp),
		"this_sentence", hundredths(alone.Similarity), "seconds", hundredths(voice.Seconds),
		"sentences", len(p.heard), "people", len(line.people))
}

// whose finds the person on this call a sentence belongs to, or adds one.
func (l *lineVoices) whose(store *speakers.Store, voice sentenceVoice, alone speakers.Caller) *person {
	var nearest *person
	closest := speakers.SameCaller
	for _, p := range l.people {
		if alone.Verdict == speakers.Known && p.who.Verdict == speakers.Known {
			if alone.Name == p.who.Name {
				return p
			}
			continue
		}
		if like := store.Alike(voice.Embedding, p.mean()); like >= closest {
			nearest, closest = p, like
		}
	}
	if nearest == nil {
		nearest = &person{}
		l.people = append(l.people, nearest)
	}
	return nearest
}

func (p *person) mean() []float64 {
	readings := make([]speakers.Reading, len(p.heard))
	for i, h := range p.heard {
		readings[i] = h.Reading
	}
	return speakers.Mean(readings)
}

// caller is whoever put one question (channel.Talker).
type caller struct {
	voices *callVoices
	line   *lineVoices
	person *person // nil until a sentence long enough to judge
}

func (c *caller) who() speakers.Caller {
	if c.person == nil {
		return speakers.Caller{}
	}
	c.line.mu.Lock()
	defer c.line.mu.Unlock()
	return c.person.who
}

// Name implements channel.Talker.
func (c *caller) Name() string {
	if who := c.who(); who.Verdict == speakers.Known {
		return who.Name
	}
	return ""
}

// speaker is the name the turn's words are marked with. The owner's are left
// unmarked, as they are at the microphone.
func (c *caller) speaker() string {
	if c.who().Primary {
		return ""
	}
	return c.Name()
}

// Describe implements channel.Talker.
func (c *caller) Describe() string {
	const introduce = "If they say their own name in this message, save their voice with voice_speakers action=introduce."
	who := c.who()
	switch {
	case who.Verdict == speakers.Known && !speakers.Named(who.Name):
		return "The voice asking this is saved, but nobody has said whose it is. " + introduce
	case who.Verdict == speakers.Known:
		return fmt.Sprintf("The voice asking this was recognized as %s.", who.Name)
	case who.Verdict == speakers.Stranger && who.Name != "":
		return "The voice asking this is not one of the saved ones, whoever's phone it is. " +
			"Do not call them by a name they have not given. " + introduce
	default:
		return "It could not be told whose voice is asking this. Do not guess: a name given earlier in the call may be somebody else's, " +
			"so call them by none, not even to say goodbye, and ask if it matters. " + introduce
	}
}

// Introduce implements channel.Talker.
func (c *caller) Introduce(ctx context.Context, name string) (string, error) {
	if err := c.settle(ctx); err != nil {
		return "", err
	}
	who := c.who()
	switch {
	case who.Verdict != speakers.Known:
	case speakers.Slug(who.Name) == speakers.Slug(name):
		return fmt.Sprintf("This voice is already saved as %s.", who.Name), nil
	case speakers.Named(who.Name):
		return "", fmt.Errorf("this voice is saved as %s; if that name is wrong, rename it", who.Name)
	default:
		if err := c.voices.store.Rename(who.Name, name); err != nil {
			return "", err
		}
		c.rename(name)
		return fmt.Sprintf("This voice, %s until now, is saved as %s.", who.Name, name), nil
	}
	c.line.mu.Lock()
	var readings []speakers.Reading
	for _, h := range c.person.heard {
		if h.alone {
			readings = append(readings, h.Reading)
		}
	}
	c.line.mu.Unlock()
	if err := c.voices.store.Introduce(name, readings); err != nil {
		return "", err
	}
	c.rename(name)
	return fmt.Sprintf("Saved this voice as %s, for calls and for the microphone at home.", strings.TrimSpace(name)), nil
}

// settle waits until it is known whose voice asked this. Until then the last
// one heard may be somebody else's, and theirs would be saved.
func (c *caller) settle(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, introduceWait)
	defer cancel()
	if !c.voices.collect(ctx, c.line) {
		return fmt.Errorf("what they said is still being read, which takes this machine a while: nothing is " +
			"wrong with the line and they need not say more for it. Go on with the conversation, and introduce " +
			"them again with your next answer")
	}
	c.line.mu.Lock()
	c.person = c.line.current
	c.line.mu.Unlock()
	switch {
	case c.person != nil:
		return nil
	case c.voices.failing.Load():
		return fmt.Errorf("the voices on this call cannot be read, so none can be saved: that is a fault on " +
			"this machine, and talking more will not help")
	default:
		return fmt.Errorf("they have said too little to save their voice: have them talk for a few " +
			"seconds, then introduce them again")
	}
}

// rename has the rest of the call know them by what they were just saved as.
func (c *caller) rename(name string) {
	c.line.mu.Lock()
	defer c.line.mu.Unlock()
	c.person.who = speakers.Caller{Verdict: speakers.Known, Name: strings.TrimSpace(name), Primary: c.person.who.Primary}
}

var _ channel.Talker = (*caller)(nil)

func hundredths(x float64) float64 { return math.Round(x*100) / 100 }
