package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sseServer answers with the given events as a server-sent event stream,
// flushing after each so the client reads them as they would arrive live.
func sseServer(t *testing.T, events ...string) (*httptest.Server, *bodyCapture) {
	t.Helper()
	capture := &bodyCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture.record(t, r)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

// deltas collects streamed text safely.
type deltas struct {
	mu  sync.Mutex
	got []TextDelta
}

func (d *deltas) add(x TextDelta) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, x)
}

func (d *deltas) text() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var b strings.Builder
	for _, x := range d.got {
		b.WriteString(x.Text)
	}
	return b.String()
}

func oaEvent(data string) string { return "data: " + data + "\n\n" }

func TestOpenAIStreamsTextAndAssemblesTheReply(t *testing.T) {
	srv, capture := sseServer(t,
		": OPENROUTER PROCESSING\n\n",
		oaEvent(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`),
		oaEvent(`{"choices":[{"delta":{"content":"Hola. "}}]}`),
		oaEvent(`{"choices":[{"delta":{"content":"¿Qué tal?"}}]}`),
		oaEvent(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		oaEvent(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}}}`),
		oaEvent(`[DONE]`),
	)
	var got deltas
	resp, err := NewOpenAI(srv.URL, "k", "m").Chat(context.Background(), &Request{
		Messages: []Message{{Role: "user", Content: "hi"}},
		Stream:   got.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Hola. ¿Qué tal?" || resp.FinishReason != "stop" {
		t.Errorf("resp = %+v", resp)
	}
	if got.text() != "Hola. ¿Qué tal?" {
		t.Errorf("streamed %q", got.text())
	}
	if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 5 || resp.Usage.CacheReadTokens != 4 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	body := capture.get()
	if body["stream"] != true {
		t.Errorf("stream flag not sent: %v", body["stream"])
	}
	if opts, _ := body["stream_options"].(map[string]any); opts["include_usage"] != true {
		t.Errorf("usage not asked for: %v", body["stream_options"])
	}
}

func TestOpenAIStreamAssemblesToolCallsFromFragments(t *testing.T) {
	srv, _ := sseServer(t,
		oaEvent(`{"choices":[{"delta":{"content":"Let me look."}}]}`),
		oaEvent(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`),
		oaEvent(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a\"}"}}]}}]}`),
		oaEvent(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"broken","arguments":"{nope"}}]}}]}`),
		oaEvent(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
		oaEvent(`[DONE]`),
	)
	var got deltas
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{Stream: got.add})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("calls = %+v", resp.ToolCalls)
	}
	first := resp.ToolCalls[0]
	if first.ID != "c1" || first.Name != "read_file" || first.Args["path"] != "a" || first.Malformed {
		t.Errorf("first call = %+v", first)
	}
	if !resp.ToolCalls[1].Malformed {
		t.Error("undecodable arguments must be marked malformed")
	}
	if got.text() != "Let me look." || resp.Content != "Let me look." {
		t.Errorf("narration streamed %q, content %q", got.text(), resp.Content)
	}
}

func TestOpenAIStreamHoldsBackAThinkBlock(t *testing.T) {
	srv, _ := sseServer(t,
		oaEvent(`{"choices":[{"delta":{"content":"<thi"}}]}`),
		oaEvent(`{"choices":[{"delta":{"content":"nk>planning</th"}}]}`),
		oaEvent(`{"choices":[{"delta":{"content":"ink>  Ready."}}]}`),
		oaEvent(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
	)
	var got deltas
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{Stream: got.add})
	if err != nil {
		t.Fatal(err)
	}
	if got.text() != "Ready." || resp.Content != "Ready." {
		t.Errorf("streamed %q, content %q", got.text(), resp.Content)
	}
}

func TestOpenAIStreamKeepsReasoningPrivateButAnswersFromIt(t *testing.T) {
	srv, _ := sseServer(t,
		oaEvent(`{"choices":[{"delta":{"reasoning":"The answer is "}}]}`),
		oaEvent(`{"choices":[{"delta":{"reasoning_content":"forty-two."}}]}`),
		oaEvent(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		oaEvent(`[DONE]`),
	)
	var got deltas
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{Stream: got.add})
	if err != nil {
		t.Fatal(err)
	}
	if got.text() != "" {
		t.Errorf("reasoning was streamed: %q", got.text())
	}
	if resp.Content != "The answer is forty-two." {
		t.Errorf("content = %q", resp.Content)
	}
}

func TestOpenAIStreamCutShortIsANetworkFailure(t *testing.T) {
	srv, _ := sseServer(t, oaEvent(`{"choices":[{"delta":{"content":"Half a sen"}}]}`))
	_, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	apiErr := wantAPIError(t, err)
	if apiErr.Reason != ReasonNetwork || !errors.Is(err, errTruncated) {
		t.Errorf("err = %v", err)
	}
}

func TestOpenAIStreamErrorMidReplyIsClassifiedByItsCode(t *testing.T) {
	srv, _ := sseServer(t,
		oaEvent(`{"choices":[{"delta":{"content":"Hi"}}]}`),
		oaEvent(`{"error":{"code":429,"message":"Rate limit exceeded upstream"},"choices":[{"delta":{},"finish_reason":"error"}]}`),
	)
	_, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	if apiErr := wantAPIError(t, err); apiErr.Reason != ReasonRateLimit {
		t.Errorf("reason = %v", apiErr.Reason)
	}
}

func TestOpenAIStreamFinishReasonErrorFails(t *testing.T) {
	srv, _ := sseServer(t, oaEvent(`{"choices":[{"delta":{},"finish_reason":"error"}]}`))
	_, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	if apiErr := wantAPIError(t, err); apiErr.Reason != ReasonUnknown {
		t.Errorf("reason = %v", apiErr.Reason)
	}
}

func TestOpenAIStreamSkipsUnreadableEvents(t *testing.T) {
	srv, _ := sseServer(t,
		oaEvent(`not json`),
		oaEvent(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`),
	)
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	if err != nil || resp.Content != "ok" {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
}

