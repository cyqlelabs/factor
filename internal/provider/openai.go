package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// OpenAI speaks the OpenAI chat-completions wire format, which also covers
// OpenRouter, Groq, Ollama, LM Studio, llama.cpp, vLLM, LiteLLM, etc.
type OpenAI struct {
	apiBase string
	apiKey  string
	model   string
	client  *http.Client

	reasoning *Reasoning
	dialect   string // "object" | "effort" | "" (send nothing)

	// reasoningMandatory is set once the endpoint has refused to switch
	// reasoning off, so every later housekeeping call is sent the smallest
	// effort instead of the off switch and the 400 is paid once per process.
	reasoningMandatory atomic.Bool

	// noStream turns streaming off (provider.stream: false), for a server
	// that cannot do it and does not say so in a way the fallbacks catch.
	noStream bool
	// streamOptionsRefused is set once the endpoint has rejected
	// stream_options, which is how usage is asked for in a stream: a few
	// older OpenAI-compatible servers refuse fields they do not know rather
	// than ignoring them. Later calls stream without it and are priced by
	// whatever usage the server volunteers.
	streamOptionsRefused atomic.Bool
	// stall is how long a stream that has started may go quiet.
	stall time.Duration
}

// SetStreaming turns streaming on or off for this provider.
func (p *OpenAI) SetStreaming(on bool) { p.noStream = !on }

// Warm opens the connection the next call will ride. See warm.
func (p *OpenAI) Warm(ctx context.Context) { warm(ctx, p.client, p.apiBase) }

// WithReasoning attaches reasoning parameters in the dialect the given
// provider type understands. It returns the receiver for chaining.
func (p *OpenAI) WithReasoning(r *Reasoning, providerType string) *OpenAI {
	p.reasoning, p.dialect = r, reasoningDialect(providerType)
	return p
}

func NewOpenAI(apiBase, apiKey, model string) *OpenAI {
	stall := stallAfter
	if loopbackBase(apiBase) {
		stall = stallAfterLocal
	}
	return &OpenAI{
		apiBase: apiBase,
		apiKey:  apiKey,
		model:   model,
		client:  newHTTPClient(),
		stall:   stall,
	}
}

func (p *OpenAI) Model() string { return p.model }
func (p *OpenAI) Name() string  { return "openai:" + p.model }

// oaMessage's Content is a string for plain text and a content-parts array
// ([{type:"text"},{type:"image_url"}]) when a user message carries images —
// the multimodal form every OpenAI-compatible endpoint understands.
type oaMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

// oaContent builds the content field: plain string normally, parts with images.
func oaContent(m Message) any {
	if len(m.Images) == 0 || m.Role != "user" {
		return m.Content
	}
	parts := make([]map[string]any, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": m.Content})
	}
	for _, img := range m.Images {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:" + img.MediaType + ";base64," + img.Data},
		})
	}
	return parts
}

type oaToolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function oaFunction `json:"function"`
}

type oaFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaRequest struct {
	Model           string           `json:"model"`
	Messages        []oaMessage      `json:"messages"`
	MaxTokens       int              `json:"max_tokens,omitempty"`
	Temperature     *float64         `json:"temperature,omitempty"`
	Tools           []oaTool         `json:"tools,omitempty"`
	Reasoning       map[string]any   `json:"reasoning,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	Stream          bool             `json:"stream,omitempty"`
	StreamOptions   *oaStreamOptions `json:"stream_options,omitempty"`
}

// oaStreamOptions asks for the usage counters a stream otherwise leaves out.
// Without them a streamed call would be priced at nothing.
type oaStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

// oaRespMessage keeps response decoding strict: models reply with string
// content, never parts.
//
// Reasoning is read for one reason: some endpoints put the answer in it. See
// answerOf.
type oaRespMessage struct {
	Content   string       `json:"content"`
	Reasoning string       `json:"reasoning"`
	ToolCalls []oaToolCall `json:"tool_calls"`
}

type oaResponse struct {
	Choices []struct {
		Message      oaRespMessage `json:"message"`
		FinishReason string        `json:"finish_reason"`
	} `json:"choices"`
	Usage oaUsage `json:"usage"`
	// OpenRouter commits to 200 as soon as an upstream accepts the request, so
	// an upstream that fails after that — a rate limit, an overload, every
	// fallback provider down — is reported here, in a successful response.
	Error json.RawMessage `json:"error"`
}

// oaUsage is the token count a reply reports, read whole or at the end of a
// stream.
type oaUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	// Caching on these dialects is implicit — the endpoint decides, and
	// PromptTokens already includes what it served from cache. There is
	// no write counter because there is no write premium to report.
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// errorCode reads the status an endpoint put in its error object. OpenRouter
// sends a number; other OpenAI-compatible servers send a string such as
// "rate_limit_exceeded", which reads as 0 and classifies as unknown.
func errorCode(raw json.RawMessage) int {
	var e struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(raw, &e)
	return e.Code
}

// hasError reports whether an error field says anything: a server may send it
// null or empty beside an answer that succeeded.
func hasError(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", `""`, "{}":
		return false
	}
	return true
}

// A model that reasons inside <think> writes those delimiters into its content,
// and an endpoint that lifts the reasoning into a field of its own — OpenRouter
// does, for Qwen — leaves the closing tag behind on its own. Either way the tag
// is not the model addressing the user: unstripped, it reached a Telegram chat
// as a message reading "</think>". Only the head of the content is examined,
// because a tag further in is the model writing about tags.
func stripReasoning(content string) string {
	s := strings.TrimLeft(content, " \t\r\n")
	switch {
	case strings.HasPrefix(s, "<think>"):
		_, answer, closed := strings.Cut(s, "</think>")
		if !closed {
			// The block never ended, so the answer never started.
			return ""
		}
		return strings.TrimSpace(answer)
	case strings.HasPrefix(s, "</think>"):
		return strings.TrimSpace(strings.TrimPrefix(s, "</think>"))
	}
	return content
}

// answerOf is what the model said to the user. Normally that is the content,
// and the reasoning beside it is the model thinking out loud — never
// something to repeat back.
//
// Some endpoints do not keep them apart. A reply that stopped cleanly with no
// content, no tool calls and a full paragraph in its reasoning field is an
// answer filed under the wrong name: observed here on one OpenRouter route
// for a reasoning model, where the whole spoken reply — "esa adrenalina de
// arrancar de nuevo…" — arrived as reasoning and the user heard silence. A
// turn with nothing to say is worse than one that says its working: the user
// cannot tell it from a crash, and asking it to repeat itself finds nothing
// in the transcript either, because the empty message is what was recorded.
//
// The fallback is deliberately narrow. Any tool call, any content at all, or
// a completion cut short mid-thought, and the reasoning stays private: a
// truncated chain of thought is not an answer, and a model that said
// something has already chosen what to say.
func answerOf(msg oaRespMessage, finishReason string) string {
	if content := stripReasoning(msg.Content); content != "" {
		return content
	}
	if len(msg.ToolCalls) > 0 || finishReason == "length" {
		return ""
	}
	return strings.TrimSpace(msg.Reasoning)
}

// mandatoryReasoningBudget is the thinking allowance a housekeeping call is
// given by an endpoint that will not switch reasoning off. It is added on
// top of the caller's cap rather than carved out of it: asked for effort
// "low" under a 1024-token cap, glm-5.3-flash spent all 1024 on reasoning
// and returned no content, so the cap has to cover the thinking as well.
const mandatoryReasoningBudget = 8192

// mandatoryReasoning is the reasoning object such a call is sent: a budget
// rather than an effort, excluded from the reply.
func mandatoryReasoning() map[string]any {
	return map[string]any{"max_tokens": mandatoryReasoningBudget, "exclude": true}
}

// withMandatoryReasoning rewrites a body that carried the off switch into one
// the endpoint will answer, with the cap raised so the answer still fits.
func withMandatoryReasoning(body oaRequest, cap int) oaRequest {
	body.Reasoning = mandatoryReasoning()
	if cap > 0 {
		body.MaxTokens = cap + mandatoryReasoningBudget
	}
	return body
}

// reasoningRefused reports a 400 that says reasoning cannot be turned off —
// observed on z-ai/glm-5.3-flash: "Reasoning is mandatory for this endpoint
// and cannot be disabled."
func reasoningRefused(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		return false
	}
	lower := strings.ToLower(apiErr.Body)
	return strings.Contains(lower, "reasoning") &&
		(strings.Contains(lower, "mandatory") || strings.Contains(lower, "cannot be disabled"))
}

func (p *OpenAI) Chat(ctx context.Context, req *Request) (*Response, error) {
	body := oaRequest{Model: p.model, MaxTokens: req.MaxTokens}
	disabled := false
	switch {
	case req.NoReasoning:
		// Silence is not enough for a gateway that was going to reason anyway,
		// so an object-dialect one is told to stop outright. The effort dialect
		// has no "off" to send, and leaving the field out is all it takes.
		if p.dialect == "object" && p.reasoning != nil {
			if p.reasoningMandatory.Load() {
				body = withMandatoryReasoning(body, req.MaxTokens)
			} else {
				body.Reasoning = map[string]any{"enabled": false}
				disabled = true
			}
		}
	case p.dialect == "object":
		body.Reasoning = p.reasoning.object()
	case p.dialect == "effort":
		if p.reasoning != nil {
			body.ReasoningEffort = p.reasoning.Effort
		}
	}
	if req.Temperature != 0 {
		t := req.Temperature
		body.Temperature = &t
	}
	for _, m := range req.Messages {
		om := oaMessage{Role: m.Role, Content: oaContent(m), ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			args, err := json.Marshal(tc.Args)
			if err != nil {
				args = []byte("{}")
			}
			om.ToolCalls = append(om.ToolCalls, oaToolCall{
				ID: tc.ID, Type: "function",
				Function: oaFunction{Name: tc.Name, Arguments: string(args)},
			})
		}
		body.Messages = append(body.Messages, om)
	}
	for _, t := range req.Tools {
		var ot oaTool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.Parameters
		body.Tools = append(body.Tools, ot)
	}

	resp, err := p.send(ctx, body, req)
	if err != nil && disabled && reasoningRefused(err) {
		// The endpoint has said it cannot stop thinking, so it is asked to
		// think as little as it can instead, and remembered as such.
		p.reasoningMandatory.Store(true)
		return p.send(ctx, withMandatoryReasoning(body, req.MaxTokens), req)
	}
	return resp, err
}

// streamOptionsRefusal reports a 400 that names stream_options: the server
// does not know the field and would rather fail the request than skip it.
func streamOptionsRefusal(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == 400 &&
		strings.Contains(strings.ToLower(apiErr.Body), "stream_options")
}

func (p *OpenAI) send(ctx context.Context, body oaRequest, req *Request) (*Response, error) {
	if !p.noStream {
		body.Stream = true
		if !p.streamOptionsRefused.Load() {
			body.StreamOptions = &oaStreamOptions{IncludeUsage: true}
		}
	}
	resp, err := p.post(ctx, body, req)
	if err != nil && body.StreamOptions != nil && streamOptionsRefusal(err) {
		p.streamOptionsRefused.Store(true)
		body.StreamOptions = nil
		return p.post(ctx, body, req)
	}
	return resp, err
}

func (p *OpenAI) post(ctx context.Context, body oaRequest, req *Request) (*Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reqCtx, watch := watchStall(ctx, p.stall)
	defer watch.stop()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.apiBase+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if body.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	Identify(httpReq.Header)
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, streamError(p.Name(), reqCtx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, ClassifyResponse(p.Name(), resp.StatusCode, resp.Header, string(data))
	}
	if isEventStream(resp.Header.Get("Content-Type")) {
		return p.readStream(reqCtx, resp.Body, req, watch)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, streamError(p.Name(), reqCtx, err)
	}

	var parsed oaResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, &APIError{Provider: p.Name(), Reason: ReasonFormat, Err: fmt.Errorf("decode response: %w", err)}
	}
	if hasError(parsed.Error) {
		return nil, ClassifyStatus(p.Name(), errorCode(parsed.Error), string(data))
	}
	if len(parsed.Choices) == 0 {
		return nil, &APIError{Provider: p.Name(), Reason: ReasonFormat, Body: string(data), Err: fmt.Errorf("no choices in response")}
	}
	choice := parsed.Choices[0]
	out := p.response(choice.Message, choice.FinishReason, parsed.Usage)
	// A server that ignored the stream flag still owes the caller its text.
	req.emit(out.Content)
	return out, nil
}

// response builds the neutral reply from one choice, read whole or streamed.
func (p *OpenAI) response(msg oaRespMessage, finishReason string, usage oaUsage) *Response {
	out := &Response{
		Content:      answerOf(msg, finishReason),
		FinishReason: finishReason,
		Usage: Usage{
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			CacheReadTokens:  usage.PromptTokensDetails.CachedTokens,
		},
		Model: p.model,
	}
	for _, tc := range msg.ToolCalls {
		args := map[string]any{}
		malformed := false
		if tc.Function.Arguments != "" {
			// Arguments that do not decode are kept as a call, not dropped:
			// a tool_call with no result beside it is a request the next
			// turn rejects. Decoding may have filled part of the map before
			// it failed, and a half-read call is worse than an empty one.
			if json.Unmarshal([]byte(tc.Function.Arguments), &args) != nil {
				args = map[string]any{}
				malformed = true
			}
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: args, Malformed: malformed})
	}
	return out
}

// oaChunk is one event of a streamed completion.
type oaChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// Reasoning arrives under either name depending on who serves
			// the model; neither is passed on, but both are kept for the
			// same reason the whole-reply path reads it — see answerOf.
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage        `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// readStream assembles a streamed completion, passing its text on as it
// comes. Tool calls arrive in pieces keyed by index — the id and name first,
// the arguments in fragments after — and are put back together here.
func (p *OpenAI) readStream(ctx context.Context, body io.Reader, req *Request, watch *stallWatch) (*Response, error) {
	var (
		content, reasoning strings.Builder
		finish             string
		usage              oaUsage
		calls              []oaToolCall
		slot               = map[int]int{}
		filter             thinkFilter
		failure            error
	)
	err := readSSE(body, func(_, data string) error {
		if data == "[DONE]" {
			return errStopStream
		}
		var chunk oaChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			// One unreadable event is skipped rather than failing a reply
			// that is otherwise arriving: some servers interleave events of
			// their own that are not completion chunks.
			return nil
		}
		if hasError(chunk.Error) {
			// OpenRouter reports an upstream that failed after the stream
			// began here, mid-reply; it is the same failure the whole-reply
			// path reads out of a 200, and is classified the same way.
			failure = ClassifyStatus(p.Name(), errorCode(chunk.Error), data)
			return errStopStream
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		for _, c := range chunk.Choices {
			d := c.Delta
			if d.Content != "" || d.Reasoning != "" || d.ReasoningContent != "" || len(d.ToolCalls) > 0 {
				watch.touch()
			}
			if d.Content != "" {
				content.WriteString(d.Content)
				req.emit(filter.feed(d.Content))
			}
			reasoning.WriteString(d.Reasoning)
			reasoning.WriteString(d.ReasoningContent)
			for _, tc := range d.ToolCalls {
				i, ok := slot[tc.Index]
				if !ok {
					i = len(calls)
					slot[tc.Index] = i
					calls = append(calls, oaToolCall{Type: "function"})
				}
				if tc.ID != "" {
					calls[i].ID = tc.ID
				}
				if tc.Function.Name != "" {
					calls[i].Function.Name += tc.Function.Name
				}
				calls[i].Function.Arguments += tc.Function.Arguments
			}
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
		}
		return nil
	})
	if failure != nil {
		return nil, failure
	}
	if err != nil && !errors.Is(err, errStopStream) {
		return nil, streamError(p.Name(), ctx, err)
	}
	if err == nil && finish == "" {
		// The body ended without [DONE] and without any choice saying it
		// was finished: the connection was cut, not the reply.
		return nil, &APIError{Provider: p.Name(), Reason: ReasonNetwork, Err: errTruncated}
	}
	if finish == "error" {
		return nil, &APIError{Provider: p.Name(), Reason: ReasonUnknown, Err: errors.New("the model reported an error mid-reply")}
	}
	msg := oaRespMessage{Content: content.String(), Reasoning: reasoning.String(), ToolCalls: calls}
	return p.response(msg, finish, usage), nil
}
