//go:build e2e && linux

package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// model is the provider, on the OpenAI wire. A test writes what it thinks as a
// function of what it was asked.
type model struct {
	*httptest.Server
	think func(asked) answer

	mu    sync.Mutex
	asked []asked
}

// asked is one request: everything the model was told, and what it may use.
type asked struct {
	context string // every message before the one being answered
	told    string // the one being answered, with what Factor puts beside it
	result  bool   // told is what a tool returned
	tools   []string
}

func (a asked) says(part string) bool { return !a.result && strings.Contains(a.told, part) }

// answer is a reply, a tool call, or a provider that is down.
type answer struct {
	text string
	tool string
	args map[string]any
	down bool
}

func say(text string) answer { return answer{text: text} }

func use(tool string, args map[string]any) answer { return answer{tool: tool, args: args} }

var broken = answer{down: true}

func newModel(t *testing.T, think func(asked) answer) *model {
	m := &model{think: think}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *model) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Stream bool `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		http.Error(w, "not a chat request", http.StatusBadRequest)
		return
	}
	var a asked
	for _, msg := range req.Messages {
		text, _ := msg.Content.(string)
		a.context += a.told + "\n"
		a.told, a.result = text, msg.Role == "tool"
	}
	for _, tool := range req.Tools {
		a.tools = append(a.tools, tool.Function.Name)
	}
	m.mu.Lock()
	m.asked = append(m.asked, a)
	m.mu.Unlock()

	reply := m.think(a)
	if reply.down {
		http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
		return
	}
	message, finish := map[string]any{"role": "assistant", "content": reply.text}, "stop"
	if reply.tool != "" {
		args, _ := json.Marshal(reply.args)
		message["tool_calls"] = []any{map[string]any{"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": reply.tool, "arguments": string(args)}}}
		finish = "tool_calls"
	}
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": message, "finish_reason": finish}}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, choice := range []map[string]any{
		{"index": 0, "delta": message},
		{"index": 0, "delta": map[string]any{}, "finish_reason": finish},
	} {
		chunk, _ := json.Marshal(map[string]any{"choices": []any{choice}})
		_, _ = w.Write([]byte("data: " + string(chunk) + "\n\n"))
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

// when returns every request whose last message holds part.
func (m *model) when(part string) []asked {
	m.mu.Lock()
	defer m.mu.Unlock()
	var found []asked
	for _, a := range m.asked {
		if a.says(part) {
			found = append(found, a)
		}
	}
	return found
}

// once is the one request about part, which a test then reads.
func (m *model) once(t *testing.T, part string) asked {
	t.Helper()
	found := m.when(part)
	if len(found) != 1 {
		t.Fatalf("the model was asked about %q %d times, want once", part, len(found))
	}
	return found[0]
}

func (a asked) mayUse(tool string) bool { return slices.Contains(a.tools, tool) }
