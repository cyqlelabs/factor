package phone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/speakers"
)

// voiceWait is how long a question waits to know whose voice asked it. The
// reading starts with the transcription and is nearly always done first.
const voiceWait = 400 * time.Millisecond

// introduceWait is how long saving a voice waits to be able to say that it is
// done. The save does not depend on it.
const introduceWait = 3 * time.Second

// lastWordsWait is how long the report of a call waits for the last of it to be
// read, which on an old processor takes about as long as it took to say.
const lastWordsWait = time.Minute

// straySeconds is the length under which one sentence that sounds like nobody
// else on the call is no proof of somebody else. With the smallest model, 4 in
// 100 of men's sentences of 1.4 seconds missed speakers.SameCaller beside what
// else they said, and 28 in 100 of women's; on a noisy line, 11 and 43.
const straySeconds = 2.0

// enoughSeconds is how much of somebody just saved goes into their voice, which
// is saved from speakers.IntroduceSeconds on. The rest of the call used to add
// nothing unless a sentence was long and already sounded like them. Over calls
// of short sentences, women were known by two sentences of the next one 88 times
// in 100 in place of 79, and 73 in place of 65 on a noisy line; with the phone
// handed on after the second sentence, whoever got it was taken for them in
// fewer than one in a hundred.
const enoughSeconds = 10.0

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
	sentences map[string]*sentence // not asked with yet
	due       []*sentence          // asked with, and not heard yet
	people    []*person
	current   *person
	wanted    *wanted
	met       *caller // the question whose answer asks somebody new who they are
	over      bool    // hung up
	last      bool    // hung up, and what was asked with is still worth reading
}

// sentence is one that was handed over to be read.
type sentence struct {
	read  chan struct{} // closed once it has been
	voice sentenceVoice
	ok    bool
}

// sentenceVoice is the voice that said most of a sentence. alone says there was
// no other in it.
type sentenceVoice struct {
	speakers.Reading
	number int64
	alone  bool
}

// person is one voice on a call, with a name or without.
type person struct {
	heard []sentenceVoice
	who   speakers.Caller
}

// wanted is a voice to be saved under the name its owner gave. It stands from
// then on, whatever becomes of the turn that asked: people go on talking, which
// ends the turn, and hang up.
type wanted struct {
	name    string
	since   int64   // the number of the sentence the name was given in
	seconds float64 // of the voice, heard so far
	person  *person // whose it was, once it is saved
	saved   string  // and what there is to say about it
	first   bool    // it was saved on this call, and is still being learned
	asking  *caller // the question whose answer tells them how to talk
	more    *caller // and the one whose answer asks for a little more
	fault   error
}

// said reports whether the sentence with that number was somebody's, and
// saidSince whether that one or any after it was.
func (p *person) said(number int64) bool {
	return slices.ContainsFunc(p.heard, func(h sentenceVoice) bool { return h.number == number })
}

func (p *person) saidSince(number int64) bool {
	return slices.ContainsFunc(p.heard, func(h sentenceVoice) bool { return h.number >= number })
}

// maxHeard is how many sentences of one voice are kept: enough to settle whose
// it is, and to save it.
const maxHeard = 12

// listen starts reading a sentence, and returns the number it goes by.
func (c *callVoices) listen(ctx context.Context, line *lineVoices, pcm []byte) string {
	number := c.next.Add(1)
	id, s := strconv.FormatInt(number, 10), &sentence{read: make(chan struct{})}
	line.mu.Lock()
	if line.sentences == nil {
		line.sentences = map[string]*sentence{}
	}
	line.sentences[id] = s
	line.mu.Unlock()
	go func() {
		c.reading.Lock()
		if line.worth(s) {
			started := time.Now()
			s.voice, s.ok = c.main(ctx, pcm)
			s.voice.number = number
			c.slow.Store(time.Since(started) > voiceWait)
		}
		c.reading.Unlock()
		close(s.read)
		c.catchUp(line)
	}()
	return id
}

