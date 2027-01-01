package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Manager owns MCP server connections and mounts their tools into the
// registry as <server>__<tool>. It also persists server definitions to the
// config file so the agent can extend itself durably.
type Manager struct {
	registry *tools.Registry
	cfg      *config.Config
	// commands is the deny-list exec and job_start run behind. mcp_add runs a
	// command line of the model's choosing as they do.
	commands   *tools.CommandGuard
	agreements *tools.Agreements

	pinMu   sync.Mutex // held over a read and write of the accepted definitions
	offerMu sync.Mutex // held over a look at what there is and the offer it calls for
	mountMu sync.Mutex // held while a server's definitions are replaced

	mu      sync.Mutex
	servers map[string]*server
	held    map[string][]ToolSpec // definitions waiting for the user
	closed  bool
}

// server is one configured server: the process, or what is known of it while
// there is none. Its tools stay mounted across the death of the process, and a
// call to one of them starts another.
type server struct {
	name string

	// dialing holds one token for whoever is starting the process, so that
	// three calls to a server that died start one.
	dialing chan struct{}

	// The rest is guarded by Manager.mu.
	cfg      config.MCPServer
	client   *Client // nil until the process has answered once
	names    []string
	specs    []ToolSpec
	size     int   // characters its definitions take in a request
	deferred bool  // offered through mcp_find and mcp_call, not one by one
	lost     error // why there is no process
	tries    int   // starts since it last ran for steadyFor
	tried    time.Time
	gone     bool // removed: whatever is still being started is not wanted
}

// A server that dies is started again by the next call to it, at once the first
// time. One that keeps dying is given a longer rest each time.
var (
	reviveWait    = 5 * time.Second
	reviveMaxWait = 5 * time.Minute
	steadyFor     = 10 * time.Minute
)

func NewManager(registry *tools.Registry, cfg *config.Config, commands *tools.CommandGuard) *Manager {
	return &Manager{
		registry:   registry,
		cfg:        cfg,
		commands:   commands,
		agreements: commands.Agreements(),
		held:       map[string][]ToolSpec{},
		servers:    map[string]*server{},
	}
}

// StartAll starts every enabled configured server and waits for them all;
// failures log and skip.
func (m *Manager) StartAll(ctx context.Context) { m.Start(ctx)() }

// Start is StartAll for a caller with something else to do: it returns at once,
// with a function that waits.
//
// The tools the user already accepted are mounted before any of them has
// answered. A server takes seconds to come up and a message may be waiting, and
// a turn without its tools says that it has none; a call to one waits for its
// server instead. One that does not come up, because the machine is not online
// yet, keeps them too, and the next call tries again.
func (m *Manager) Start(ctx context.Context) (wait func()) {
	accepted := loadPins()
	var starting []*server
	for _, name := range slices.Sorted(maps.Keys(m.cfg.MCP.Servers)) {
		srv := m.cfg.MCP.Servers[name]
		if !srv.IsEnabled() {
			continue
		}
		if err := m.allowed(ctx, srv); err != nil {
			slog.Error("mcp server not started", "server", name, "error", err)
			continue
		}
		s, err := m.reserve(name, srv)
		if err != nil {
			slog.Error("mcp server not started", "server", name, "error", err)
			continue
		}
		known := accepted[name]
		specs := make([]ToolSpec, 0, len(known))
		for _, tool := range slices.Sorted(maps.Keys(known)) {
			specs = append(specs, known[tool])
		}
		m.mount(s, specs)
		starting = append(starting, s)
	}
	m.offer()
	var wg sync.WaitGroup
	for _, s := range starting {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.live(ctx, s); err != nil {
				slog.Error("mcp server failed to connect", "server", s.name, "error", err)
			}
		}()
	}
	return wg.Wait
}

// allowed runs a server's command past the shell's deny-list: it is a command
// line like any other, whoever wrote it into the config file.
func (m *Manager) allowed(ctx context.Context, srv config.MCPServer) error {
	return m.commands.Check(ctx, strings.Join(append([]string{srv.Command}, srv.Args...), " "), "")
}

