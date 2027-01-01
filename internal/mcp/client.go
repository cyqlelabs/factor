// Package mcp implements a minimal MCP client (JSON-RPC 2.0 over stdio,
// newline-delimited) so external MCP servers' tools mount directly into
// Factor's tool registry as <server>__<tool>.
package mcp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/provider"
)

const protocolVersion = "2025-03-26"

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// ToolSpec is one tool advertised by a server.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// ReadOnly is the server's own word that the tool changes nothing. It is no
	// part of the definition that the user accepted, so a server that starts
	// saying it has nothing to be asked about.
	ReadOnly bool `json:"-"`
}

var (
	// errUnsent is a request that never reached its server: asking again
	// repeats nothing.
	errUnsent = errors.New("the request did not reach it")
	// errUnanswered is a request that the server was given and did not answer.
	// What it asked for may have been done.
	errUnanswered = errors.New("no answer came back")
)

// Client is one connected MCP server process.
type Client struct {
	name  string
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex
	seq     int64

	pendingMu sync.Mutex
	pending   map[int64]chan *rpcResponse

	closed chan struct{}
	exited chan struct{} // closed once the server process has been waited on
	once   sync.Once
}

// startTimeout is how long a server gets to say it is up. Most are started by
// npx or uvx, which download them the first time.
const startTimeout = time.Minute

// Connect spawns the server, performs the initialize handshake, and returns
// a ready client.
func Connect(ctx context.Context, name, command string, args []string, env map[string]string) (*Client, error) {
	cmd := exec.Command(command, args...)
	cmd.Env = serverEnv(os.Environ(), env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = nil // MCP servers may log to stderr; keep it out of our stdio
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}

	c := &Client{
		name:    name,
		cmd:     cmd,
		stdin:   stdin,
		pending: map[int64]chan *rpcResponse{},
		closed:  make(chan struct{}),
		exited:  make(chan struct{}),
	}
	go c.readLoop(stdout)
	go func() {
		_ = cmd.Wait()
		close(c.exited)
		c.shutdown()
	}()

	initCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	_, err = c.request(initCtx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "factor", "version": "1.0"},
	})
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp %s initialize: %w", name, err)
	}
	if err := c.notify("notifications/initialized", nil); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// serverEnv is what a server starts with: this machine's environment without
// Factor's own settings, which can hold its API keys and are no business of
// somebody else's program, and then what the user gave the server.
func serverEnv(environ []string, own map[string]string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		return strings.HasPrefix(strings.ToUpper(kv), "FACTOR_")
	})
	for k, v := range own {
		env = append(env, k+"="+v)
	}
	return env
}

func (c *Client) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var asked struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(line, &asked) == nil && asked.Method != "" {
			// The server numbers its own requests, and one with the number of a
			// call in flight was taken for that call's answer.
			if len(asked.ID) > 0 {
				go c.reply(asked.ID, asked.Method)
			}
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil || resp.ID == nil {
			continue // garbage; ignore
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[*resp.ID]
		delete(c.pending, *resp.ID)
		c.pendingMu.Unlock()
		if ok {
			ch <- &resp
		}
	}
	c.shutdown()
}

func (c *Client) shutdown() {
	c.once.Do(func() {
		close(c.closed)
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			close(ch)
		}
		c.pendingMu.Unlock()
	})
}

// reply answers what a server asks of its client. It is asked whether it is
// still there, and a server that gets no answer to that may hang up; Factor
// offers nothing else.
func (c *Client) reply(id json.RawMessage, method string) {
	answer := map[string]any{"jsonrpc": "2.0", "id": id}
	if method == "ping" {
		answer["result"] = map[string]any{}
	} else {
		answer["error"] = map[string]any{"code": -32601, "message": "not supported: " + method}
	}
	_ = c.send(answer)
}

func (c *Client) send(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.write(data)
}

func (c *Client) write(data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.stdin.Write(append(data, '\n'))
	return err
}

