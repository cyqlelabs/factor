package agent

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/provider"
)

// liveCall passes one model call's words to a connector's Speech as the
// provider streams them, and keeps the one promise a voice cannot take back:
// nothing is said twice and nothing said is contradicted by what follows.
//
// The hazard is the provider chain. A call that fails partway is asked again
// — the same candidate after a backoff, or the next one — and the new attempt
// writes the reply from its first word. Passed on naively, the listener hears
// the opening twice, or one opening and then a different one. So a new
// attempt is held silent while it retraces what was already said, and only
// what it writes beyond that is passed on. An attempt that departs from what
// was said has diverged: nothing more of it is passed while it streams, and
// once the call is over its whole reply is said from the top, which sounds
// like a person correcting themselves rather than two people talking.
//
// Everything runs on the turn's goroutine: the provider calls Stream from
// inside Chat, and finish is called after Chat returns.
type liveCall struct {
	speech channel.Speech
	// spoke is told each time something is passed on, so the filler does not
	// talk over a turn that is talking.
	spoke func()

	attempt  int
	said     strings.Builder // passed on so far, across attempts
	heard    strings.Builder // the current attempt's text
	diverged bool
}

func newLiveCall(speech channel.Speech, spoke func()) *liveCall {
	return &liveCall{speech: speech, spoke: spoke}
}

// delta is the provider's stream callback.
func (c *liveCall) delta(d provider.TextDelta) {
	if d.Attempt != c.attempt {
		c.attempt = d.Attempt
		c.heard.Reset()
	}
	c.heard.WriteString(d.Text)
	if c.diverged {
		return
	}
	rest, ok := continuation(c.said.String(), c.heard.String())
	if !ok {
		c.diverged = true
		return
	}
	c.pass(rest)
}

// finish closes the call with the reply it produced: what was not passed on
// while it streamed is passed now, and the stretch ends. A reply the stream
// never matched — a call that diverged, or a provider that answered from a
// field it did not stream — is said whole.
func (c *liveCall) finish(content string) {
	rest, ok := continuation(c.said.String(), content)
	if !ok || c.diverged {
		rest = content
		if strings.TrimSpace(c.said.String()) != "" {
			// A restart: keep it from running into the fragment before it.
			rest = "\n" + strings.TrimLeft(rest, " \t\r\n")
		}
	}
	c.pass(rest)
	c.speech.Pause()
}

// streamed reports whether anything of this call reached the connector.
func (c *liveCall) streamed() bool { return strings.TrimSpace(c.said.String()) != "" }

func (c *liveCall) pass(text string) {
	if text == "" {
		return
	}
	// Nothing is passed until there is something to say: a reply that opens
	// on a blank line is not a stretch the connector should take the floor
	// for, and whitespace is never held against continuation anyway.
	if strings.TrimSpace(c.said.String()) == "" && strings.TrimSpace(text) == "" {
		return
	}
	c.said.WriteString(text)
	c.speech.Say(text)
	if c.spoke != nil {
		c.spoke()
	}
}

// continuation reports whether text carries on from said, comparing what
// they say rather than how they are spaced, and returns the part of text
// beyond said. ok with an empty rest is text still retracing said. Spacing is
// not held against an attempt: one dialect separates blocks with a newline
// the stream never wrote, and the listener cannot hear the difference.
func continuation(said, text string) (rest string, ok bool) {
	i, j := 0, 0
	for {
		k := skipSpace(said, i)
		if k == len(said) {
			if k > i {
				// said ended on a space, which has been heard already.
				j = skipSpace(text, j)
			}
			return text[j:], true
		}
		i = k
		j = skipSpace(text, j)
		if j == len(text) {
			return "", true
		}
		a, na := utf8.DecodeRuneInString(said[i:])
		b, nb := utf8.DecodeRuneInString(text[j:])
		if a != b {
			return "", false
		}
		i += na
		j += nb
	}
}

func skipSpace(s string, i int) int {
	for i < len(s) {
		r, n := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			return i
		}
		i += n
	}
	return i
}