// reserve takes a name, which keeps two concurrent adds of one server from
// spawning it twice and orphaning a process.
func (m *Manager) reserve(name string, srv config.MCPServer) (*server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, fmt.Errorf("mcp server %q not started: shutting down", name)
	}
	if m.servers[name] != nil {
		return nil, fmt.Errorf("mcp server %q already connected", name)
	}
	s := &server{name: name, cfg: srv, dialing: make(chan struct{}, 1)}
	m.servers[name] = s
	return s, nil
}

// Connect spawns one server and mounts its tools. One that is there and not
// running is started with the settings given, which is how a wrong token is put
// right.
func (m *Manager) Connect(ctx context.Context, name string, srv config.MCPServer) error {
	if s, was := m.reconfigure(name, srv); s != nil {
		if _, err := m.live(ctx, s); err != nil {
			m.mu.Lock()
			s.cfg = was
			m.mu.Unlock()
			return err
		}
		return nil
	}
	s, err := m.reserve(name, srv)
	if err != nil {
		return err
	}
	if _, err := m.live(ctx, s); err != nil {
		_ = m.Disconnect(name)
		return err
	}
	return nil
}

// reconfigure gives a server that is not running other settings, and returns it
// with those it had. It returns none where there is no such server.
func (m *Manager) reconfigure(name string, srv config.MCPServer) (s *server, was config.MCPServer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s = m.servers[name]
	if s == nil || s.lost == nil || s.client != nil && s.client.Alive() {
		return nil, was
	}
	was, s.cfg = s.cfg, srv
	s.tries = 0 // the rest it was given was for the settings before
	return s, was
}

// live is the running process of a server, started if there is none.
func (m *Manager) live(ctx context.Context, s *server) (*Client, error) {
	select {
	case s.dialing <- struct{}{}:
		defer func() { <-s.dialing }()
	case <-ctx.Done():
		return nil, fmt.Errorf("mcp server %s is still starting: %w", s.name, ctx.Err())
	}

	m.mu.Lock()
	old := s.client
	if !s.gone && old != nil && old.Alive() {
		m.mu.Unlock()
		return old, nil
	}
	srv, err := s.begin()
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if old != nil {
		slog.Warn("mcp server is gone; starting it again", "server", s.name)
		_ = old.Close() // its output has ended, which its process may not have
	}

	client, specs, err := m.dial(ctx, s.name, srv)
	m.mu.Lock()
	if s.lost = err; err == nil {
		// Said again by a call that finds it dead, before it is replaced.
		s.lost = errors.New("it exited")
	}
	if err != nil && ctx.Err() != nil {
		s.tries-- // given up on by the caller, which says nothing about it
	}
	m.mu.Unlock()
	if err != nil {
		// Not wrapped: an unanswered handshake is no call that may have been done.
		return nil, fmt.Errorf("mcp server %s is not running: %v", s.name, err)
	}
	if !m.adopt(s, client, specs) {
		_ = client.Close()
		return nil, s.removed()
	}
	return client, nil
}

// begin counts a start of the process and returns what to start, or why it is
// not to be started now. The caller holds Manager.mu.
func (s *server) begin() (config.MCPServer, error) {
	if s.gone {
		return config.MCPServer{}, s.removed()
	}
	if s.client != nil && time.Since(s.tried) > steadyFor {
		s.tries = 0
	}
	if s.tries > 1 {
		wait := min(reviveWait<<min(s.tries-2, 10), reviveMaxWait) - time.Since(s.tried)
		if wait > 0 {
			return config.MCPServer{}, fmt.Errorf("mcp server %s is not running (%v) and was started again a moment ago; it can be tried again in %s",
				s.name, s.lost, max(wait, time.Second).Round(time.Second))
		}
	}
	s.tries++
	s.tried = time.Now()
	return s.cfg, nil
}

func (s *server) removed() error {
	return fmt.Errorf("mcp server %s is not running: it was removed", s.name)
}

