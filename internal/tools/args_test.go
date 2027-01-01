package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// argTool shows what reached it.
type argTool struct {
	name   string
	schema map[string]any
	got    *map[string]any
}

func (a argTool) Name() string               { return a.name }
func (a argTool) Description() string        { return "shows the arguments it was given" }
func (a argTool) Parameters() map[string]any { return a.schema }
func (a argTool) Execute(_ context.Context, args map[string]any) *Result {
	*a.got = args
	return Text("ran")
}

type lookTool struct {
	argTool
	ReadOnly
}

type remoteTool struct {
	argTool
	Forwards
}

func callSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"message":       map[string]any{"type": "string"},
			"after_seconds": map[string]any{"type": "integer"},
		},
		"required": []any{"message"},
	}
}

// phone_call with a delay under the wrong name rang at once, and the model was
// told that the call had been placed.
func TestAnArgumentTheToolDoesNotTakeStopsItBeforeItActs(t *testing.T) {
	var got map[string]any
	r := NewRegistry(nil, nil)
	r.Register(argTool{"call", callSchema(), &got})

	res := r.Execute(context.Background(), "call", map[string]any{"message": "hi", "delay_seconds": 600.0})
	if !res.IsError || got != nil {
		t.Fatalf("the call was placed all the same: %+v, with %v", res, got)
	}
	for _, want := range []string{"invalid arguments for call", "delay_seconds", "after_seconds, message", "Nothing was done"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("the refusal does not say %q: %s", want, res.ForLLM)
		}
	}

	// Both faults in one go, so that one more call is enough.
	res = r.Execute(context.Background(), "call", map[string]any{"text": "hi"})
	for _, want := range []string{`missing required argument "message"`, "no argument called text", "after_seconds, message"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("the refusal does not say %q: %s", want, res.ForLLM)
		}
	}

	// A blank asks for nothing.
	res = r.Execute(context.Background(), "call", map[string]any{"message": "hi", "a": nil, "b": " ", "c": []any{}, "d": map[string]any{}})
	if res.IsError || got["message"] != "hi" {
		t.Errorf("blank extras stopped the call: %+v", res)
	}
	// Neither does a word on why the call is made.
	res = r.Execute(context.Background(), "call", map[string]any{"message": "hi", "description": "Ring them"})
	if res.IsError || !strings.Contains(res.ForLLM, "no argument called description") {
		t.Errorf("a remark stopped the call, or went unmentioned: %+v", res)
	}
	// "No" is not a blank: send=false is the opposite of what would happen.
	if res = r.Execute(context.Background(), "call", map[string]any{"message": "hi", "send": false}); !res.IsError {
		t.Errorf("send=false was ignored: %+v", res)
	}
}

