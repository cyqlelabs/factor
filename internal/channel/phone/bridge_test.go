package phone

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/tools"
)

// unauthorizedServer answers every request with a 401: a server that is
// clearly there but refusing, which several probes have to treat as "present".
func unauthorizedServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type testBridge struct {
	*bridge
	url      string
	inbound  chan bus.InboundMessage
	turns    chan string
	said     chan string // the caller's own words in each
	sessions chan string
	newCalls chan bool
}

// newTestBridge starts a real bridge on a real loopback port; the tests drive
// it with a real HTTP client, because the wire format is the contract.
func newTestBridge(t *testing.T, run TurnFunc) *testBridge {
	t.Helper()
	tb := &testBridge{
		inbound:  make(chan bus.InboundMessage, 8),
		turns:    make(chan string, 8),
		said:     make(chan string, 8),
		sessions: make(chan string, 8),
		newCalls: make(chan bool, 8),
	}
	tb.bridge = newBridge("bridge-secret", "en", func(string) bool { return true },
		func(msg bus.InboundMessage) bool {
			tb.inbound <- msg
			return true
		})
	if run == nil {
		run = func(ctx context.Context, content, sessionKey, _, _ string, _ func(string)) (string, error) {
			tb.turns <- content
			tb.said <- channel.Said(ctx, content)
			tb.newCalls <- channel.NewCall(ctx)
			tb.sessions <- sessionKey
			return "the agent replied", nil
		}
	}
	tb.bindRunner(run)
	if err := tb.listen(0); err != nil {
		t.Fatal(err)
	}
	tb.serve()
	t.Cleanup(tb.shutdown)
	tb.url = fmt.Sprintf("http://127.0.0.1:%d", tb.port())
	return tb
}

func (tb *testBridge) post(t *testing.T, path string, body any, headers map[string]string) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, tb.url+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// chatBody is a minimal OpenAI chat-completions request, the shape Patter's
// custom-LLM adapter sends.
func chatBody(text string, stream bool) map[string]any {
	return map[string]any{
		"model":  "factor",
		"stream": stream,
		"messages": []map[string]string{
			{"role": "system", "content": "ignored: Factor builds its own prompt"},
			{"role": "user", "content": text},
		},
	}
}

// startCall registers a live call the way the voice shell does.
func (tb *testBridge) startCall(t *testing.T, callID, sessionID, from string) {
	t.Helper()
	resp := tb.post(t, "/internal/call-event", callEvent{
		Event: "call_started", CallID: callID, SessionID: sessionID,
		From: from, To: "+15550002222", Direction: directionInbound,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("call_started = HTTP %d", resp.StatusCode)
	}
}

func TestBridgeStreamsASpecShapedCompletion(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA1", "CA1", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("what is on my calendar", true),
		map[string]string{"X-Factor-Call-Id": "CA1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content type = %q, want text/event-stream", ct)
	}

	var events []string
	var assembled strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		payload, found := strings.CutPrefix(line, "data: ")
		if !found {
			t.Fatalf("frame %q is not an SSE data line", line)
		}
		events = append(events, payload)
		if payload == "[DONE]" {
			break
		}
		var chunk chatResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatalf("chunk %q is not JSON: %v", payload, err)
		}
		if chunk.Object != "chat.completion.chunk" || len(chunk.Choices) != 1 {
			t.Errorf("malformed chunk: %+v", chunk)
		}
		if chunk.Choices[0].Delta == nil {
			t.Fatalf("chunk %q has no delta", payload)
		}
		assembled.WriteString(chunk.Choices[0].Delta.Content)
	}
	if assembled.String() != "the agent replied" {
		t.Errorf("assembled stream = %q", assembled.String())
	}
	if len(events) == 0 || events[len(events)-1] != "[DONE]" {
		t.Errorf("stream did not terminate with [DONE]: %v", events)
	}
	if got := <-tb.sessions; got != "phone:+15550001111" {
		t.Errorf("session key = %q, want the caller's own", got)
	}
}

func TestBridgeAnswersNonStreamingRequests(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA2", "CA2", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("hello", false),
		map[string]string{"X-Factor-Call-Id": "CA2"})
	var parsed chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if parsed.Object != "chat.completion" || len(parsed.Choices) != 1 {
		t.Fatalf("response = %+v", parsed)
	}
	if parsed.Choices[0].Message == nil || parsed.Choices[0].Message.Content != "the agent replied" {
		t.Errorf("message = %+v", parsed.Choices[0].Message)
	}
	if parsed.Choices[0].FinishReason == nil || *parsed.Choices[0].FinishReason != "stop" {
		t.Errorf("finish reason = %v", parsed.Choices[0].FinishReason)
	}
}

func TestBridgeRejectsTheWrongBearer(t *testing.T) {
	tb := newTestBridge(t, nil)
	for _, header := range []string{"", "Bearer wrong", "bridge-secret"} {
		req, err := http.NewRequest(http.MethodPost, tb.url+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("Authorization %q = HTTP %d, want 401", header, resp.StatusCode)
		}
	}
}