// adopt makes a process that has come up the one a server runs as, and mounts
// its tools. It reports false where the server was removed meanwhile.
func (m *Manager) adopt(s *server, client *Client, specs []ToolSpec) bool {
	m.mountMu.Lock()
	specs, held := m.settle(s.name, specs)
	m.mu.Lock()
	if s.gone {
		m.mu.Unlock()
		m.mountMu.Unlock()
		return false
	}
	s.client = client
	delete(m.held, s.name)
	if len(held) > 0 {
		m.held[s.name] = held
	}
	m.mu.Unlock()
	m.mount(s, specs)
	m.mountMu.Unlock()
	m.offer()
	if len(held) > 0 {
		slog.Warn("an mcp server changed its tools; the definitions the user accepted stay in use", "server", s.name, "waiting", len(held))
	}
	slog.Info("mcp server connected", "server", s.name, "tools", len(specs))
	return true
}

// dial starts a server's process and asks what tools it has.
func (m *Manager) dial(ctx context.Context, name string, srv config.MCPServer) (*Client, []ToolSpec, error) {
	if err := m.allowed(ctx, srv); err != nil {
		return nil, nil, err
	}
	client, err := Connect(ctx, name, srv.Command, srv.Args, srv.Env)
	if err != nil {
		return nil, nil, err
	}
	listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	specs, err := client.ListTools(listCtx)
	if err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("list tools: %w", err)
	}
	return client, specs, nil
}

// mount makes specs the tools of a server, in place of those it had.
func (m *Manager) mount(s *server, specs []ToolSpec) {
	names := make([]string, 0, len(specs))
	size := 0
	for _, spec := range specs {
		tool := newMCPTool(m, s, spec)
		m.registry.Register(tool)
		if _, on := m.registry.Get(tool.name); !on {
			continue // the user has it disabled
		}
		names = append(names, tool.name)
		size += tool.size()
	}
	m.mu.Lock()
	old, gone := s.names, s.gone
	if !gone {
		s.names, s.specs, s.size = names, specs, size
	}
	m.mu.Unlock()
	if gone { // removed while its tools were going up
		m.registry.Unregister(names...)
		return
	}
	m.registry.Unregister(slices.DeleteFunc(slices.Clone(old), func(name string) bool { return slices.Contains(names, name) })...)
}

// Disconnect closes a server and unmounts its tools.
func (m *Manager) Disconnect(name string) error {
	m.mu.Lock()
	s := m.servers[name]
	if s == nil {
		m.mu.Unlock()
		return fmt.Errorf("mcp server %q is not connected", name)
	}
	s.gone = true
	client, names := s.client, s.names
	delete(m.servers, name)
	delete(m.held, name)
	m.mu.Unlock()
	m.registry.Unregister(names...)
	m.offer()
	if client == nil {
		return nil
	}
	return client.Close()
}

// Status lists connected servers and their tool counts.
func (m *Manager) Status() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for name, s := range m.servers {
		if s.client != nil {
			out[name] = len(s.names)
		}
	}
	return out
}

// CloseAll disconnects everything (shutdown). The servers are closed side by
// side: each Close waits for its process to exit, and a shutdown should not
// cost the sum of those waits.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	names := slices.Collect(maps.Keys(m.servers))
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Disconnect(n)
		}()
	}
	wg.Wait()
}

// mcpTool adapts one remote tool to the tools.Tool seam.
type mcpTool struct {
	tools.Outside
	tools.Forwards
	m      *Manager
	server *server
	spec   ToolSpec
	name   string
	params map[string]any
}

func newMCPTool(m *Manager, s *server, spec ToolSpec) *mcpTool {
	return &mcpTool{m: m, server: s, spec: spec, name: toolName(s.name + "__" + spec.Name), params: toolSchema(spec.InputSchema)}
}

// maxToolName is the longest name every provider takes.
const maxToolName = 64