// Nothing is lost by looking, so a tool that only looks answers and says what
// the answer leaves out.
func TestALookIsTakenWithoutWhatItCannotDo(t *testing.T) {
	var got map[string]any
	r := NewRegistry(nil, nil)
	r.Register(lookTool{argTool: argTool{"look", callSchema(), &got}})
	res := r.Execute(context.Background(), "look", map[string]any{"message": "flats", "since": "monday"})
	if res.IsError || !strings.HasSuffix(res.ForLLM, "ran") {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(res.ForLLM, "no argument called since") {
		t.Errorf("nothing says that since was ignored: %s", res.ForLLM)
	}
}

func TestAnotherProgramJudgesItsOwnArguments(t *testing.T) {
	var got map[string]any
	r := NewRegistry(nil, nil)
	open, closed, loose := callSchema(), callSchema(), callSchema()
	closed["additionalProperties"] = false
	loose["additionalProperties"] = map[string]any{"type": "string"}
	r.Register(remoteTool{argTool: argTool{"open", open, &got}}, remoteTool{argTool: argTool{"closed", closed, &got}},
		argTool{"loose", loose, &got}, argTool{"bare", map[string]any{"type": "object"}, &got})
	args := map[string]any{"message": "hi", "extra": "x"}

	for name, refused := range map[string]bool{"open": false, "closed": true, "loose": false, "bare": false} {
		got = nil
		res := r.Execute(context.Background(), name, args)
		if res.IsError != refused {
			t.Errorf("%s: %+v", name, res)
		}
		if !refused && (got["extra"] != "x" || res.ForLLM != "ran") {
			t.Errorf("%s was given %v and answered %q", name, got, res.ForLLM)
		}
	}
}

func TestValuesAreFittedToTheirTypeWhereNothingIsLost(t *testing.T) {
	prop := func(kind string) map[string]any { return map[string]any{"type": kind} }
	list := func(kind string) map[string]any { return map[string]any{"type": "array", "items": prop(kind)} }
	schema := map[string]any{"type": "object", "properties": map[string]any{
		"n": prop("integer"), "f": prop("number"), "b": prop("boolean"), "s": prop("string"),
		"o": prop("object"), "l": list("string"), "ln": list("integer"), "any": map[string]any{},
	}}
	for _, c := range []struct {
		name string
		in   map[string]any
		want map[string]any // nil: refused
	}{
		{"a quoted number", map[string]any{"n": "5", "f": " 2.5 "}, map[string]any{"n": 5.0, "f": 2.5}},
		{"a quoted flag", map[string]any{"b": "True"}, map[string]any{"b": true}},
		{"a quoted no", map[string]any{"b": "false"}, map[string]any{"b": false}},
		{"a phone number as a number", map[string]any{"s": 5491122334455.0}, map[string]any{"s": "5491122334455"}},
		{"a number and a flag as text", map[string]any{"s": true, "any": 1.0}, map[string]any{"s": "true", "any": 1.0}},
		{"a native int as text", map[string]any{"s": 7}, map[string]any{"s": "7"}},
		{"a list written as text", map[string]any{"l": `["a","b"]`}, map[string]any{"l": []any{"a", "b"}}},
		{"an object written as text", map[string]any{"o": `{"k":1}`}, map[string]any{"o": map[string]any{"k": 1.0}}},
		{"one thing for a list", map[string]any{"l": "a"}, map[string]any{"l": []any{"a"}}},
		{"items of the wrong type", map[string]any{"l": []any{1.0, "b"}, "ln": "[\"3\"]"}, map[string]any{"l": []any{"1", "b"}, "ln": []any{3.0}}},
		{"nothing for a number", map[string]any{"n": "", "b": "", "s": ""}, map[string]any{"s": ""}},
		{"already right", map[string]any{"n": 5.0, "s": "x", "l": []any{"a"}}, map[string]any{"n": 5.0, "s": "x", "l": []any{"a"}}},
		{"a word for a number", map[string]any{"n": "five"}, nil},
		{"part of a number", map[string]any{"n": "5.5"}, nil},
		{"no number at all", map[string]any{"f": "NaN"}, nil},
		{"a word for a flag", map[string]any{"b": "maybe"}, nil},
		{"more digits than a number holds", map[string]any{"s": 1e300}, nil},
		{"half a list", map[string]any{"l": `["a",`}, nil},
		{"an item that cannot be one", map[string]any{"ln": []any{1.0, "x"}}, nil},
		{"an object for text", map[string]any{"s": map[string]any{"k": 1.0}}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got map[string]any
			r := NewRegistry(nil, nil)
			r.Register(argTool{"t", schema, &got})
			before, _ := json.Marshal(c.in)
			res := r.Execute(context.Background(), "t", c.in)
			if res.IsError != (c.want == nil) {
				t.Fatalf("result = %+v", res)
			}
			if c.want != nil && !reflect.DeepEqual(got, c.want) {
				t.Errorf("the tool was given %#v, want %#v", got, c.want)
			}
			// The call as the model wrote it is part of the history, and the
			// history is the cached part of every later request.
			if after, _ := json.Marshal(c.in); string(after) != string(before) {
				t.Errorf("the model's own call was rewritten: %s to %s", before, after)
			}
		})
	}
}