// worth reports whether a sentence still has to be read.
func (l *lineVoices) worth(s *sentence) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.over || l.last && slices.Contains(l.due, s)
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
	since := c.next.Load() + 1
	line.mu.Lock()
	for _, id := range sentences {
		if number, err := strconv.ParseInt(id, 10, 64); err == nil {
			since = number
		}
		if s := line.sentences[id]; s != nil {
			delete(line.sentences, id)
			line.due = append(line.due, s)
		}
	}
	line.mu.Unlock()
	wait := voiceWait
	if c.slow.Load() {
		wait = 0
	}
	c.await(ctx, line, wait)
	line.mu.Lock()
	defer line.mu.Unlock()
	return &caller{voices: c, line: line, person: line.current, since: since}
}

// await gives the sentences asked with so far a time to be read.
func (c *callVoices) await(ctx context.Context, line *lineVoices, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	line.mu.Lock()
	due := slices.Clone(line.due)
	line.mu.Unlock()
	for _, s := range due {
		select {
		case <-s.read:
		case <-ctx.Done():
		}
	}
	c.catchUp(line)
}

// catchUp hears what has been read of the questions put so far, in the order it
// was said.
func (c *callVoices) catchUp(line *lineVoices) {
	line.mu.Lock()
	defer line.mu.Unlock()
	for len(line.due) > 0 {
		s := line.due[0]
		select {
		case <-s.read:
		default:
			return
		}
		line.due = line.due[1:]
		if s.ok {
			p := c.hear(line, s.voice)
			c.save(line, p)
			// Somebody recognized is still who is talking in a short sentence
			// that is only a little like them.
			if now := line.current; now == nil || !now.known() || p.known() || !p.stray() || !p.like(c.store, now) {
				line.current = p
			}
		}
	}
}

