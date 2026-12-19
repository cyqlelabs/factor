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
	"time"
)

// Anthropic speaks the native Messages API.
type Anthropic struct {
	apiBase string
	apiKey  string
	model   string
	client  *http.Client

	reasoning *Reasoning

	// noStream turns streaming off (provider.stream: false).
	noStream bool
	// stall is how long a stream that has started may go quiet.
	stall time.Duration
}

// SetStreaming turns streaming on or off for this provider.
func (p *Anthropic) SetStreaming(on bool) { p.noStream = !on }

// Warm opens the connection the next call will ride. See warm.
func (p *Anthropic) Warm(ctx context.Context) { warm(ctx, p.client, p.apiBase) }

// WithReasoning turns on extended thinking with the configured budget.
func (p *Anthropic) WithReasoning(r *Reasoning) *Anthropic {
	p.reasoning = r
	return p
}

// anthThinking is the extended-thinking block.
type anthThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

func NewAnthropic(apiBase, apiKey, model string) *Anthropic {
	if apiBase == "" {
		apiBase = "https://api.anthropic.com"
	}
	stall := stallAfter
	if loopbackBase(apiBase) {
		stall = stallAfterLocal
	}
	return &Anthropic{
		apiBase: apiBase,
		apiKey:  apiKey,
		model:   model,
		client:  newHTTPClient(),
		stall:   stall,
	}
}

func (p *Anthropic) Model() string { return p.model }
func (p *Anthropic) Name() string  { return "anthropic:" + p.model }

type anthContent struct {
	Type         string            `json:"type"`
	Text         string            `json:"text,omitempty"`
	ID           string            `json:"id,omitempty"`
	Name         string            `json:"name,omitempty"`
	Input        map[string]any    `json:"input,omitempty"`
	ToolUseID    string            `json:"tool_use_id,omitempty"`
	Content      string            `json:"content,omitempty"`
	Source       *anthImageSource  `json:"source,omitempty"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

// anthCacheControl marks a prompt-cache breakpoint. Caching on this dialect is
// opt-in per request: without a marker the API neither writes nor reads a
// cache, however byte-stable the prefix is. The request renders as
// tools → system → messages, so a marker on the last system block covers the
// tool schemas in front of it as well.
type anthCacheControl struct {
	Type string `json:"type"` // "ephemeral"
}

func ephemeralCache() *anthCacheControl { return &anthCacheControl{Type: "ephemeral"} }

// maxCacheBreakpoints is how many markers one request may carry. Past the
// limit the API rejects the request, so the adapter thins them itself rather
// than turning a caller's over-marking into a failed turn. What it keeps is
// the first marker — the fixed tools-and-system prefix, the largest block and
// the one every later request re-reads — and the most recent few, which are
// where a growing conversation actually diverges.
const maxCacheBreakpoints = 4

// anthImageSource is the Messages API image block payload.
type anthImageSource struct {
	Type      string `json:"type"` // "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthMessage struct {
	Role    string        `json:"role"`
	Content []anthContent `json:"content"`
}

type anthTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthRequest struct {
	Model       string        `json:"model"`
	MaxTokens   int           `json:"max_tokens"`
	System      []anthContent `json:"system,omitempty"`
	Messages    []anthMessage `json:"messages"`
	Tools       []anthTool    `json:"tools,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	Thinking    *anthThinking `json:"thinking,omitempty"`
	Stream      bool          `json:"stream,omitempty"`
}

// applyThinking sets the thinking block, keeping the two invariants the
// Messages API enforces: max_tokens must exceed the budget, and temperature
// must be left at its default while thinking is on.
func (p *Anthropic) applyThinking(body *anthRequest) {
	budget := p.reasoning.budget()
	if budget <= 0 {
		return
	}
	body.Thinking = &anthThinking{Type: "enabled", BudgetTokens: budget}
	if body.MaxTokens <= budget {
		body.MaxTokens = budget + 4096
	}
	body.Temperature = nil
}

type anthResponse struct {
	Content    []anthContent `json:"content"`
	StopReason string        `json:"stop_reason"`
	Usage      anthUsage     `json:"usage"`
}

type anthUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// The cache counters sit beside InputTokens rather than inside it:
	// this dialect reports only the uncached remainder as input.
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// merge takes the counters a later event reports over the ones an earlier
// one did. A stream reports input at the start and output at the end, and
// newer API versions repeat the input counts at the end as well; a zero is
// "not reported here", never "none".
func (u *anthUsage) merge(o anthUsage) {
	if o.InputTokens > 0 {
		u.InputTokens = o.InputTokens
	}
	if o.OutputTokens > 0 {
		u.OutputTokens = o.OutputTokens
	}
	if o.CacheCreationInputTokens > 0 {
		u.CacheCreationInputTokens = o.CacheCreationInputTokens
	}
	if o.CacheReadInputTokens > 0 {
		u.CacheReadInputTokens = o.CacheReadInputTokens
	}
}