func TestOpenAIServerIgnoringStreamStillFeedsTheStream(t *testing.T) {
	srv := jsonServer(t, 200, `{"choices":[{"message":{"content":"whole"},"finish_reason":"stop"}]}`)
	var got deltas
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{Stream: got.add})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "whole" || got.text() != "whole" {
		t.Errorf("content %q, streamed %q", resp.Content, got.text())
	}
}

func TestOpenAIStreamOptionsRefusedAreDroppedAndRemembered(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := &bodyCapture{}
		c.record(t, r)
		mu.Lock()
		bodies = append(bodies, c.get())
		mu.Unlock()
		if _, has := c.get()["stream_options"]; has {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":"Unrecognized request argument supplied: stream_options"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, oaEvent(`{"choices":[{"delta":{"content":"fine"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	p := NewOpenAI(srv.URL, "", "m")
	for range 2 {
		resp, err := p.Chat(context.Background(), &Request{})
		if err != nil || resp.Content != "fine" {
			t.Fatalf("resp = %+v, err = %v", resp, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Errorf("requests = %d, want 3 (refused, retried, then remembered)", len(bodies))
	}
}

func TestOpenAIStreamingCanBeSwitchedOff(t *testing.T) {
	capture := &bodyCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture.record(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p := NewOpenAI(srv.URL, "", "m")
	p.SetStreaming(false)
	if _, err := p.Chat(context.Background(), &Request{}); err != nil {
		t.Fatal(err)
	}
	if _, has := capture.get()["stream"]; has {
		t.Error("stream flag sent with streaming off")
	}
}

func TestStreamThatStallsMidReplyIsATimeout(t *testing.T) {
	old := stallAfterLocal
	stallAfterLocal = 50 * time.Millisecond
	defer func() { stallAfterLocal = old }()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, oaEvent(`{"choices":[{"delta":{"content":"Starting"}}]}`))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	_, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	apiErr := wantAPIError(t, err)
	if apiErr.Reason != ReasonTimeout || !errors.Is(err, errStalled) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("stall took %v to notice", time.Since(start))
	}
}

func TestStreamSilentBeforeItsFirstTokenIsNotAStall(t *testing.T) {
	old := stallAfterLocal
	stallAfterLocal = 30 * time.Millisecond
	defer func() { stallAfterLocal = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond) // a model thinking in silence
		_, _ = io.WriteString(w, oaEvent(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	resp, err := NewOpenAI(srv.URL, "", "m").Chat(context.Background(), &Request{})
	if err != nil || resp.Content != "done" {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
}

func anthEventLine(kind, data string) string {
	return "event: " + kind + "\ndata: " + data + "\n\n"
}

func TestAnthropicStreamsTextToolsAndUsage(t *testing.T) {
	srv, capture := sseServer(t,
		anthEventLine("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":1}}}`),
		anthEventLine("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`),
		anthEventLine("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		anthEventLine("ping", `{"type":"ping"}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Checking "}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"now."}}`),
		anthEventLine("content_block_stop", `{"type":"content_block_stop","index":1}`),
		anthEventLine("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t1","name":"exec","input":{}}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":"}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`),
		anthEventLine("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"t2","name":"noargs","input":{}}}`),
		anthEventLine("content_block_start", `{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"t3","name":"bad","input":{}}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{oops"}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":9,"delta":{"type":"text_delta","text":"orphan"}}`),
		anthEventLine("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}`),
		anthEventLine("message_stop", `{"type":"message_stop"}`),
	)
	var got deltas
	resp, err := NewAnthropic(srv.URL, "k", "claude").Chat(context.Background(), &Request{
		Messages: []Message{{Role: "user", Content: "list"}},
		Stream:   got.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.text() != "Checking now." || resp.Content != "Checking now." {
		t.Errorf("streamed %q, content %q", got.text(), resp.Content)
	}
	if len(resp.ToolCalls) != 3 || resp.ToolCalls[0].Args["cmd"] != "ls" || resp.ToolCalls[0].ID != "t1" {
		t.Fatalf("calls = %+v", resp.ToolCalls)
	}
	if resp.ToolCalls[1].Args == nil || resp.ToolCalls[1].Malformed {
		t.Errorf("a call with no input = %+v", resp.ToolCalls[1])
	}
	if !resp.ToolCalls[2].Malformed {
		t.Error("undecodable input must be marked malformed")
	}
	u := resp.Usage
	if u.PromptTokens != 105 || u.CacheReadTokens != 90 || u.CacheWriteTokens != 5 || u.CompletionTokens != 42 {
		t.Errorf("usage = %+v", u)
	}
	if resp.FinishReason != "tool_use" {
		t.Errorf("finish = %q", resp.FinishReason)
	}
	if capture.get()["stream"] != true {
		t.Error("stream flag not sent")
	}
}

func TestAnthropicStreamTextInTheOpeningBlock(t *testing.T) {
	srv, _ := sseServer(t,
		anthEventLine("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Hi"}}`),
		anthEventLine("message_stop", `{"type":"message_stop"}`),
	)
	var got deltas
	resp, err := NewAnthropic(srv.URL, "k", "c").Chat(context.Background(), &Request{Stream: got.add})
	if err != nil || resp.Content != "Hi" || got.text() != "Hi" {
		t.Fatalf("resp = %+v, streamed %q, err = %v", resp, got.text(), err)
	}
}

func TestAnthropicStreamErrorsAreClassifiedByType(t *testing.T) {
	cases := map[string]Reason{
		"overloaded_error": ReasonOverloaded,
		"rate_limit_error": ReasonRateLimit,
		"mystery_error":    ReasonUnknown,
	}
	for kind, want := range cases {
		t.Run(kind, func(t *testing.T) {
			srv, _ := sseServer(t,
				anthEventLine("message_start", `{"type":"message_start","message":{"usage":{}}}`),
				anthEventLine("error", fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"no"}}`, kind)),
			)
			_, err := NewAnthropic(srv.URL, "k", "c").Chat(context.Background(), &Request{})
			if got := wantAPIError(t, err).Reason; got != want {
				t.Errorf("reason = %v, want %v", got, want)
			}
		})
	}
}