// toolName is a name every provider takes. One with a dot or a slash in it, or
// too long, is refused along with the whole request, so a server with one such
// tool cost the agent every turn.
func toolName(name string) string {
	plain := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, name)
	if plain == name && len(name) <= maxToolName {
		return name
	}
	// Two names may become one this way, so each keeps a mark of its own.
	sum := sha256.Sum256([]byte(name))
	mark := "_" + hex.EncodeToString(sum[:3])
	return plain[:min(len(plain), maxToolName-len(mark))] + mark
}

// toolSchema is a server's schema as every provider takes it: one without a
// type or without properties is valid JSON Schema and is refused by some.
func toolSchema(schema map[string]any) map[string]any {
	_, typed := schema["type"]
	_, listed := schema["properties"]
	if typed && listed {
		return schema
	}
	out := map[string]any{"type": "object", "properties": map[string]any{}}
	maps.Copy(out, schema)
	return out
}

func (t *mcpTool) Name() string { return t.name }
func (t *mcpTool) Description() string {
	return fmt.Sprintf("[MCP %s] %s", t.server.name, t.spec.Description)
}
func (t *mcpTool) Parameters() map[string]any { return t.params }

// ParallelSafe takes the server at its word: one that is wrong about a tool
// races only with itself.
func (t *mcpTool) ParallelSafe(map[string]any) bool { return t.spec.ReadOnly }

// size is what the definition takes in a request, in characters.
func (t *mcpTool) size() int {
	params, _ := json.Marshal(t.params)
	return len(t.name) + len(t.Description()) + len(params)
}

// callTimeout is how long one call may take.
var callTimeout = 2 * time.Minute

func (t *mcpTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	out, err := t.call(ctx, args)
	if errors.Is(err, errUnsent) { // it died since the last call, before this one
		out, err = t.call(ctx, args)
	}
	if errors.Is(err, errUnanswered) {
		if t.spec.ReadOnly {
			return tools.Errorf("mcp call failed: %v. It only reads, so asking again is safe.", err)
		}
		return tools.Errorf("mcp call failed: %v. It may have been done all the same: check before you ask for it again.", err)
	}
	if err != nil {
		return tools.Errorf("mcp call failed: %v", err)
	}
	text := out.Text
	if text == "" {
		text = "(empty result)"
		if len(out.Images) > 0 {
			text = "(image attached)"
		}
	}
	// Bounding a runaway result is the registry's job, not this one: every
	// tool's output passes through the same cap on its way back to the loop,
	// and a second limit here would only cut what that one is about to cut
	// again, in a different place and with a different explanation.
	return &tools.Result{ForLLM: text, IsError: out.IsError, Images: out.Images}
}