// Barge-in: Patter aborts the in-flight request when the caller talks over the
// agent, and that has to reach the turn or the agent keeps thinking into a
// conversation that has moved on.
func TestBridgeCancellationReachesTheTurn(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan error, 1)
	tb := newTestBridge(t, func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
		close(started)
		<-ctx.Done()
		cancelled <- ctx.Err()
		return "", ctx.Err()
	})
	tb.startCall(t, "CA3", "CA3", "+15550001111")

	ctx, cancel := context.WithCancel(context.Background())
	raw, err := json.Marshal(chatBody("keep going", true))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tb.url+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Factor-Call-Id", "CA3")

	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never started")
	}
	cancel()
	select {
	case err := <-cancelled:
		if err == nil {
			t.Error("the turn was released without a cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hanging up did not cancel the turn")
	}
	<-done
}

func TestBridgeRefusesWorkItCannotDo(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA4", "CA4", "+15550001111")

	cases := []struct {
		name     string
		body     any
		headers  map[string]string
		wantCode int
	}{
		{"no user message", map[string]any{"messages": []map[string]string{{"role": "system", "content": "x"}}},
			map[string]string{"X-Factor-Call-Id": "CA4"}, http.StatusBadRequest},
		{"blank user message", chatBody("   ", false),
			map[string]string{"X-Factor-Call-Id": "CA4"}, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := tb.post(t, "/v1/chat/completions", c.body, c.headers).StatusCode; got != c.wantCode {
				t.Errorf("status = %d, want %d", got, c.wantCode)
			}
		})
	}

	t.Run("malformed json", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, tb.url+"/v1/chat/completions", strings.NewReader("{not json"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer bridge-secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", resp.StatusCode)
		}
	})
}

