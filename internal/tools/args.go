package tools

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Forwards marks a tool that hands its arguments on to somebody else's code,
// an MCP server. An argument its schema does not declare is then the server's
// to judge, unless the schema says that there are no others, or lists some and
// the model was never shown them.
type Forwards struct{}

func (Forwards) forwardsArgs() {}

// unknownArgs are the arguments a call carries that its tool does not take, in
// name order. A tool reads the arguments it knows and never sees the rest, so
// phone_call with a delay_seconds that should have been after_seconds rang at
// once, and the model was told that the call had been placed as it asked. A
// null or an empty value asks for nothing and is no reason to stop.
func unknownArgs(tool Tool, schema, args map[string]any) []string {
	props, ok := schema["properties"].(map[string]any)
	if extra, stated := schema["additionalProperties"]; stated {
		if allowed, _ := extra.(bool); allowed || extra != false {
			return nil
		}
	} else if _, forwards := tool.(interface{ forwardsArgs() }); forwards && (deferredTo(tool) == "" || len(props) == 0) {
		return nil
	}
	if !ok || declaredElsewhere(schema) {
		return nil
	}
	var unknown []string
	for name, value := range args {
		if _, declared := props[name]; !declared && !asksNothing(value) {
			unknown = append(unknown, name)
		}
	}
	slices.Sort(unknown)
	return unknown
}

// declaredElsewhere reports whether a schema names arguments in other places
// than its properties, as one made of alternatives does.
func declaredElsewhere(schema map[string]any) bool {
	return slices.ContainsFunc([]string{"$ref", "allOf", "anyOf", "if", "oneOf", "patternProperties"},
		func(keyword string) bool { return schema[keyword] != nil })
}

// remarks are what a model adds to say why it makes a call. They ask for
// nothing, so a command is not refused over its description.
var remarks = []string{"comment", "description", "explanation", "purpose", "rationale", "reason", "reasoning", "thought"}

func onlyRemarks(unknown []string) bool {
	return !slices.ContainsFunc(unknown, func(name string) bool { return !slices.Contains(remarks, name) })
}

func asksNothing(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// doesNotTake tells a model that guessed an argument what there is instead.
func doesNotTake(name string, unknown []string, schema map[string]any) string {
	props, _ := schema["properties"].(map[string]any)
	takes := strings.Join(slices.Sorted(maps.Keys(props)), ", ")
	if takes == "" {
		takes = "no arguments"
	}
	return fmt.Sprintf("%s has no argument called %s (it takes %s)", name, strings.Join(unknown, " or "), takes)
}

// unseen is the schema of a tool that the model was not offered, for the
// refusal of a call to it: what was wrong is of little use without it.
func unseen(tool Tool, schema map[string]any) string {
	if deferredTo(tool) == "" {
		return ""
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	return "\nIts arguments: " + string(data)
}

// fitArgs returns args with each value that its schema would refuse for its
// type put into that type, where the value says the same thing in both: "5" is
// a number, "true" a boolean, and one thing a list of one. Smaller models
// quote everything, and a refusal costs the turn another call for a comma.
// What cannot be converted without loss is left as it was, to be refused.
//
// It never writes to args. Those belong to the message the model wrote, which
// goes back to it in every later request and has to stay byte for byte what it
// was for the prompt cache to match.
func fitArgs(schema, args map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	fitted := maps.Clone(args)
	for name, value := range args {
		spec, ok := props[name].(map[string]any)
		if !ok || value == nil {
			continue
		}
		if want, _ := spec["type"].(string); value == "" && want != "string" && want != "" {
			delete(fitted, name) // no number, list or flag was given
			continue
		}
		fitted[name] = fit(spec, value)
	}
	return fitted
}

// maxExact is the largest whole number a JSON number is sure to carry exactly.
const maxExact = 1 << 53

// fit puts one value into the type its schema asks for, or returns it as it is.
func fit(spec map[string]any, value any) any {
	want, _ := spec["type"].(string)
	if list, ok := value.([]any); ok && want == "array" {
		return fitItems(spec, list)
	}
	if want == "" || typeMatches(want, value) {
		return value
	}
	switch want {
	case "integer", "number":
		return fitNumber(want, value)
	case "boolean":
		return fitBoolean(value)
	case "string":
		return fitString(value)
	case "array", "object":
		return fitStructure(spec, want, value)
	}
	return value
}

// fitItems fits what is in a list, where the schema says what that is.
func fitItems(spec map[string]any, list []any) []any {
	items, _ := spec["items"].(map[string]any)
	if items == nil {
		return list
	}
	out := make([]any, len(list))
	for i, item := range list {
		out[i] = fit(items, item)
	}
	return out
}

func fitNumber(want string, value any) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || !typeMatches(want, n) {
		return value
	}
	return n
}

func fitBoolean(value any) any {
	text, _ := value.(string)
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "true":
		return true
	case "false":
		return false
	}
	return value
}

func fitString(value any) any {
	switch v := value.(type) {
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case float64:
		if math.Abs(v) <= maxExact {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	return value
}

// fitStructure reads a list or an object that was written as text, and makes one
// thing a list of one.
func fitStructure(spec map[string]any, want string, value any) any {
	text, isText := value.(string)
	text = strings.TrimSpace(text)
	var parsed any
	if isText && json.Unmarshal([]byte(text), &parsed) == nil && typeMatches(want, parsed) {
		return fit(spec, parsed)
	}
	items, _ := spec["items"].(map[string]any)
	kind, _ := items["type"].(string)
	// Half a list is not a list of one.
	if want != "array" || kind == "" || kind == "array" || !typeMatches(kind, value) || strings.HasPrefix(text, "[") {
		return value
	}
	return []any{value}
}
