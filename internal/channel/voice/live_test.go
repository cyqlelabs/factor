package voice

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

// streamingRunner binds a turn runner that streams its answer through the
// Speech it was handed, the way the agent loop does with a streaming model.
// script runs inside the turn with that Speech.
func (h *voiceHarness) streamingRunner(script func(s channel.Speech) (string, error)) {
	h.v.BindTurnRunner(func(ctx context.Context, content, session, speaker, audience string, _ func(string)) (string, error) {
		h.turns <- turnCall{ctx: ctx, content: content, session: session, speaker: speaker, audience: audience}
		s := channel.SpeechFrom(ctx)
		if s == nil {
			h.t.Error("a spoken turn must be handed a Speech")
			return "", errors.New("no speech")
		}
		return script(s)
	})
}

func TestVoiceSpeaksAStreamedAnswerBeforeTheTurnEnds(t *testing.T) {
	const (
		first  = "Claro, la capital de Francia es París."
		second = "Y la de España es Madrid."
	)
	h := newVoiceHarness(t, nil)
	h.streamingRunner(func(s channel.Speech) (string, error) {
		s.Say("Claro, la capital ")
		s.Say("de Francia es París. Y la")
		// The first sentence is on its way to the speakers while the model
		// is still writing the second.
		deadline := time.Now().Add(10 * time.Second)
		for !h.spoke(first) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !h.spoke(first) {
			t.Error("the first sentence was not spoken before the answer was complete")
		}
		s.Say(" de España es Madrid.")
		s.Pause()
		s.Delivered()
		return first + " " + second, nil
	})
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.spoke(second) })
	h.waitQuiet()
	for _, said := range h.synthesized() {
		if strings.Contains(said, first) && strings.Contains(said, second) {
			t.Errorf("the delivered answer was spoken again whole: %q", said)
		}
	}
}

func TestVoiceSpeaksAReplyTheStreamDidNotDeliver(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.streamingRunner(func(s channel.Speech) (string, error) {
		// A note on the way to a tool call, then an answer the loop held
		// back to check: the stream carried only the note.
		s.Say("Let me look that up.")
		s.Pause()
		return "It is sunny in Madrid today.", nil
	})
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.spoke("It is sunny in Madrid today.") })
	said := h.synthesized()
	note := slices.Index(said, "Let me look that up.")
	answer := slices.Index(said, "It is sunny in Madrid today.")
	if note < 0 || answer < note {
		t.Errorf("spoken %q: want the note, then the answer", said)
	}
}

func TestVoiceDropsTheUnfinishedSentenceOfAFailedTurn(t *testing.T) {
	h := newVoiceHarness(t, func(c *Config) { c.Language = "en" })
	h.streamingRunner(func(s channel.Speech) (string, error) {
		s.Say("This sentence is complete and long enough. But this one never")
		return "", errors.New("provider down")
	})
	h.start()
	h.say()
	h.turn(10 * time.Second)
	// The failure line is spoken a sentence at a time, like any reply.
	failure := sentences(spokenFailure("en"))[0]
	waitUntil(t, func() bool { return h.spoke(failure) })
	for _, said := range h.synthesized() {
		if strings.Contains(said, "never") {
			t.Errorf("half a sentence was spoken: %q", said)
		}
	}
	if !h.spoke("This sentence is complete and long enough.") {
		t.Errorf("the finished sentence should still be heard: %q", h.synthesized())
	}
}

func TestLiveSpeechGrowsItsPieces(t *testing.T) {
	s := &liveSpeech{}
	for _, p := range []string{"aaaa", "bbbb", "cccc", "dddd", "eeee"} {
		s.queue = append(s.queue, livePiece{text: p})
	}
	s.queue = append(s.queue, livePiece{pause: true}, livePiece{text: "next stretch"})
	if got := s.takeLocked(); got != "aaaa" {
		t.Errorf("first piece = %q, want it alone", got)
	}
	if got := s.takeLocked(); got != "bbbb" {
		t.Errorf("second piece = %q: twice four chars fits one more piece of four only with no room for the space", got)
	}
	s.prev = 20
	if got := s.takeLocked(); got != "cccc dddd eeee" {
		t.Errorf("third piece = %q, want the rest of the stretch and not past its end", got)
	}
	if !s.queue[0].pause {
		t.Error("a piece must never be taken across the end of a stretch")
	}
}

func TestLiveSpeechSkipsTheRestOfAStretchItCouldNotSay(t *testing.T) {
	s := &liveSpeech{queue: []livePiece{{text: "a"}, {text: "b"}, {pause: true}, {text: "c"}}}
	s.skipStretch()
	if len(s.queue) != 1 || s.queue[0].text != "c" {
		t.Errorf("queue = %+v", s.queue)
	}
	// A stretch whose end was already taken has nothing left to skip.
	s.ended = true
	s.skipStretch()
	if len(s.queue) != 1 {
		t.Errorf("queue = %+v: the next stretch was skipped", s.queue)
	}
}

func TestLiveSpeechIgnoresWordsAfterTheTurn(t *testing.T) {
	h := newVoiceHarness(t, nil)
	s := h.v.newLiveSpeech(context.Background(), nil)
	if s.finish(true) {
		t.Error("nothing was delivered")
	}
	s.Say("Too late to be heard, by a long way.")
	s.Pause()
	if len(s.queue) != 0 {
		t.Errorf("queue = %+v", s.queue)
	}
}

func TestReadyCut(t *testing.T) {
	long := strings.Repeat("word ", 40) // 200 chars, no sentence end
	cases := []struct {
		name, text, ready string
	}{
		{"nothing yet", "Hello there", ""},
		{"sentence end waits for the space", "Hello there.", ""},
		{"sentence end", "Hello there. How", "Hello there. "},
		{"newline", "A list:\n- one", "A list:\n"},
		{"decimal is not an end", "It costs 3.50 euros", ""},
		{"open fence", "Here it is. ```go\nx := 1.\n", "Here it is. "},
		{"closed fence", "Code: ```x``` done. More", "Code: ```x``` done. "},
		{"clause in a long run", long + "and so, on", long + "and so, "},
		{"a short run waits for its end", "One, two", ""},
	}
	for _, c := range cases {
		if got := c.text[:readyCut(c.text)]; got != c.ready {
			t.Errorf("%s: ready %q, want %q", c.name, got, c.ready)
		}
	}
	huge := strings.Repeat("x", ttsChunkChars) + " tail"
	if got := readyCut(huge); got != ttsChunkChars+1 {
		t.Errorf("a run past the synthesis cap with no clause is cut at its last space: %d", got)
	}
}

// A stream whose writer never paused after its last sentence still has that
// sentence said: the stream was the answer, and the turn is not asked to
// repeat it.
func TestVoiceSaysTheTailOfAStreamNobodyPausedAfter(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.streamingRunner(func(s channel.Speech) (string, error) {
		s.Say("Done.")
		s.Delivered()
		return "Done.", nil
	})
	h.start()
	h.say()
	h.turn(10 * time.Second)
	waitUntil(t, func() bool { return h.spoke("Done.") })
	h.waitQuiet()
	if n := strings.Count(strings.Join(h.synthesized(), "|"), "Done."); n != 1 {
		t.Errorf("the answer was said %d times, want once", n)
	}
}