func TestBridgeWithoutACallerRefusesTheTurn(t *testing.T) {
	tb := newTestBridge(t, nil)
	resp := tb.post(t, "/v1/chat/completions", chatBody("who am i", false),
		map[string]string{"X-Factor-Call-Id": "unknown-call"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 when the caller cannot be identified", resp.StatusCode)
	}
}

func TestBridgeFallsBackToTheHeaderAndUserField(t *testing.T) {
	tb := newTestBridge(t, nil)

	tb.post(t, "/v1/chat/completions", chatBody("hi", false),
		map[string]string{"X-Factor-Call-Id": "no-such-call", "X-Factor-Caller": "+1 (555) 000-7777"})
	if got := <-tb.sessions; got != "phone:+15550007777" {
		t.Errorf("session key from the header = %q", got)
	}

	body := chatBody("hi again", false)
	body["user"] = "+15550008888"
	tb.post(t, "/v1/chat/completions", body, map[string]string{"X-Factor-Call-Id": "also-unknown"})
	if got := <-tb.sessions; got != "phone:+15550008888" {
		t.Errorf("session key from the user field = %q", got)
	}
}

// A request with no tag while exactly one call is live is that call. One tagged
// with a call nobody registered is a caller the shell turned away, and reading
// it as the only live call would answer a stranger as the owner.
func TestBridgeResolvesTheOnlyLiveCall(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA5", "session-5", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("what did we say yesterday?", false),
		map[string]string{"X-Factor-Call-Id": "an-id-nobody-registered"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d for a call nobody registered, want 400", resp.StatusCode)
	}

	tb.post(t, "/v1/chat/completions", chatBody("hello", false), nil)
	if got := <-tb.sessions; got != "phone:+15550001111" {
		t.Errorf("session key = %q, want the only live call's caller", got)
	}

	// The alias the shell reported resolves too.
	tb.post(t, "/v1/chat/completions", chatBody("still here", false),
		map[string]string{"X-Factor-Call-Id": "session-5"})
	if got := <-tb.sessions; got != "phone:+15550001111" {
		t.Errorf("session key via alias = %q", got)
	}
}

func TestBridgeRefusesCallersOutsideTheAllowlist(t *testing.T) {
	tb := &testBridge{inbound: make(chan bus.InboundMessage, 4), sessions: make(chan string, 4), turns: make(chan string, 4)}
	tb.bridge = newBridge("bridge-secret", "en",
		func(number string) bool { return number == "+15550001111" },
		func(bus.InboundMessage) bool { return true })
	tb.bindRunner(func(_ context.Context, _, sessionKey, _, _ string, _ func(string)) (string, error) {
		tb.sessions <- sessionKey
		return "should never be spoken", nil
	})
	if err := tb.listen(0); err != nil {
		t.Fatal(err)
	}
	tb.serve()
	t.Cleanup(tb.shutdown)
	tb.url = fmt.Sprintf("http://127.0.0.1:%d", tb.port())

	resp := tb.post(t, "/v1/chat/completions", chatBody("let me in", false),
		map[string]string{"X-Factor-Caller": "+15559999999"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a caller outside the allowlist", resp.StatusCode)
	}
	select {
	case key := <-tb.sessions:
		t.Errorf("the agent ran a turn for a rejected caller (%s)", key)
	default:
	}
}

// Somebody the user had called is on no list of people who may call in. They
// used to be refused at every sentence, and heard an apology each time.
func TestBridgeAnswersSomebodyFactorCalled(t *testing.T) {
	const theirs, stranger = "+15550003333", "+15559999999"
	type turn struct {
		session, audience string
		exec, hangUp      bool
	}
	turns := make(chan turn, 4)
	tb := newTestBridge(t, func(ctx context.Context, _, sessionKey, _, audience string, _ func(string)) (string, error) {
		turns <- turn{sessionKey, audience, !tools.Withheld(ctx, "exec"), !tools.Withheld(ctx, "phone_hang_up")}
		return "hello Marta", nil
	})
	tb.allow = func(number string) bool { return number == "+15550001111" }
	ask := func(callID, caller string) int {
		return tb.post(t, "/v1/chat/completions", chatBody("hello?", true),
			map[string]string{"X-Factor-Call-Id": callID, "X-Factor-Caller": caller}).StatusCode
	}
	started := func(callID, sessionID, to string) {
		tb.post(t, "/internal/call-event", callEvent{Event: "call_started", CallID: callID, SessionID: sessionID,
			From: "+15550002222", To: to, Direction: directionOutbound}, nil)
	}

	tb.registerOutbound("out-1", theirs, "give her a message", "", origin{Channel: "telegram", ChatID: "42"})
	started("out-1", "v3:theirs", theirs)
	for range 2 {
		if got := ask("v3:theirs", theirs); got != http.StatusOK {
			t.Fatalf("status = %d, want somebody Factor called to be answered", got)
		}
		if got := <-turns; got != (turn{"phone:" + theirs, tools.AudienceGuest, false, true}) {
			t.Errorf("turn = %+v, want a guest's, able to hang up and not to run commands", got)
		}
	}

	// Somebody who may call in is the same person when Factor calls them.
	tb.registerOutbound("out-2", "+15550001111", "remind them", "", origin{Channel: "telegram", ChatID: "42"})
	started("out-2", "v3:owner", "+15550001111")
	if got := ask("v3:owner", "+15550001111"); got != http.StatusOK {
		t.Fatalf("status = %d for a caller on the allowlist", got)
	}
	if got := <-turns; got != (turn{"phone:+15550001111", "", true, true}) {
		t.Errorf("turn = %+v, want one with nothing withheld", got)
	}

	// Having been called once lets nobody call in, and the shell's word that a
	// call is outbound is not Factor having placed it.
	tb.startCall(t, "in-1", "in-1", theirs)
	started("nobody-asked", "v3:unasked", stranger)
	for call, number := range map[string]string{"in-1": theirs, "v3:unasked": stranger} {
		if got := ask(call, number); got != http.StatusForbidden {
			t.Errorf("call %s: status = %d, want 403", call, got)
		}
	}
	if len(turns) != 0 {
		t.Errorf("the agent ran a turn for a refused caller: %+v", <-turns)
	}
}

func TestBridgeWithoutARunnerIsHonestAboutIt(t *testing.T) {
	b := newBridge("bridge-secret", "en", nil, nil)
	if err := b.listen(0); err != nil {
		t.Fatal(err)
	}
	b.serve()
	t.Cleanup(b.shutdown)

	tb := &testBridge{bridge: b, url: fmt.Sprintf("http://127.0.0.1:%d", b.port())}
	resp := tb.post(t, "/v1/chat/completions", chatBody("anyone home", false),
		map[string]string{"X-Factor-Caller": "+15550001111"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 with no agent attached", resp.StatusCode)
	}
}

// A failed turn must still produce speech: dead air on a phone call reads as a
// dropped call, and the error text itself must not be spoken aloud.
func TestBridgeSpeaksAnApologyWhenATurnFails(t *testing.T) {
	tb := newTestBridge(t, func(context.Context, string, string, string, string, func(string)) (string, error) {
		return "", fmt.Errorf("provider chain exhausted: api key sk-secret rejected")
	})
	resp := tb.post(t, "/v1/chat/completions", chatBody("hello", false),
		map[string]string{"X-Factor-Caller": "+15550001111"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want a spoken reply rather than an HTTP error", resp.StatusCode)
	}
	var parsed chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatal(err)
	}
	spoken := parsed.Choices[0].Message.Content
	if spoken != apology("en") {
		t.Errorf("spoken reply = %q, want the apology", spoken)
	}
	if strings.Contains(spoken, "sk-secret") {
		t.Error("the failure detail was read out to the caller")
	}
}

func TestBridgeNeverSpeaksAnEmptyReply(t *testing.T) {
	tb := newTestBridge(t, func(context.Context, string, string, string, string, func(string)) (string, error) { return "  ", nil })
	resp := tb.post(t, "/v1/chat/completions", chatBody("hello", false),
		map[string]string{"X-Factor-Caller": "+15550001111"})
	var parsed chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		t.Error("an empty completion would leave the line silent")
	}
}

// The goal of a call Factor placed belongs on the first turn only; repeating
// it every turn would have the agent re-introduce itself indefinitely.
func TestBridgeBriefsAnOutboundCallOnce(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.registerOutbound("out-1", "+15550001111", "ask about the dentist appointment", "Hi, it's Factor.", origin{Channel: "telegram", ChatID: "42"})
	tb.post(t, "/internal/call-event", callEvent{
		Event: "call_started", CallID: "out-1", SessionID: "CA9",
		From: "+15550002222", To: "+15550001111", Direction: directionOutbound,
	}, nil)

	headers := map[string]string{
		"X-Factor-Call-Id": "CA9",
	}
	tb.post(t, "/v1/chat/completions", chatBody("hello?", false), headers)
	first := <-tb.turns
	if !strings.HasPrefix(first, "[voice call you initiated: ask about the dentist appointment. You opened it by saying: \"Hi, it's Factor.\"]") {
		t.Errorf("first turn = %q, want the goal and the opening in front of it", first)
	}
	if !strings.HasSuffix(first, "hello?") {
		t.Errorf("first turn dropped what the person said: %q", first)
	}
	if said := <-tb.said; said != "hello?" {
		t.Errorf("the caller is taken to have said %q", said)
	}
	if got := <-tb.sessions; got != "phone:+15550001111" {
		t.Errorf("session key = %q, want the person being called", got)
	}

	tb.post(t, "/v1/chat/completions", chatBody("yes, it is on tuesday", false), headers)
	if second := <-tb.turns; second != "yes, it is on tuesday" {
		t.Errorf("second turn = %q, want no repeated briefing", second)
	}
	if first, second := <-tb.newCalls, <-tb.newCalls; !first || second {
		t.Errorf("the turns of the call were said to open it: %v, %v", first, second)
	}

	// A call somebody else placed has nothing to be told, but it is a new one.
	tb.callStarted(callEvent{CallID: "in-1", From: "+15550001111", To: "+15550002222"})
	tb.post(t, "/v1/chat/completions", chatBody("hello?", false), map[string]string{"X-Factor-Call-Id": "in-1"})
	if content := <-tb.turns; content != "hello?" || !<-tb.newCalls {
		t.Errorf("a call coming in began with %q", content)
	}
}

// Somebody who spoke over the opening may not know yet why they were called, and
// the model was told that they did.
func TestBridgeSaysAnOpeningWasCutShort(t *testing.T) {
	for opening, told := range map[string]bool{"cut short": true, "heard": false} {
		tb := newTestBridge(t, nil)
		tb.registerOutbound("out-1", "+15550001111", "ask about the appointment", "Hi, it's Factor.", origin{})
		tb.callStarted(callEvent{CallID: "out-1", From: "+15550002222", To: "+15550001111", Direction: directionOutbound})
		tb.post(t, "/v1/chat/completions", chatBody("wrong number", false),
			map[string]string{"X-Factor-Call-Id": "out-1", "X-Factor-Opening": opening})
		if first := <-tb.turns; strings.Contains(first, "before you had finished") != told {
			t.Errorf("an opening that was %s: the model was told %q", opening, first)
		}
	}
}

// Whoever asked for a call is told that it was Factor who ended it, but not
// where they went on talking after its goodbye.
func TestAReportSaysWhenFactorEndedTheCall(t *testing.T) {
	for _, c := range []struct {
		name   string
		byes   []bool // whether each turn of the call was a goodbye
		status string
		want   string
	}{
		{"its goodbye", []bool{false, true}, "completed", "you said goodbye and ended it"},
		{"a goodbye they talked past", []bool{true, false}, "completed", "the conversation completed"},
		{"no goodbye", []bool{false}, "completed", "the conversation completed"},
		{"a call that failed", []bool{true}, "failed", "failed to connect"},
	} {
		t.Run(c.name, func(t *testing.T) {
			turn := 0
			tb := newTestBridge(t, func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
				if c.byes[turn] {
					ctx.Value(liveCallKey{}).(*liveCall).over = true
				}
				turn++
				return "Hasta luego.", nil
			})
			tb.registerOutbound("out-1", "+15550001111", "say hello", "", origin{Channel: "telegram", ChatID: "42"})
			tb.callStarted(callEvent{CallID: "out-1", From: "+15550002222", To: "+15550001111", Direction: directionOutbound})
			for range c.byes {
				tb.post(t, "/v1/chat/completions", chatBody("hola", false), map[string]string{"X-Factor-Call-Id": "out-1"})
			}
			tb.callEnded(callEvent{CallID: "out-1", Status: c.status})
			if got := (<-tb.inbound).Content; !strings.Contains(got, c.want) {
				t.Errorf("the report says %q, want %q", got, c.want)
			}
		})
	}
}

func TestBridgeLeavesInboundTurnsAlone(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA10", "CA10", "+15550001111")
	tb.post(t, "/v1/chat/completions", chatBody("just calling to ask something", false),
		map[string]string{"X-Factor-Call-Id": "CA10"})
	if got := <-tb.turns; got != "just calling to ask something" {
		t.Errorf("inbound turn was rewritten: %q", got)
	}
}

func TestBridgeReportsAFinishedOutboundCallToItsOrigin(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.registerOutbound("out-2", "+15550003333", "confirm the booking", "", origin{Channel: "telegram", ChatID: "42"})
	tb.post(t, "/internal/call-event", callEvent{
		Event: "call_ended", CallID: "out-2", Status: "completed",
		Transcript: "assistant: is tuesday ok?\nuser: yes",
	}, nil)

	select {
	case msg := <-tb.inbound:
		if msg.Channel != "telegram" || msg.ChatID != "42" {
			t.Errorf("outcome went to %s:%s, want the session that asked for the call", msg.Channel, msg.ChatID)
		}
		for _, want := range []string{"+15550003333", "completed", "yes", "Report the outcome"} {
			if !strings.Contains(msg.Content, want) {
				t.Errorf("outcome %q does not mention %q", msg.Content, want)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a finished outbound call never re-entered its session")
	}
}

// Two calls from one chat were up at once, and the report of the first gave a
// bare number: the model took the user saying "I'm not Marta" on their own phone
// for somebody answering Marta's, and wrote her number off as wrong.
func TestAReportSaysWhoseCallItIsAbout(t *testing.T) {
	const owner, marta = "+15550002000", "+15550003000"
	tb := newTestBridge(t, nil)
	tb.owner = owner
	from := origin{Channel: "telegram", ChatID: "42"}
	tb.registerOutbound("c1", owner, "tell Marta about dinner", "", from)
	tb.registerOutbound("c2", marta, "tell Marta about dinner", "", from)
	tb.registerOutbound("c3", "+15550004000", "something else", "", origin{Channel: "telegram", ChatID: "7"})

	tb.callEnded(callEvent{CallID: "c1", Status: "completed", Transcript: "assistant: Hi Marta\nuser: I'm not Marta"})
	first := (<-tb.inbound).Content
	for _, want := range []string{owner + " (the user's own phone, call c1)", "user: I'm not Marta",
		marta + " (call c2)", "has not been reported yet"} {
		if !strings.Contains(first, want) {
			t.Errorf("the first report %q does not say %q", first, want)
		}
	}
	if strings.Contains(first, "c3") {
		t.Errorf("a call another chat asked for is in the report: %q", first)
	}

	tb.callEnded(callEvent{CallID: "c2", Status: "completed", Transcript: "assistant: Hi Marta\nuser: hello\nuser: I'll be there"})
	second := (<-tb.inbound).Content
	for _, want := range []string{marta + " (call c2)", "\nthem: hello\nthem: I'll be there"} {
		if !strings.Contains(second, want) {
			t.Errorf("the second report %q does not say %q", second, want)
		}
	}
	for _, wrong := range []string{"own phone", "not been reported", "user: "} {
		if strings.Contains(second, wrong) {
			t.Errorf("the second report %q says %q", second, wrong)
		}
	}
}

// The voice shell died with a call up, so its end was never heard of.
func TestAReportStopsWaitingForACallThatWasLost(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.longest = time.Nanosecond
	from := origin{Channel: "telegram", ChatID: "42"}
	tb.registerOutbound("lost", "+15550004000", "x", "", from)
	tb.registerOutbound("c2", "+15550003000", "x", "", from)
	time.Sleep(time.Millisecond)
	tb.callEnded(callEvent{CallID: "c2", Status: "completed"})
	if got := (<-tb.inbound).Content; strings.Contains(got, "lost") {
		t.Errorf("the report is still waiting for a lost call: %q", got)
	}
}

func TestBridgeStaysQuietAboutInboundCalls(t *testing.T) {
	tb := newTestBridge(t, nil)
	tb.startCall(t, "CA11", "CA11", "+15550001111")
	tb.post(t, "/internal/call-event", callEvent{Event: "call_ended", CallID: "CA11", Status: "completed"}, nil)

	select {
	case msg := <-tb.inbound:
		t.Errorf("an inbound call reported itself into a session: %q", msg.Content)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestBridgeRejectsUnknownCallEvents(t *testing.T) {
	tb := newTestBridge(t, nil)
	if got := tb.post(t, "/internal/call-event", callEvent{Event: "call_exploded"}, nil).StatusCode; got != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", got)
	}
	req, err := http.NewRequest(http.MethodPost, tb.url+"/internal/call-event", strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer bridge-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed event = HTTP %d, want 400", resp.StatusCode)
	}

	unauthorized, err := http.Post(tb.url+"/internal/call-event", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated event = HTTP %d, want 401", unauthorized.StatusCode)
	}
}

func TestBridgeHealthEndpoint(t *testing.T) {
	tb := newTestBridge(t, nil)
	resp, err := http.Get(tb.url + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok") {
		t.Errorf("health = HTTP %d %q", resp.StatusCode, body)
	}
}

// Every outcome the shell can report has to read differently, or the agent
// cannot tell the user what actually happened.
func TestOutcomeReportDistinguishesEveryStatus(t *testing.T) {
	cases := map[string]string{
		"completed": "the conversation completed",
		"hung-up":   "you said goodbye and ended it",
		"no-answer": "was not answered",
		"busy":      "busy signal",
		"voicemail": "reached voicemail",
		"failed":    "failed to connect",
		"rejected":  "not on the outbound allowlist",
		"weird":     `ended with status "weird"`,
	}
	seen := map[string]bool{}
	for status, want := range cases {
		got := outcomeReport("+15550003333", status, "", "")
		if !strings.Contains(got, want) {
			t.Errorf("status %q produced %q, want it to mention %q", status, got, want)
		}
		if seen[got] {
			t.Errorf("status %q is indistinguishable from another outcome", status)
		}
		seen[got] = true
	}
}

func TestOutcomeReportBoundsTheTranscript(t *testing.T) {
	// Multi-byte on purpose: cutting a Spanish transcript by bytes would put
	// invalid UTF-8 in front of the model.
	long := strings.Repeat("¿qué tal? ", transcriptTailLimit)
	report := outcomeReport("+15550003333", "completed", long, "")
	if utf8.RuneCountInString(report) > transcriptTailLimit+400 {
		t.Errorf("report is %d runes; an unbounded transcript would flood the next turn",
			utf8.RuneCountInString(report))
	}
	if !utf8.ValidString(report) {
		t.Error("truncation sliced through a multi-byte character")
	}
	if !strings.Contains(report, "…") {
		t.Error("a truncated transcript should say so")
	}
	if strings.Contains(outcomeReport("+1555", "completed", "   ", ""), "Transcript tail") {
		t.Error("an empty transcript should not get a heading")
	}
}

func TestBridgeListenReportsAPortClash(t *testing.T) {
	first := newBridge("t", "en", nil, nil)
	if err := first.listen(0); err != nil {
		t.Fatal(err)
	}
	defer first.shutdown()
	first.serve()

	second := newBridge("t", "en", nil, nil)
	if err := second.listen(first.port()); err == nil {
		second.shutdown()
		t.Fatal("a second bridge bound a port that was already taken")
	}
	if second.port() != 0 {
		t.Error("a bridge that never bound reported a port")
	}
	// Shutting down a bridge that never listened must not panic.
	second.shutdown()
}

// A turn that stops to use tools must not be dead air: what the agent says
// on its way to the answer reaches the caller while the turn is still
// running, as an ordinary content delta ahead of the reply.
func TestBridgeStreamsAMidTurnNoteBeforeTheAnswer(t *testing.T) {
	heard := make(chan struct{})
	tb := newTestBridge(t, func(_ context.Context, _, _, _, _ string, notice func(string)) (string, error) {
		notice("one moment, checking that")
		// The note is only useful if it lands before the answer does; a
		// bridge that held it back would deadlock here, so it fails instead.
		select {
		case <-heard:
		case <-time.After(10 * time.Second):
			return "", fmt.Errorf("the note never reached the caller during the turn")
		}
		return "it is on Thursday", nil
	})
	tb.startCall(t, "CA9", "CA9", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("when is my meeting", true),
		map[string]string{"X-Factor-Call-Id": "CA9"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var spoken []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		payload, found := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "data: ")
		if !found || payload == "[DONE]" {
			continue
		}
		var chunk chatResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatalf("chunk %q is not JSON: %v", payload, err)
		}
		if text := strings.TrimSpace(chunk.Choices[0].Delta.Content); text != "" {
			spoken = append(spoken, text)
			if len(spoken) == 1 {
				close(heard) // proof it arrived without waiting for the reply
			}
		}
	}
	want := []string{"one moment, checking that", "it is on Thursday"}
	if len(spoken) != len(want) || spoken[0] != want[0] || spoken[1] != want[1] {
		t.Errorf("spoken = %q, want %q", spoken, want)
	}
}

// A turn that says something and then answers with nothing has already
// spoken: the placeholder that keeps a silent turn from being an empty
// completion would be read out on top of it.
func TestBridgeDoesNotPadAnAnswerlessTurnThatAlreadySpoke(t *testing.T) {
	tb := newTestBridge(t, func(_ context.Context, _, _, _, _ string, notice func(string)) (string, error) {
		notice("on it")
		return "", nil
	})
	tb.startCall(t, "CA10", "CA10", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("do the thing", true),
		map[string]string{"X-Factor-Call-Id": "CA10"})
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "…") {
		t.Errorf("a turn that already spoke was padded: %s", body)
	}
}

// The turn's own notes arrive on the turn's goroutine; the filler's arrive on
// a goroutine beside it. Two writers on one ResponseWriter do not produce a
// late line, they produce half of one frame inside another and a stream the
// shell cannot parse.
func TestSSEStreamSurvivesTwoWriters(t *testing.T) {
	rec := httptest.NewRecorder()
	stream := &sseStream{w: rec, id: "chatcmpl-x", created: 1}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream.say(fmt.Sprintf("note %d", i))
		}()
	}
	wg.Wait()
	stream.finish("the answer", "stop")

	if !stream.spoke() {
		t.Error("notes should count as having reached the caller")
	}
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		if !json.Valid([]byte(payload)) {
			t.Fatalf("interleaved frame: %q", payload)
		}
	}
}