func TestAnthropicStreamWithoutMessageStopIsTruncated(t *testing.T) {
	srv, _ := sseServer(t,
		anthEventLine("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		anthEventLine("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cut"}}`),
		"data: not json\n\n",
	)
	_, err := NewAnthropic(srv.URL, "k", "c").Chat(context.Background(), &Request{})
	if apiErr := wantAPIError(t, err); apiErr.Reason != ReasonNetwork || !errors.Is(err, errTruncated) {
		t.Errorf("err = %v", err)
	}
}

func TestAnthropicServerIgnoringStreamStillFeedsTheStream(t *testing.T) {
	srv := jsonServer(t, 200, `{"content":[{"type":"text","text":"whole"}],"stop_reason":"end_turn"}`)
	var got deltas
	p := NewAnthropic(srv.URL, "k", "c")
	p.SetStreaming(false)
	resp, err := p.Chat(context.Background(), &Request{Stream: got.add})
	if err != nil || resp.Content != "whole" || got.text() != "whole" {
		t.Fatalf("resp = %+v, streamed %q, err = %v", resp, got.text(), err)
	}
}

func TestAnthropicRateLimitCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error"}}`)
	}))
	defer srv.Close()
	_, err := NewAnthropic(srv.URL, "k", "c").Chat(context.Background(), &Request{})
	apiErr := wantAPIError(t, err)
	if apiErr.Reason != ReasonRateLimit || apiErr.RetryAfter != 7*time.Second {
		t.Errorf("err = %+v", apiErr)
	}
}

