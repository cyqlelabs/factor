package channel

import "context"

// Speech is where a turn sends its words while the model is still writing
// them, for a connector that runs its own turns and has a voice to say them
// in. Without it a spoken answer is synthesised only once the last token is
// in: a reply that takes six seconds to write is six seconds of silence
// before its first word, when its first sentence was ready after one.
//
// A connector installs one on the context it hands to its TurnFunc. A turn
// that finds none behaves exactly as before: notes through notice, the reply
// returned whole.
type Speech interface {
	// Say is the next piece of what the turn is saying, in order and with
	// its own spacing. Pieces are fragments — half a word is possible — so a
	// connector gathers them into something sayable before it speaks. Say is
	// called on the turn's goroutine and must not block.
	Say(text string)
	// Pause ends one stretch: the model call that wrote it has finished and
	// everything it wrote has been passed to Say. What the connector is still
	// holding back as an unfinished sentence is finished now, and the floor
	// may go to someone else while the turn's tools run. A stretch that
	// never reaches Pause — the turn failed or was cancelled partway — was
	// cut off, and its unfinished tail should be dropped rather than said.
	Pause()
	// Delivered says the reply the turn is about to return has already been
	// passed to Say in full, so the connector must not say it again. A
	// reply that was not — held back to be checked, written by a call that
	// could not stream, replaced by a failure — is never marked, and the
	// connector says it the way it always did.
	Delivered()
}

type saidKey struct{}

// WithSaid returns ctx carrying the user's own words, for a turn whose message
// puts something of Factor's before them.
func WithSaid(ctx context.Context, words string) context.Context {
	return context.WithValue(ctx, saidKey{}, words)
}

// Said is the user's own words in the message a turn runs on: the whole of it,
// unless the channel said otherwise.
func Said(ctx context.Context, message string) string {
	if words, ok := ctx.Value(saidKey{}).(string); ok {
		return words
	}
	return message
}

type newCallKey struct{}

// WithNewCall returns ctx for the first turn of a phone call. Every call with a
// number is the same session, and what was said on the last one is over.
func WithNewCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, newCallKey{}, true)
}

// NewCall reports whether a turn is the first of a phone call.
func NewCall(ctx context.Context) bool {
	first, _ := ctx.Value(newCallKey{}).(bool)
	return first
}

type speechKey struct{}

// WithSpeech returns ctx carrying s for the turn that runs under it.
func WithSpeech(ctx context.Context, s Speech) context.Context {
	return context.WithValue(ctx, speechKey{}, s)
}

// SpeechFrom is the Speech installed on ctx, or nil.
func SpeechFrom(ctx context.Context) Speech {
	s, _ := ctx.Value(speechKey{}).(Speech)
	return s
}