// The handler lets go of the ResponseWriter the moment it returns, and the
// filler runs on a goroutine that does not know that. A note arriving after
// the answer is not a late line, it is a write to a dead stream.
func TestSSEStreamRefusesNotesAfterTheAnswer(t *testing.T) {
	rec := httptest.NewRecorder()
	stream := &sseStream{w: rec, id: "chatcmpl-x", created: 1}
	stream.finish("the answer", "stop")
	stream.say("still looking that up")

	if strings.Contains(rec.Body.String(), "still looking that up") {
		t.Errorf("a note was written after the stream closed:\n%s", rec.Body.String())
	}
}

// A streamed answer goes down the wire as it is written, and is not sent a
// second time when the turn returns it.
func TestBridgeStreamsTheAnswerAsItIsWritten(t *testing.T) {
	heard := make(chan struct{})
	tb := newTestBridge(t, func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
		speech := channel.SpeechFrom(ctx)
		if speech == nil {
			return "", fmt.Errorf("a streamed request must hand the turn a Speech")
		}
		speech.Say("Let me check.")
		speech.Pause()
		speech.Say("It is ")
		select {
		case <-heard:
		case <-time.After(10 * time.Second):
			return "", fmt.Errorf("the first words never reached the caller during the turn")
		}
		speech.Say("on Thursday.")
		speech.Pause()
		speech.Delivered()
		return "It is on Thursday.", nil
	})
	tb.startCall(t, "CA11", "CA11", "+15550001111")

	resp := tb.post(t, "/v1/chat/completions", chatBody("when is my meeting", true),
		map[string]string{"X-Factor-Call-Id": "CA11"})
	var text strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		payload, found := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "data: ")
		if !found || payload == "[DONE]" {
			continue
		}
		var chunk chatResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatalf("chunk %q is not JSON: %v", payload, err)
		}
		text.WriteString(chunk.Choices[0].Delta.Content)
		if strings.Contains(text.String(), "It is") {
			select {
			case <-heard:
			default:
				close(heard)
			}
		}
	}
	if got := text.String(); got != "Let me check.\nIt is on Thursday.\n" {
		t.Errorf("the caller heard %q", got)
	}
}

