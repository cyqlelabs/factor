package channel

import "context"

// Talker is the person a spoken turn is being held with, for a connector that
// tells voices apart.
type Talker interface {
	// Describe says whose voice asked, for the turn's briefing. Blank where
	// the turn's speaker already says it.
	Describe() string
	// Name is the saved name of the voice that is speaking, or blank.
	Name() string
	// Introduce saves the voice that is speaking under the name its owner
	// just gave, and says what became of it. On a call that may be later, once
	// enough of it has been heard.
	Introduce(ctx context.Context, name string) (string, error)
}

type talkerKey struct{}

// WithTalker returns ctx carrying t for the turn that runs under it.
func WithTalker(ctx context.Context, t Talker) context.Context {
	return context.WithValue(ctx, talkerKey{}, t)
}

// TalkerFrom is the Talker installed on ctx, or nil.
func TalkerFrom(ctx context.Context) Talker {
	t, _ := ctx.Value(talkerKey{}).(Talker)
	return t
}