// cacheSite is where a breakpoint landed, kept as indices because the blocks
// live in slices that are still being appended to while marks are collected.
// A negative message index means the site is in the system blocks.
type cacheSite struct{ msg, block int }

// toAnthropic converts the neutral message list. System messages become one
// text block each rather than one merged string: keeping them separate is what
// lets a breakpoint sit between the invariant system prompt and a rolling
// summary that changes under it, so compaction costs the summary's cache and
// not the prompt's. Consecutive tool results still merge into one user message,
// which is the shape the API requires.
func toAnthropic(messages []Message) (system []anthContent, out []anthMessage) {
	var marks []cacheSite
	for _, m := range messages {
		switch m.Role {
		case "system":
			system = append(system, anthContent{Type: "text", Text: m.Content})
			if m.CacheMark {
				marks = append(marks, cacheSite{msg: -1, block: len(system) - 1})
			}
			continue
		case "user":
			blocks := []anthContent{{Type: "text", Text: m.Content}}
			for _, img := range m.Images {
				blocks = append(blocks, anthContent{Type: "image", Source: &anthImageSource{
					Type: "base64", MediaType: img.MediaType, Data: img.Data,
				}})
			}
			out = append(out, anthMessage{Role: "user", Content: blocks})
		case "assistant":
			var blocks []anthContent
			if m.Content != "" {
				blocks = append(blocks, anthContent{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Args
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, anthContent{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: input})
			}
			if len(blocks) == 0 {
				blocks = []anthContent{{Type: "text", Text: ""}}
			}
			out = append(out, anthMessage{Role: "assistant", Content: blocks})
		case "tool":
			block := anthContent{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Content}
			if n := len(out); n > 0 && out[n-1].Role == "user" && out[n-1].Content[0].Type == "tool_result" {
				out[n-1].Content = append(out[n-1].Content, block)
			} else {
				out = append(out, anthMessage{Role: "user", Content: []anthContent{block}})
			}
		}
		// The mark rides the last block the message produced. Roles are
		// named rather than inferred from len(out): an unrecognized role
		// appends nothing, and marking then would pin the breakpoint to
		// somebody else's message.
		if m.CacheMark && len(out) > 0 && (m.Role == "user" || m.Role == "assistant" || m.Role == "tool") {
			n := len(out) - 1
			marks = append(marks, cacheSite{msg: n, block: len(out[n].Content) - 1})
		}
	}
	applyCacheMarks(system, out, marks)
	return system, out
}

// applyCacheMarks writes the collected breakpoints, thinned to the number the
// API accepts. When there are too many it keeps the first — the tools and
// system prefix, which every later request re-reads whole — and the most
// recent, which is where a growing request diverges from the last one.
func applyCacheMarks(system []anthContent, out []anthMessage, marks []cacheSite) {
	if len(marks) > maxCacheBreakpoints {
		kept := append([]cacheSite{marks[0]}, marks[len(marks)-(maxCacheBreakpoints-1):]...)
		marks = kept
	}
	for _, s := range marks {
		if s.block < 0 {
			continue
		}
		if s.msg < 0 {
			if s.block < len(system) {
				system[s.block].CacheControl = ephemeralCache()
			}
			continue
		}
		if s.msg < len(out) && s.block < len(out[s.msg].Content) {
			out[s.msg].Content[s.block].CacheControl = ephemeralCache()
		}
	}
}

func (p *Anthropic) Chat(ctx context.Context, req *Request) (*Response, error) {
	system, messages := toAnthropic(req.Messages)
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	body := anthRequest{Model: p.model, MaxTokens: maxTokens, System: system, Messages: messages}
	if req.Temperature != 0 {
		t := req.Temperature
		body.Temperature = &t
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, anthTool{Name: t.Name, Description: t.Description, InputSchema: t.Parameters})
	}
	if !req.NoReasoning {
		p.applyThinking(&body)
	}

	body.Stream = !p.noStream

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reqCtx, watch := watchStall(ctx, p.stall)
	defer watch.stop()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.apiBase+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if body.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	Identify(httpReq.Header)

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

	var parsed anthResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, &APIError{Provider: p.Name(), Reason: ReasonFormat, Err: fmt.Errorf("decode response: %w", err)}
	}
	out := p.response(parsed.StopReason, parsed.Usage)
	for _, block := range parsed.Content {
		switch block.Type {
		case "text":
			out.Content += block.Text
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: block.ID, Name: block.Name, Args: block.Input})
		}
	}
	// A server that ignored the stream flag still owes the caller its text.
	req.emit(out.Content)
	return out, nil
}