func TestSSEStreamIgnoresSpeechAfterTheAnswer(t *testing.T) {
	rec := httptest.NewRecorder()
	stream := &sseStream{w: rec, id: "chatcmpl-x", created: 1}
	stream.Say("")
	stream.finish("the answer", "stop")
	stream.Say("late words")
	if strings.Contains(rec.Body.String(), "late words") {
		t.Errorf("speech was written after the stream closed:\n%s", rec.Body.String())
	}
}

// A call's sentences are fetched through the bridge, which levels them: the
// quiet clip and the loud one a synthesizer returns reach the caller at one
// loudness, asked for with the server's own secret and not the bridge's.
func TestBridgeLevelsWhatTheSynthesizerRenders(t *testing.T) {
	clip := func(peak float64) []byte {
		pcm := make([]byte, 2*24000)
		for i := 0; i < len(pcm)/2; i++ {
			v := int16(peak * 32767 * math.Sin(2*math.Pi*440*float64(i)/24000))
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
		}
		return pcm
	}
	rms := func(pcm []byte) float64 {
		var sum float64
		for i := 0; i+1 < len(pcm); i += 2 {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
			sum += v * v
		}
		return math.Sqrt(sum / float64(len(pcm)/2))
	}
	synth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer speech-secret" {
			t.Errorf("the synthesizer was asked with %q", got)
		}
		var body struct{ Input string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "audio/pcm")
		switch body.Input {
		case "quiet":
			_, _ = w.Write(clip(0.08))
		case "loud":
			_, _ = w.Write(clip(0.6))
		default:
			http.Error(w, "input is required", http.StatusBadRequest)
		}
	}))
	defer synth.Close()

	tb := newTestBridge(t, nil)
	if resp := tb.post(t, "/v1/audio/speech", map[string]string{"input": "quiet"}, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("with no local voice the bridge answered %d, want 503", resp.StatusCode)
	}
	tb.bindSpeech(speechUpstream{baseURL: synth.URL, token: "speech-secret"})

	heard := map[string]float64{}
	for _, input := range []string{"quiet", "loud"} {
		resp := tb.post(t, "/v1/audio/speech", map[string]string{"input": input}, nil)
		pcm, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || len(pcm) != 2*24000 {
			t.Fatalf("%s: HTTP %d, %d bytes, %v", input, resp.StatusCode, len(pcm), err)
		}
		if got := resp.Header.Get("Content-Type"); got != "audio/pcm" {
			t.Errorf("%s came back as %q", input, got)
		}
		heard[input] = rms(pcm)
	}
	if gap := math.Abs(20 * math.Log10(heard["quiet"]/heard["loud"])); gap > 0.5 {
		t.Errorf("the quiet and the loud sentence reached the caller %.1f dB apart", gap)
	}

	if resp := tb.post(t, "/v1/audio/speech", map[string]string{"input": ""}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a refusal came back as %d, want the synthesizer's own 400", resp.StatusCode)
	}
	if resp := tb.post(t, "/v1/audio/speech", nil, map[string]string{"Authorization": "Bearer wrong"}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a stranger got %d, want 401", resp.StatusCode)
	}
	synth.Close()
	if resp := tb.post(t, "/v1/audio/speech", map[string]string{"input": "quiet"}, nil); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("a dead synthesizer came back as %d, want 502", resp.StatusCode)
	}
}