func TestRetryAfterForms(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{"none", http.Header{}, 0},
		{"nil", nil, 0},
		{"seconds", http.Header{"Retry-After": {"3"}}, 3 * time.Second},
		{"fractional", http.Header{"Retry-After": {"1.5"}}, 1500 * time.Millisecond},
		{"zero", http.Header{"Retry-After": {"0"}}, 0},
		{"milliseconds win", http.Header{"Retry-After": {"9"}, "Retry-After-Ms": {"250"}}, 250 * time.Millisecond},
		{"bad milliseconds fall back", http.Header{"Retry-After": {"2"}, "Retry-After-Ms": {"x"}}, 2 * time.Second},
		{"date", http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}}, 30 * time.Second},
		{"past date", http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}, 0},
		{"garbage", http.Header{"Retry-After": {"soon"}}, 0},
		{"capped", http.Header{"Retry-After": {"86400"}}, maxRetryAfter},
	}
	for _, c := range cases {
		if got := retryAfter(c.header, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestChainWaitsOutAServerStatedRetryAfter(t *testing.T) {
	limited := &scriptedProvider{name: "limited", fn: func(call int) (*Response, error) {
		if call == 1 {
			return nil, &APIError{Provider: "limited", Reason: ReasonRateLimit, RetryAfter: 5 * time.Second}
		}
		return &Response{Content: "ok"}, nil
	}}
	chain := NewChain([]Provider{limited}, 2, time.Second)
	now := time.Unix(1000, 0)
	chain.now = func() time.Time { return now }
	var slept []time.Duration
	chain.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}
	resp, err := chain.Chat(context.Background(), &Request{})
	if err != nil || resp.Content != "ok" {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Errorf("slept %v, want one wait of the 5s the server asked for", slept)
	}
	if limited.calls != 2 {
		t.Errorf("calls = %d, want 2", limited.calls)
	}
}

func TestChainGivesUpWhenEveryServerAsksForTooLong(t *testing.T) {
	limited := &scriptedProvider{name: "limited", fn: func(int) (*Response, error) {
		return nil, &APIError{Provider: "limited", Reason: ReasonRateLimit, RetryAfter: time.Minute}
	}}
	chain := NewChain([]Provider{limited}, 2, time.Second)
	chain.sleep = func(context.Context, time.Duration) error {
		t.Error("slept although the server asked for longer than a turn waits")
		return nil
	}
	_, err := chain.Chat(context.Background(), &Request{})
	if apiErr := wantAPIError(t, err); apiErr.Reason != ReasonRateLimit {
		t.Errorf("err = %v", err)
	}
	if limited.calls != 1 {
		t.Errorf("calls = %d, want 1", limited.calls)
	}
}

func TestChainServerWaitIsZeroWhileAnyCandidateIsFree(t *testing.T) {
	limited := &scriptedProvider{name: "limited", fn: func(int) (*Response, error) {
		return nil, &APIError{Provider: "limited", Reason: ReasonRateLimit, RetryAfter: time.Minute}
	}}
	free := &scriptedProvider{name: "free", fn: func(int) (*Response, error) {
		return &Response{Content: "from the free one"}, nil
	}}
	chain := fastChain(limited, free)
	resp, err := chain.Chat(context.Background(), &Request{})
	if err != nil || resp.Content != "from the free one" {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	if w := chain.serverWait(); w != 0 {
		t.Errorf("serverWait = %v with a free candidate", w)
	}
}

func TestChainStampsEachAttemptOnTheStream(t *testing.T) {
	first := &scriptedProvider{name: "first", fn: func(int) (*Response, error) {
		return nil, &APIError{Provider: "first", Reason: ReasonOverloaded}
	}}
	var seen []TextDelta
	second := &scriptedProvider{name: "second", fn: func(int) (*Response, error) {
		return &Response{Content: "ok"}, nil
	}}
	first.onReq = func(r *Request) { r.emit("from first") }
	second.onReq = func(r *Request) { r.emit("from second") }
	_, err := fastChain(first, second).Chat(context.Background(), &Request{Stream: func(d TextDelta) { seen = append(seen, d) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0].Attempt != 0 || seen[1].Attempt != 1 || seen[1].Text != "from second" {
		t.Errorf("deltas = %+v", seen)
	}
}

func TestRequestAttemptWithoutStreamIsTheSameRequest(t *testing.T) {
	r := &Request{}
	if r.attempt(3) != r {
		t.Error("an unstreamed request must not be copied")
	}
	var nilReq *Request
	if nilReq.attempt(1) != nil {
		t.Error("nil stays nil")
	}
	nilReq.emit("x") // must not panic
}

func TestThinkFilter(t *testing.T) {
	cases := []struct {
		name   string
		pieces []string
		want   string
	}{
		{"plain", []string{"Hello", " there"}, "Hello there"},
		{"leading space kept", []string{"  Hi"}, "  Hi"},
		{"whitespace only waits", []string{"  ", "\n", "Yes"}, "  \nYes"},
		{"think block", []string{"<think>a", "b</think>", " Done"}, "Done"},
		{"split tags", []string{"<", "th", "ink>x</", "think>\nOk"}, "Ok"},
		{"stray close", []string{"</think> Answer"}, "Answer"},
		{"never closed", []string{"<think>forever"}, ""},
		{"lookalike", []string{"<thin", "g>"}, "<thing>"},
		{"tag later is text", []string{"Use <think>", " tags"}, "Use <think> tags"},
	}
	for _, c := range cases {
		var f thinkFilter
		var b strings.Builder
		for _, p := range c.pieces {
			b.WriteString(f.feed(p))
		}
		if b.String() != c.want {
			t.Errorf("%s: got %q, want %q", c.name, b.String(), c.want)
		}
	}
}

func TestReadSSEHandlesMultilineDataAndAMissingFinalBlank(t *testing.T) {
	var events []string
	err := readSSE(strings.NewReader("event: a\ndata: one\ndata: two\n\n\n: comment\ndata: last"), func(e, d string) error {
		events = append(events, e+"|"+d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0] != "a|one\ntwo" || events[1] != "|last" {
		t.Errorf("events = %q", events)
	}
}

func TestReadSSERefusesAnOversizedEvent(t *testing.T) {
	big := "data: " + strings.Repeat("x", maxEventBytes+1) + "\n\n"
	err := readSSE(strings.NewReader(big), func(string, string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "passed") {
		t.Errorf("err = %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestReadSSEReportsReadErrors(t *testing.T) {
	if err := readSSE(failingReader{}, func(string, string) error { return nil }); err == nil {
		t.Error("want the read error")
	}
}

func TestLoopbackBase(t *testing.T) {
	for base, want := range map[string]bool{
		"http://127.0.0.1:11434/v1":    true,
		"http://localhost:1234/v1":     true,
		"http://[::1]:8080/v1":         true,
		"https://openrouter.ai/api/v1": false,
		"http://192.168.1.4:11434/v1":  false,
		"::not a url":                  false,
	} {
		if got := loopbackBase(base); got != want {
			t.Errorf("%s: %v, want %v", base, got, want)
		}
	}
}

func TestProviderTransportIsSharedAndFollowsTheDefault(t *testing.T) {
	a := providerTransport()
	if b := providerTransport(); a != b {
		t.Error("the transport must be shared")
	}
	tr, ok := a.(*http.Transport)
	if !ok || tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != pingAfterSilence || tr.IdleConnTimeout != idleConnTimeout {
		t.Fatalf("transport = %#v", a)
	}
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = old.(*http.Transport).Clone()
	if providerTransport() == a {
		t.Error("a replaced default must be picked up")
	}
	custom := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("x") })
	http.DefaultTransport = custom
	if got := providerTransport(); fmt.Sprintf("%p", got) != fmt.Sprintf("%p", custom) {
		t.Error("a default that is not an *http.Transport is used as is")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWarmOpensAConnectionWithoutCredentials(t *testing.T) {
	var mu sync.Mutex
	var method, path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		method, path, auth = r.Method, r.URL.Path, r.Header.Get("Authorization")+r.Header.Get("x-api-key")
		mu.Unlock()
		w.WriteHeader(405)
	}))
	defer srv.Close()
	// httptest listens on loopback, which warm skips; point a client at it
	// through a base that does not look local.
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		r.URL.Scheme = "http"
		return http.DefaultTransport.RoundTrip(r)
	})}
	warm(context.Background(), client, "https://api.example.com/v1/")
	mu.Lock()
	defer mu.Unlock()
	if method != http.MethodHead || path != "/v1/models" || auth != "" {
		t.Errorf("warm sent %s %s auth=%q", method, path, auth)
	}
}

func TestWarmSkipsLoopbackAndNothing(t *testing.T) {
	called := false
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unreachable")
	})}
	warm(context.Background(), client, "http://127.0.0.1:11434/v1")
	warm(context.Background(), nil, "https://api.example.com")
	warm(context.Background(), client, "")
	if called {
		t.Error("loopback or empty bases must not be warmed")
	}
	warm(context.Background(), client, "https://api.example.com") // a failure is silent
	warm(context.Background(), client, "https://bad host/")       // so is an unbuildable URL
}

func TestChainWarmsTheFirstCandidateThatIsNotCooling(t *testing.T) {
	a := &warmProvider{scriptedProvider: scriptedProvider{name: "a"}}
	b := &warmProvider{scriptedProvider: scriptedProvider{name: "b"}}
	chain := fastChain(a, b)
	chain.cooldown["a"] = chain.now().Add(time.Hour)
	chain.Warm(context.Background())
	if a.warmed || !b.warmed {
		t.Errorf("warmed a=%v b=%v", a.warmed, b.warmed)
	}
	NewChain(nil, 0, time.Second).Warm(context.Background()) // nothing to warm
}

type warmProvider struct {
	scriptedProvider
	warmed bool
}

func (w *warmProvider) Warm(context.Context) { w.warmed = true }

func TestProvidersWarmTheirOwnBase(t *testing.T) {
	// Loopback bases are skipped, so these only prove the methods exist and
	// do not reach out.
	NewOpenAI("http://127.0.0.1:1/v1", "", "m").Warm(context.Background())
	NewAnthropic("http://127.0.0.1:1", "k", "c").Warm(context.Background())
}