// hear puts a sentence with the rest of what its voice has said on this call,
// so whose it is gets surer as they talk.
func (c *callVoices) hear(line *lineVoices, voice sentenceVoice) *person {
	alone := c.store.OnCall(voice.Embedding)
	p := line.whose(c.store, voice, alone)
	if len(p.heard) == maxHeard {
		p.heard = p.heard[1:]
	}
	p.heard = append(p.heard, voice)
	p.who = c.store.OnCall(p.mean())
	switch w := line.wanted; {
	case !voice.alone:
	case w != nil && w.first && w.person == p && w.seconds < enoughSeconds:
		w.seconds += voice.Seconds
		c.store.Teach(w.name, voice.Reading)
	// One sentence is not enough to learn from: a stranger who sounds like
	// somebody saved mostly stops doing so by the next.
	case len(p.heard) > 1 && alone.Name == p.who.Name && p.known():
		c.store.Heard(alone, voice.Reading)
	}
	slog.Info("a caller's voice", "verdict", p.who.Verdict, "closest", p.who.Name,
		"similarity", hundredths(p.who.Similarity), "runner_up", hundredths(p.who.RunnerUp),
		"this_sentence", hundredths(alone.Similarity), "seconds", hundredths(voice.Seconds),
		"sentences", len(p.heard), "people", len(line.people), "alone", voice.alone)
	return p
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

func (p *person) seconds() (sum float64) {
	for _, h := range p.heard {
		sum += h.Seconds
	}
	return sum
}

func (p *person) known() bool { return p.who.Verdict == speakers.Known }

// stray reports whether all there is of somebody is one short sentence, which
// is as likely to be somebody else's that came out unlike them.
func (p *person) stray() bool { return len(p.heard) == 1 && p.heard[0].Seconds < straySeconds }

// like reports whether two voices on a call can be one person's, and isNot
// whether enough was heard of this one to say that they are not.
func (p *person) like(store *speakers.Store, q *person) bool {
	return store.Alike(p.mean(), q.mean()) >= speakers.OtherCaller
}

func (p *person) isNot(store *speakers.Store, q *person) bool {
	return !p.stray() && !p.like(store, q)
}

// save puts the name somebody gave on their voice, once enough of it has been
// heard. "Roxana." alone is too short to tell whose it was, and the phone may
// just have changed hands, so the name waits for somebody to go on. If that is
// whoever was talking before, they are taken for its owner, as one person who
// went on talking sounds no different. The line is locked.
func (c *callVoices) save(line *lineVoices, p *person) {
	w := line.wanted
	if w == nil || w.saved != "" || p == nil {
		return
	}
	switch {
	case p.known() && speakers.Slug(p.who.Name) == speakers.Slug(w.name):
		w.saved, w.person = fmt.Sprintf("This voice is already saved as %s.", p.who.Name), p
		return
	case p.known() && speakers.Named(p.who.Name):
		if p.said(w.since) {
			w.fault = fmt.Errorf("this voice is saved as %s; if that name is wrong, rename it", p.who.Name)
			line.wanted = nil
		}
		return
	case !line.mayBe(c.store, p, w.since):
		return
	case p.known():
		if w.fault = c.store.Rename(p.who.Name, w.name); w.fault != nil {
			return
		}
		w.saved = fmt.Sprintf("This voice, %s until now, is saved as %s.", p.who.Name, w.name)
	default:
		readings := line.sayings(c.store, p, w.since)
		var seconds float64
		for _, r := range readings {
			seconds += r.Seconds
		}
		w.seconds = max(w.seconds, seconds)
		if seconds < speakers.IntroduceSeconds {
			return
		}
		if w.fault = c.store.Introduce(w.name, readings); w.fault != nil {
			return
		}
		w.saved, w.first = fmt.Sprintf("Saved this voice as %s, for calls and for the microphone at home.", w.name), true
	}
	w.person = p
	p.who = speakers.Caller{Verdict: speakers.Known, Name: w.name, Primary: p.who.Primary}
}

// others are the voices on the line besides somebody's that nobody has a name
// for.
func (l *lineVoices) others(p *person) (others []*person) {
	for _, q := range l.people {
		if q != p && !q.known() {
			others = append(others, q)
		}
	}
	return others
}

// mayBe reports whether a name given in a sentence can be this person's. It is
// not when somebody else said that sentence, or is the only one to have said
// anything since.
func (l *lineVoices) mayBe(store *speakers.Store, p *person, since int64) bool {
	for _, q := range l.others(p) {
		if q.said(since) && q.isNot(store, p) || q.saidSince(since) && !p.saidSince(since) {
			return false
		}
	}
	return p.saidSince(since) || l.over && !p.known()
}

// sayings is what somebody can be saved from under a name given in the sentence
// numbered since. From there on that is everything nobody else is known to have
// said, however little it sounds like them: over a phone the short sentences of
// one person come out that different, and phones rarely change hands. What was
// said before the name counts only where no other voice was heard, or the name
// may be the other's; and once the call is over, so do the short sentences from
// before it that could be theirs.
func (l *lineVoices) sayings(store *speakers.Store, p *person, since int64) (readings []speakers.Reading) {
	others := l.others(p)
	sole := !slices.ContainsFunc(others, func(q *person) bool {
		return !q.stray() || q.saidSince(since) && !q.like(store, p)
	})
	count := func(q *person, before bool) {
		for _, h := range q.heard {
			// Two voices in a sentence can have been told apart wrongly, unless
			// what came of it sounds like another sentence.
			if (before || h.number >= since) && (h.alone || len(q.heard) > 1) {
				readings = append(readings, h.Reading)
			}
		}
	}
	count(p, sole)
	for _, q := range others {
		if !q.isNot(store, p) {
			count(q, sole && l.over && q.like(store, p))
		}
	}
	return readings
}

// hangUp ends the listening. What was asked with is read all the same where a
// voice is still to be saved, or can be asked to be: on a call Factor placed.
func (l *lineVoices) hangUp(placed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over, l.last = true, placed || l.wanted != nil && l.wanted.saved == ""
}

// couldBeSaved reports whether a call left enough of a voice nobody asked to
// have saved.
func (l *lineVoices) couldBeSaved() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	var seconds float64
	for _, p := range l.others(nil) {
		seconds += p.seconds()
	}
	return l.wanted == nil && seconds >= speakers.IntroduceSeconds
}