// What a caller said is read by the transcriber the microphone channel uses,
// and a line nobody said is not put to the agent.
func TestBridgeTranscribesACaller(t *testing.T) {
	answer := `{"text":"¿qué hora es?"}`
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer speech-secret" {
			t.Errorf("the transcriber was asked with %q", got)
		}
		if r.URL.Path != "/audio/transcriptions" || r.FormValue("language") != "es" {
			t.Errorf("asked %s in %q", r.URL.Path, r.FormValue("language"))
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("no recording: %v", err)
			return
		}
		if wav, _ := io.ReadAll(file); !bytes.HasSuffix(wav, []byte("pcm!")) || !bytes.HasPrefix(wav, []byte("RIFF")) {
			t.Errorf("the recording arrived as %q", wav)
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer stt.Close()

	tb := newTestBridge(t, nil)
	warmed := make(chan struct{}, 4)
	tb.warming.Bind(func(context.Context) { warmed <- struct{}{} })
	tb.bindHearing(Transcriber{Endpoint: AudioEndpoint{Provider: providerLocalOpenAI, BaseURL: stt.URL},
		Language: "es-AR", Token: "speech-secret"})

	ask := func(token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, tb.url+"/v1/audio/transcriptions", strings.NewReader("pcm!"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct{ Text string }
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Text
	}
	if code, text := ask("bridge-secret"); code != http.StatusOK || text != "¿qué hora es?" {
		t.Errorf("heard %d %q", code, text)
	}
	select {
	case <-warmed:
	case <-time.After(5 * time.Second):
		t.Error("a caller speaking did not open the model's connection")
	}
	answer = `{"text":"¡Suscríbete al canal!"}`
	if code, text := ask("bridge-secret"); code != http.StatusOK || text != "" {
		t.Errorf("a line nobody said came back as %d %q", code, text)
	}
	if code, _ := ask("wrong"); code != http.StatusUnauthorized {
		t.Errorf("a stranger got %d, want 401", code)
	}
	stt.Close()
	if code, _ := ask("bridge-secret"); code != http.StatusBadGateway {
		t.Errorf("a dead transcriber came back as %d, want 502", code)
	}
}

// The filler starts on its line while the model is silent and may finish it
// once the answer has begun, or after the caller has gone.
func TestSSEStreamKeepsNotesOutOfTheAnswer(t *testing.T) {
	rec := httptest.NewRecorder()
	stream := &sseStream{w: rec, id: "chatcmpl-x", created: 1}
	stream.say("Un segundo.")
	stream.Say("El clima en")
	stream.say("Dame un segundo que lo busco.")
	stream.Say(" Rosario es bueno.")
	stream.Pause()
	stream.Delivered()
	stream.say("Ya casi.")
	if got := rec.Body.String(); !strings.Contains(got, "Un segundo.") || !strings.Contains(got, "Rosario") ||
		strings.Contains(got, "lo busco") || strings.Contains(got, "Ya casi") {
		t.Errorf("a note landed in the answer: %s", got)
	}

	stream.seal()
	before := rec.Body.Len()
	stream.say("tarde")
	stream.Say("tarde")
	if rec.Body.Len() != before {
		t.Error("something was written to a stream its handler had let go of")
	}
}

// A turn the caller hung up on returns without an answer, and its filler may
// still be composing a line for a ResponseWriter that is gone.
func TestBridgeSealsAnAbandonedStream(t *testing.T) {
	late := make(chan func(string), 1)
	started := make(chan struct{})
	tb := newTestBridge(t, func(ctx context.Context, _, _, _, _ string, notice func(string)) (string, error) {
		close(started)
		<-ctx.Done()
		late <- notice
		return "", ctx.Err()
	})
	tb.startCall(t, "CA12", "CA12", "+15550001111")
	raw, err := json.Marshal(chatBody("hola", true))
	if err != nil {
		t.Fatal(err)
	}
	ctx, hangUp := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tb.url+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Factor-Call-Id", "CA12")
	go func() {
		<-started
		hangUp()
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	notice := <-late
	tb.shutdown() // returns once the handler has
	notice("Dame un segundo.")
}

// The shell ends the call on the bridge's word, which is given only for a turn
// that ended on its goodbye: one that went on, or failed, has more to say.
func TestBridgeEndsTheCallTheAgentEnded(t *testing.T) {
	hangUp := func(ctx context.Context, ended bool) string {
		said := hangUpTool{}.Execute(ctx, map[string]any{"goodbye": " Chau. "})
		if said.IsError || said.Reply != "Chau." {
			t.Errorf("result = %+v", said)
		}
		if ended {
			said.Ended()
		}
		return said.Reply
	}
	for name, c := range map[string]struct {
		run    TurnFunc
		reason string
	}{
		"a goodbye": {func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
			return hangUp(ctx, true), nil
		}, finishHangUp},
		"a goodbye that asks": {func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
			hangUp(ctx, true)
			return "Ciento veinte. ¿Algo más? Si no, chau.", nil
		}, "stop"},
		"a turn that went on": {func(ctx context.Context, _, _, _, _ string, _ func(string)) (string, error) {
			hangUp(ctx, false)
			return "No pude agendarlo. ¿Pruebo de nuevo?", nil
		}, "stop"},
	} {
		t.Run(name, func(t *testing.T) {
			tb := newTestBridge(t, c.run)
			tb.startCall(t, "CA1", "CA1", "+15550001111")
			resp := tb.post(t, "/v1/chat/completions", chatBody("chau", true), map[string]string{"X-Factor-Call-Id": "CA1"})
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"finish_reason":"`+c.reason+`"`) {
				t.Errorf("stream = %s, want it to finish with %q", raw, c.reason)
			}
		})
	}
}

func TestHangUpRefusesWhatItShould(t *testing.T) {
	onCall := context.WithValue(context.Background(), liveCallKey{}, &liveCall{})
	if result := (hangUpTool{}).Execute(context.Background(), map[string]any{"goodbye": "Bye."}); !result.IsError {
		t.Error("a turn that is on no call ended one")
	}
	if result := (hangUpTool{}).Execute(onCall, map[string]any{"goodbye": " "}); !result.IsError {
		t.Error("it hung up without a goodbye")
	}
}