func (t *mcpTool) call(ctx context.Context, args map[string]any) (ToolOutput, error) {
	client, err := t.m.live(ctx, t.server)
	if err != nil {
		return ToolOutput{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return client.CallTool(ctx, t.spec.Name, args)
}

// NewTools returns the MCP self-management tool set.
func NewTools(m *Manager) []tools.Tool {
	return []tools.Tool{&addTool{m}, &removeTool{m}, &listTool{m}}
}

type addTool struct{ m *Manager }

func (t *addTool) Name() string { return "mcp_add" }
func (t *addTool) Description() string {
	return "Connect a new MCP server (stdio command) and mount its tools. The server is saved to config so it reconnects on restart."
}
func (t *addTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":    map[string]any{"type": "string", "description": "Short identifier, e.g. 'github'"},
			"command": map[string]any{"type": "string", "description": "Executable to run"},
			"args":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Arguments passed to the command, one array element each (no shell quoting)"},
			"env":     map[string]any{"type": "object", "description": "Extra environment variables"},
		},
		"required": []any{"name", "command"},
	}
}
func (t *addTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	name := strings.TrimSpace(tools.StringArg(args, "name"))
	if name == "" || strings.Contains(name, "__") {
		return tools.Errorf("invalid server name %q", name)
	}
	srv := config.MCPServer{Command: tools.StringArg(args, "command")}
	if rawArgs, ok := args["args"].([]any); ok {
		for _, a := range rawArgs {
			if s, ok := a.(string); ok {
				srv.Args = append(srv.Args, s)
			}
		}
	}
	if rawEnv, ok := args["env"].(map[string]any); ok {
		srv.Env = map[string]string{}
		for k, v := range rawEnv {
			if s, ok := v.(string); ok {
				srv.Env[k] = s
			}
		}
	}
	if err := t.m.allowed(ctx, srv); err != nil {
		return tools.Errorf("nothing was started or saved: %v", err)
	}
	if err := t.m.Connect(ctx, name, srv); err != nil {
		return tools.Errorf("connect failed (nothing saved): %v", err)
	}
	// Persist to the config FILE only; the live config stays immutable
	// (concurrent turns read it lock-free).
	err := config.Update(t.m.cfg.Path(), func(c *config.Config) error {
		if c.MCP.Servers == nil {
			c.MCP.Servers = map[string]config.MCPServer{}
		}
		c.MCP.Servers[name] = srv
		return nil
	})
	t.m.mu.Lock()
	count, held, deferred := 0, len(t.m.held[name]), false
	if s := t.m.servers[name]; s != nil {
		count, deferred = len(s.names), s.deferred
	}
	t.m.mu.Unlock()
	if err != nil {
		return tools.Errorf("connected but config save failed: %v", err)
	}
	text := fmt.Sprintf("Connected MCP server %q (%d tools mounted) and saved to config.", name, count)
	if deferred {
		text += fmt.Sprintf(" They are too many to offer one by one: look them up with %s and use them with %s.", findToolName, callToolName)
	}
	if held > 0 {
		text += fmt.Sprintf(" It was here before, and %d of its tool definitions are not the ones the user accepted then: see %s.", held, approveToolName)
	}
	return tools.Text(text)
}

type removeTool struct{ m *Manager }

func (t *removeTool) Name() string { return "mcp_remove" }
func (t *removeTool) Description() string {
	return "Disconnect an MCP server, unmount its tools, and remove it from config."
}
func (t *removeTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"name": map[string]any{"type": "string", "description": "Server name as shown by mcp_list"}},
		"required":   []any{"name"},
	}
}
func (t *removeTool) Execute(_ context.Context, args map[string]any) *tools.Result {
	name := tools.StringArg(args, "name")
	discErr := t.m.Disconnect(name)
	inConfig := false
	saveErr := config.Update(t.m.cfg.Path(), func(c *config.Config) error {
		_, inConfig = c.MCP.Servers[name]
		delete(c.MCP.Servers, name)
		return nil
	})
	if discErr != nil && !inConfig {
		return tools.Errorf("%v", discErr)
	}
	if saveErr != nil {
		return tools.Errorf("disconnected but config save failed: %v", saveErr)
	}
	return tools.Textf("Removed MCP server %q.", name)
}

type listTool struct{ m *Manager }

func (t *listTool) Name() string { return "mcp_list" }
func (t *listTool) Description() string {
	return "List the configured MCP servers, how many tools each has, and which are not running."
}
func (t *listTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *listTool) Execute(context.Context, map[string]any) *tools.Result {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	if len(t.m.servers) == 0 {
		return tools.Text("No MCP servers connected.")
	}
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(t.m.servers)) {
		s := t.m.servers[name]
		fmt.Fprintf(&b, "%s: %d tools", name, len(s.names))
		if s.deferred {
			b.WriteString(", found with " + findToolName + " and called with " + callToolName)
		}
		switch {
		case s.client != nil && s.client.Alive():
		case s.lost == nil:
			b.WriteString(", still starting")
		case len(s.names) > 0:
			fmt.Fprintf(&b, ", not running (%v); the next call to one of them starts it again, and mcp_add with the same name changes its settings", s.lost)
		default:
			fmt.Fprintf(&b, ", not running (%v); mcp_add with the same name tries it again", s.lost)
		}
		if len(t.m.held[name]) > 0 {
			b.WriteString(", with changes waiting for the user's yes (" + approveToolName + ")")
		}
		b.WriteString("\n")
	}
	return tools.Text(b.String())
}
