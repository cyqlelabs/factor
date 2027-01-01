package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// world is what the gateway under test talks to: a chat in which one person
// writes once, and a model that starts a background job for them and then
// thinks until it is cut off.
type world struct {
	mu       sync.Mutex
	asked    bool
	sent     []string
	told     []string // the last message of each request the model got
	thinking chan struct{}
}

func (w *world) telegram(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/getUpdates") && !w.asked:
		w.asked = true
		_, _ = rw.Write([]byte(`{"ok":true,"result":[{"update_id":1,"message":{"message_id":1,` +
			`"from":{"id":1,"first_name":"U"},"chat":{"id":1,"type":"private"},"text":"back up the photos and plan the trip"}}]}`))
		return
	case strings.HasSuffix(r.URL.Path, "/getUpdates"):
		time.Sleep(20 * time.Millisecond)
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.sent = append(w.sent, body.Text)
	}
	_, _ = rw.Write([]byte(`{"ok":true,"result":[]}`))
}

func (w *world) model(rw http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &body); err != nil || len(body.Messages) == 0 {
		rw.WriteHeader(http.StatusOK)
		return
	}
	last := body.Messages[len(body.Messages)-1]
	w.mu.Lock()
	w.told = append(w.told, last.Content)
	w.mu.Unlock()

	message := map[string]any{"role": "assistant"}
	switch {
	case strings.Contains(last.Content, "the restart cut you off"):
		message["content"] = "here is the plan"
	case strings.Contains(last.Content, "Background job"):
		message["content"] = "the backup was cut off"
	case last.Role == "tool":
		close(w.thinking)
		<-r.Context().Done()
		return
	default:
		args, _ := json.Marshal(map[string]any{"kind": "exec", "description": "photo backup", "payload": slowCommand})
		message["tool_calls"] = []any{map[string]any{"id": "c1", "type": "function",
			"function": map[string]any{"name": "job_start", "arguments": string(args)}}}
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": "stop"}}})
}

func (w *world) answers() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.sent, "\n")
}

const slowCommand = "sleep 60"

// An upgrade lands while a turn is under way that takes longer than a reload
// waits, with a background job running behind it. The gateway that comes up
// answers the message and says what became of the job, and the person in the
// chat writes nothing for it.
func TestWhatAReloadCutsOffIsFinishedByTheNextGateway(t *testing.T) {
	requireSighup(t)
	fastSettle(t)
	settleTimeout = 200 * time.Millisecond

	w := &world{thinking: make(chan struct{})}
	tg := httptest.NewServer(http.HandlerFunc(w.telegram))
	t.Cleanup(tg.Close)
	llm := httptest.NewServer(http.HandlerFunc(w.model))
	t.Cleanup(llm.Close)

	cfg, path := gatewayConfig(t)
	cfg.Provider.Type = "openai"
	cfg.Provider.APIBase = llm.URL
	cfg.Provider.Model = "test-model"
	cfg.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(fmt.Sprintf(`{"token":"test-token","api_base":%q,"allow_from":["1"]}`, tg.URL)),
	}
	if err := os.WriteFile(path, mustJSON(t, cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := relaunch
	relaunch = func() error { return nil }
	t.Cleanup(func() { relaunch = prev })

	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))
	start := func() chan error {
		ended := make(chan error, 1)
		go func() { ended <- Run(path) }()
		if waitForHealth(t, healthURL, 20*time.Second) == nil {
			t.Fatal("gateway never served /health")
		}
		return ended
	}
	wait := func(ended chan error) {
		select {
		case err := <-ended:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the gateway did not end")
		}
	}

	first := start()
	select {
	case <-w.thinking:
	case <-time.After(20 * time.Second):
		t.Fatal("the model was never asked")
	}
	hangupSelf(t)
	wait(first)
	if got := w.answers(); got != "" {
		t.Errorf("the gateway that was going said %q", got)
	}

	second := start()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got := w.answers()
		if strings.Contains(got, "here is the plan") && strings.Contains(got, "the backup was cut off") {
			break
		}
		if time.Now().After(deadline) {
			w.mu.Lock()
			defer w.mu.Unlock()
			t.Fatalf("after the restart the chat has %q; the model was told:\n%s", got, strings.Join(w.told, "\n---\n"))
		}
	}
	stopSelf(t)
	wait(second)
	if got := w.answers(); strings.Count(got, "here is the plan") != 1 {
		t.Errorf("the answer was given more than once: %q", got)
	}
}