// anybody reports whether a voice was heard on a call, or may yet be.
func (l *lineVoices) anybody() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.people)+len(l.due) > 0
}

// unread reports whether any of a call is still being read.
func (l *lineVoices) unread() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last && len(l.due) > 0
}

// settle saves the voice that was asked for on a call that is over, if what was
// heard of it will do, and says what became of it.
func (c *callVoices) settle(ctx context.Context, line *lineVoices) (said string, saved bool) {
	if line.unread() {
		c.await(ctx, line, lastWordsWait)
	}
	line.mu.Lock()
	defer line.mu.Unlock()
	people := slices.Clone(line.people)
	slices.SortStableFunc(people, func(a, b *person) int { return cmp.Compare(b.seconds(), a.seconds()) })
	for _, p := range people {
		c.save(line, p)
	}
	w := line.wanted
	switch {
	case w == nil:
		return "", false
	case w.saved != "":
		if w.since == 0 && slices.ContainsFunc(line.others(w.person), func(p *person) bool { return p.isNot(c.store, w.person) }) {
			return w.saved + " Somebody else spoke on that call too, and this is whoever spoke the most: say so.", true
		}
		return w.saved, true
	}
	why, short := c.missing(line)
	slog.Warn("a voice was not saved on a call", "speaker", w.name, "seconds", hundredths(w.seconds), "reason", why)
	said = fmt.Sprintf("Their voice was not saved as %s: %s.", w.name, why)
	if short {
		said += " Another call can save it: open it by asking them " + speakers.HowToTalk + "."
	}
	return said, false
}

// missing is what keeps the voice that was asked for from being saved. short
// says that it is only that too little of it was heard.
func (c *callVoices) missing(line *lineVoices) (why string, short bool) {
	w := line.wanted
	switch {
	case w.fault != nil:
		return w.fault.Error(), false
	case c.failing.Load():
		return "the voices on this call cannot be read, which is a fault on this machine and not on their phone, and talking more will not help", false
	case w.seconds == 0 && line.current != nil && line.current.known():
		return "the voice that was heard is " + line.current.who.Name + "'s", false
	default:
		return fmt.Sprintf("%.1f of the %.0f seconds of it that takes have been heard",
			math.Floor(w.seconds*10)/10, speakers.IntroduceSeconds), true
	}
}