// response builds the neutral reply's envelope. InputTokens here is only
// what was not served from or written to the cache, so the whole input is
// the three added together. Reporting it any other way would make a
// well-cached turn look like it read almost nothing, and the meter would
// price it that way too.
func (p *Anthropic) response(stopReason string, u anthUsage) *Response {
	return &Response{
		FinishReason: stopReason,
		Usage: Usage{
			PromptTokens:     u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
			CompletionTokens: u.OutputTokens,
			CacheReadTokens:  u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
		},
		Model: p.model,
	}
}

// anthEvent is one event of a streamed message. Which fields are set depends
// on its type.
type anthEvent struct {
	Type    string `json:"type"`
	Message struct {
		Usage anthUsage `json:"usage"`
	} `json:"message"`
	Index        int         `json:"index"`
	ContentBlock anthContent `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage anthUsage `json:"usage"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// anthErrorStatus maps a streamed error's type to the status the same
// failure would have carried had it come back as a response, so it is
// classified — and failed over or not — the same way.
var anthErrorStatus = map[string]int{
	"invalid_request_error": 400,
	"authentication_error":  401,
	"permission_error":      403,
	"not_found_error":       404,
	"request_too_large":     413,
	"rate_limit_error":      429,
	"api_error":             500,
	"overloaded_error":      529,
}

// readStream assembles a streamed message, passing its text on as it comes.
// Content arrives as blocks opened, filled by deltas and closed, each keyed
// by index; a tool call's input arrives as fragments of JSON that only parse
// once the block is closed.
func (p *Anthropic) readStream(ctx context.Context, body io.Reader, req *Request, watch *stallWatch) (*Response, error) {
	type block struct {
		kind  string
		text  strings.Builder
		id    string
		name  string
		input strings.Builder
	}
	var (
		blocks  []*block
		byIndex = map[int]*block{}
		usage   anthUsage
		stop    string
		ended   bool
		failure error
	)
	err := readSSE(body, func(_, data string) error {
		var ev anthEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil
		}
		switch ev.Type {
		case "message_start":
			usage.merge(ev.Message.Usage)
		case "content_block_start":
			b := &block{kind: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
			if b.kind == "text" && ev.ContentBlock.Text != "" {
				b.text.WriteString(ev.ContentBlock.Text)
				req.emit(ev.ContentBlock.Text)
			}
			byIndex[ev.Index] = b
			blocks = append(blocks, b)
		case "content_block_delta":
			watch.touch()
			b := byIndex[ev.Index]
			if b == nil {
				return nil
			}
			switch ev.Delta.Type {
			case "text_delta":
				b.text.WriteString(ev.Delta.Text)
				req.emit(ev.Delta.Text)
			case "input_json_delta":
				b.input.WriteString(ev.Delta.PartialJSON)
			}
		case "message_delta":
			watch.touch()
			if ev.Delta.StopReason != "" {
				stop = ev.Delta.StopReason
			}
			usage.merge(ev.Usage)
		case "message_stop":
			ended = true
			return errStopStream
		case "error":
			status := anthErrorStatus[ev.Error.Type]
			if status == 0 {
				status = 500
			}
			failure = ClassifyStatus(p.Name(), status, data)
			return errStopStream
		}
		return nil
	})
	if failure != nil {
		return nil, failure
	}
	if err != nil && !errors.Is(err, errStopStream) {
		return nil, streamError(p.Name(), ctx, err)
	}
	if !ended {
		return nil, &APIError{Provider: p.Name(), Reason: ReasonNetwork, Err: errTruncated}
	}
	out := p.response(stop, usage)
	for _, b := range blocks {
		switch b.kind {
		case "text":
			out.Content += b.text.String()
		case "tool_use":
			args := map[string]any{}
			malformed := false
			if in := strings.TrimSpace(b.input.String()); in != "" {
				// Kept as a call even when it does not decode, for the reason
				// the OpenAI dialect gives: a tool_use with no result beside it
				// is a request the next turn rejects.
				if json.Unmarshal([]byte(in), &args) != nil {
					args = map[string]any{}
					malformed = true
				}
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: b.id, Name: b.name, Args: args, Malformed: malformed})
		}
	}
	return out, nil
}