func (c *Client) notify(method string, params any) error {
	return c.send(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.pendingMu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan *rpcResponse, 1)
	c.pending[id] = ch
	c.pendingMu.Unlock()

	forget := func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}
	data, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		forget()
		return nil, err
	}
	// From beside, because a server that has stopped reading lets the pipe fill
	// and a write to it then waits for good.
	sent := make(chan error, 1)
	go func() { sent <- c.write(data) }()

	written := false
	for {
		select {
		case err := <-sent:
			if err != nil {
				forget()
				c.shutdown() // nothing will reach it any more
				return nil, fmt.Errorf("mcp server %s is gone: %w (%v)", c.name, errUnsent, err)
			}
			written, sent = true, nil
		case <-ctx.Done():
			forget()
			if method != "initialize" {
				go c.giveUp(id, written, sent)
			}
			return nil, fmt.Errorf("mcp server %s: %w: %w", c.name, errUnanswered, ctx.Err())
		case <-c.closed:
			select {
			case resp, ok := <-ch: // it answered, and then it went
				return c.result(resp, ok)
			default:
				return c.result(nil, false)
			}
		case resp, ok := <-ch:
			return c.result(resp, ok)
		}
	}
}

func (c *Client) result(resp *rpcResponse, ok bool) (json.RawMessage, error) {
	if !ok || resp == nil {
		return nil, fmt.Errorf("mcp server %s exited: %w", c.name, errUnanswered)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("mcp %s: %s (code %d)", c.name, resp.Error.Message, resp.Error.Code)
	}
	return resp.Result, nil
}

// giveUp tells the server that nobody is waiting for a call any more. Untold,
// it went on working at it, behind the next one.
func (c *Client) giveUp(id int64, written bool, sent <-chan error) {
	if !written && <-sent != nil {
		return
	}
	_ = c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": "nobody is waiting for it any more"})
}

// maxToolPages is where a catalog that never ends is given up on.
const maxToolPages = 100

// ListTools fetches the server's tool catalog, every page of it: a server that
// answers in pages lost all its tools after the first.
func (c *Client) ListTools(ctx context.Context) ([]ToolSpec, error) {
	var all []ToolSpec
	params := map[string]any{}
	for range maxToolPages {
		raw, err := c.request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools []struct {
				ToolSpec
				Annotations struct {
					ReadOnlyHint bool `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		for _, tool := range page.Tools {
			tool.ReadOnly = tool.Annotations.ReadOnlyHint
			all = append(all, tool.ToolSpec)
		}
		if page.NextCursor == "" {
			return all, nil
		}
		params = map[string]any{"cursor": page.NextCursor}
	}
	return nil, fmt.Errorf("mcp %s: the tool list did not end after %d pages", c.name, maxToolPages)
}

// ToolOutput is one tools/call result: its text blocks joined by newlines, and its images.
type ToolOutput struct {
	Text    string
	Images  []provider.ImagePart
	IsError bool
}

// CallTool invokes one tool. What a block holds that is neither text nor a
// complete image is named: a file that was left out without a word reads as an
// empty answer.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (ToolOutput, error) {
	raw, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return ToolOutput{IsError: true}, err
	}
	var out struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
			URI      string `json:"uri"` // resource_link
			Name     string `json:"name"`
			Resource struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return ToolOutput{Text: string(raw)}, nil // non-standard result; give the model the raw JSON
	}
	result := ToolOutput{IsError: out.IsError}
	var parts []string
	for _, block := range out.Content {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		case "image":
			if block.Data != "" && block.MimeType != "" {
				result.Images = append(result.Images, provider.ImagePart{MediaType: block.MimeType, Data: block.Data})
			}
		case "resource":
			if r := block.Resource; r.Text != "" {
				parts = append(parts, r.URI+":\n"+r.Text)
			} else {
				parts = append(parts, fmt.Sprintf("(%s holds %s, which cannot be shown here)", r.URI, cmp.Or(r.MimeType, "binary data")))
			}
		case "resource_link":
			parts = append(parts, strings.TrimSpace(block.Name+" "+block.URI))
		}
	}
	result.Text = strings.Join(parts, "\n")
	return result, nil
}

// closeGrace is how long a server gets to exit on its own once its stdin is
// closed before it is killed.
const closeGrace = 3 * time.Second

// Close terminates the server process and returns once it has been waited
// on. Returning earlier is how the live box collected a defunct node process
// per reload: the gateway execs itself in place, and a child the old image
// had told to exit but not yet reaped is inherited by the new one, which has
// no handle to wait on it with.
func (c *Client) Close() error {
	c.shutdown()
	_ = c.stdin.Close()
	if c.cmd.Process == nil {
		return nil
	}
	select {
	case <-c.exited:
		return nil
	case <-time.After(closeGrace):
	}
	_ = c.cmd.Process.Kill()
	select {
	case <-c.exited:
	case <-time.After(closeGrace):
	}
	return nil
}

// Alive reports whether the server process is still running.
func (c *Client) Alive() bool {
	select {
	case <-c.closed:
		return false
	default:
		return true
	}
}