// caller is whoever put one question (channel.Talker).
type caller struct {
	voices *callVoices
	line   *lineVoices
	person *person // nil until a sentence long enough to judge
	since  int64   // the number of the last sentence in the question
	guest  bool    // somebody Factor called, who is only asked who they are where the call is for that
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
	introduce := "If they say their own name in this message, save their voice with voice_speakers action=introduce."
	if saving := c.saving(); saving != "" {
		return saving
	}
	who := c.who()
	if c.new() {
		introduce += " If they do not, and you have never asked them, answer them first and then, in the same reply, ask them who they are, " +
			"so that you know them next time, and " + speakers.HowToTalk + "."
	}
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

// new reports whether to ask this caller who they are, which is done once a
// call: they are nobody saved, going by enough of their voice to say so. A short
// sentence of somebody who is saved can pass for a stranger's.
func (c *caller) new() bool {
	if c.person == nil || c.guest {
		return false
	}
	c.line.mu.Lock()
	defer c.line.mu.Unlock()
	if c.person.who.Verdict != speakers.Stranger || c.person.seconds() < speakers.IntroduceSeconds {
		return false
	}
	c.line.met = cmp.Or(c.line.met, c)
	return c.line.met == c
}

// unheard is for a question whose answer was cut off: what it was to ask of them
// is asked with the next one.
func (c *caller) unheard() {
	c.line.mu.Lock()
	defer c.line.mu.Unlock()
	if c.line.met == c {
		c.line.met = nil
	}
	if w := c.line.wanted; w != nil && w.asking == c {
		w.asking = nil
	}
	if w := c.line.wanted; w != nil && w.more == c {
		w.more = nil
	}
}

// saving is where saving the voice of whoever is speaking stands, if they gave
// a name on this call.
func (c *caller) saving() string {
	c.line.mu.Lock()
	defer c.line.mu.Unlock()
	w := c.line.wanted
	switch {
	case w == nil, w.person != nil && w.person != c.line.current:
		return ""
	case w.saved != "":
		about := fmt.Sprintf("The voice asking this was recognized as %s. It was saved on this call: tell them so if you have not yet.", w.name)
		if w.first && w.seconds < enoughSeconds {
			w.more = cmp.Or(w.more, c)
		}
		if w.more == c {
			about += " A little more of it makes it surer next time: unless they want to go, say so and " +
				"have them go on with what they were telling you, before anything else and before goodbye."
		}
		return about
	case c.line.current != nil && c.line.current.known():
		return ""
	case w.fault != nil:
		return fmt.Sprintf("They gave the name %s, and their voice was not saved under it: %v.", w.name, w.fault)
	default:
		why, short := c.voices.missing(c.line)
		about := fmt.Sprintf("They gave the name %s. Their voice is not saved yet, so do not say that it is: %s. "+
			"It will be saved by itself, from what they say now too, even if they hang up. Do not introduce them again.", w.name, why)
		w.asking = cmp.Or(w.asking, c)
		switch {
		case !short:
			return about
		case w.asking == c:
			return about + " Ask them now, in one short sentence, " + speakers.HowToTalk + "."
		default:
			return about + " Keep them talking: go on from what they said with a question that takes a sentence or two to answer."
		}
	}
}

// Introduce implements channel.Talker.
func (c *caller) Introduce(ctx context.Context, name string) (string, error) {
	name, err := speakers.UsableName(name)
	if err != nil {
		return "", err
	}
	line := c.line
	line.mu.Lock()
	over := line.over
	if w := line.wanted; over || w == nil || w.saved != "" || speakers.Slug(w.name) != speakers.Slug(name) {
		line.wanted = &wanted{name: name, since: c.since}
	}
	w := line.wanted
	line.mu.Unlock()
	if over {
		said, saved := c.voices.settle(ctx, line)
		if !saved {
			return "", errors.New(said)
		}
		return said, nil
	}

	c.voices.await(ctx, line, introduceWait)
	line.mu.Lock()
	defer line.mu.Unlock()
	c.voices.save(line, line.current)
	reading := len(line.due) > 0
	if !reading {
		c.person = line.current
	}
	switch {
	case w.saved != "":
		c.person = w.person
		return w.saved, nil
	case line.wanted != w && w.fault != nil:
		return "", w.fault
	}
	why, short := c.voices.missing(line)
	if w.fault != nil || c.voices.failing.Load() {
		return "", errors.New(why)
	}
	slog.Info("a voice will be saved once enough of it is heard", "speaker", name, "seconds", hundredths(w.seconds))
	if reading {
		why += ", and what they just said is still being read"
	}
	ask := ""
	if short {
		w.asking = c
		ask = " Ask them now, in one short sentence, " + speakers.HowToTalk + ". If you have asked them already, even just before this, only say that you are listening."
	}
	return fmt.Sprintf("Not yet, so do not say that it is saved: %s. It will be saved as %s by itself, from what they say next too, "+
		"even if they hang up, so do not introduce them again.%s", why, name, ask), nil
}

var _ channel.Talker = (*caller)(nil)

func hundredths(x float64) float64 { return math.Round(x*100) / 100 }
