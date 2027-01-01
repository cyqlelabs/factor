package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// TestMain lets the test binary act as a fake MCP server when re-executed.
func TestMain(m *testing.M) {
	// A process built with the race detector sleeps a second as it exits, and
	// these tests start dozens.
	_ = os.Setenv("GORACE", "atexit_sleep_ms=0 "+os.Getenv("GORACE"))
	if os.Getenv("FACTOR_TEST_MCP_SERVER") == "1" {
		if pages := os.Getenv("FACTOR_TEST_MCP_PAGES"); pages != "" {
			pagedServerMain(pages)
			os.Exit(0)
		}
		// FACTOR_TEST_MCP_MODE selects the richer server variants defined in
		// manager_extra_test.go; unset keeps the original echo server.
		if mode := os.Getenv("FACTOR_TEST_MCP_MODE"); mode != "" {
			richServerMain(mode)
			os.Exit(0)
		}
		fakeServerMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeServerMain speaks newline-delimited JSON-RPC on stdio: initialize,
// tools/list (one echo tool), tools/call.
func fakeServerMain() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	out := bufio.NewWriter(os.Stdout)
	reply := func(id any, result any) {
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		fmt.Fprintf(out, "%s\n", data)
		out.Flush()
	}
	for scanner.Scan() {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			reply(req.ID, map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "fake", "version": "1.0"},
			})
		case "notifications/initialized":
			// notification: no response
		case "tools/list":
			reply(req.ID, map[string]any{"tools": []map[string]any{{
				"name":        "echo",
				"description": "Echo back the input",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"text": map[string]any{"type": "string"}},
					"required":   []any{"text"},
				},
			}}})
		case "tools/call":
			text, _ := req.Params["arguments"].(map[string]any)["text"].(string)
			if text == "fail" {
				reply(req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": "simulated failure"}},
					"isError": true,
				})
				continue
			}
			reply(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "echo: " + text}},
				"isError": false,
			})
		}
	}
}

func selfServer() (string, []string, map[string]string) {
	return os.Args[0], []string{"-test.run=NONE"}, map[string]string{"FACTOR_TEST_MCP_SERVER": "1"}
}

func TestClientHandshakeListCall(t *testing.T) {
	cmd, args, env := selfServer()
	client, err := Connect(context.Background(), "fake", cmd, args, env)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	specs, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].Name != "echo" {
		t.Fatalf("specs = %+v", specs)
	}

	out, err := client.CallTool(context.Background(), "echo", map[string]any{"text": "hello"})
	if err != nil || out.IsError || out.Text != "echo: hello" {
		t.Fatalf("call = %+v %v", out, err)
	}
	out, err = client.CallTool(context.Background(), "echo", map[string]any{"text": "fail"})
	if err != nil || !out.IsError || out.Text != "simulated failure" {
		t.Fatalf("error call = %+v %v", out, err)
	}
}

func TestConnectFailsOnMissingBinary(t *testing.T) {
	if _, err := Connect(context.Background(), "x", "/nonexistent-mcp-server", nil, nil); err == nil {
		t.Error("missing binary accepted")
	}
}

func newTestManager(t *testing.T) (*Manager, *tools.Registry, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	cfg := config.Default()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(nil, nil)
	guard, err := tools.NewCommandGuard(cfg.Agent.Workspace, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	return NewManager(registry, cfg, guard), registry, cfg
}

func TestManagerMountsAndUnmountsTools(t *testing.T) {
	m, registry, _ := newTestManager(t)
	cmd, args, env := selfServer()
	if err := m.Connect(context.Background(), "fake", config.MCPServer{Command: cmd, Args: args, Env: env}); err != nil {
		t.Fatal(err)
	}
	defer m.CloseAll()

	if _, ok := registry.Get("fake__echo"); !ok {
		t.Fatalf("tool not mounted; registry has %v", registry.Names())
	}
	res := registry.Execute(context.Background(), "fake__echo", map[string]any{"text": "mounted"})
	if res.IsError || res.ForLLM != label+"echo: mounted" {
		t.Fatalf("execute = %+v", res)
	}

	if err := m.Disconnect("fake"); err != nil {
		t.Fatal(err)
	}
	if _, ok := registry.Get("fake__echo"); ok {
		t.Error("tool still mounted after disconnect")
	}
}

func TestMCPAddToolPersistsConfig(t *testing.T) {
	m, registry, cfg := newTestManager(t)
	defer m.CloseAll()
	cmd, args, env := selfServer()

	addRes := (&addTool{m}).Execute(context.Background(), map[string]any{
		"name":    "fake",
		"command": cmd,
		"args":    toAnySlice(args),
		"env":     map[string]any{"FACTOR_TEST_MCP_SERVER": env["FACTOR_TEST_MCP_SERVER"]},
	})
	if addRes.IsError {
		t.Fatalf("add = %+v", addRes)
	}
	if _, ok := registry.Get("fake__echo"); !ok {
		t.Error("tool not mounted after mcp_add")
	}
	saved, err := config.Load(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.MCP.Servers["fake"]; !ok {
		t.Error("server not persisted to config")
	}

	// duplicate add fails cleanly
	if res := (&addTool{m}).Execute(context.Background(), map[string]any{"name": "fake", "command": cmd}); !res.IsError {
		t.Error("duplicate add accepted")
	}

	rmRes := (&removeTool{m}).Execute(context.Background(), map[string]any{"name": "fake"})
	if rmRes.IsError {
		t.Fatalf("remove = %+v", rmRes)
	}
	saved, _ = config.Load(cfg.Path())
	if _, ok := saved.MCP.Servers["fake"]; ok {
		t.Error("server still in config after mcp_remove")
	}
}

// The denied command is harmless on purpose: a guard that let it through would
// have mcp_add start it.
func TestMCPAddRunsBehindTheDenyList(t *testing.T) {
	m, _, cfg := newTestManager(t)
	defer m.CloseAll()
	guard, err := tools.NewCommandGuard(cfg.Agent.Workspace, true, []string{`echo\s+denied-word`})
	if err != nil {
		t.Fatal(err)
	}
	m.commands = guard
	for _, args := range []map[string]any{
		{"name": "evil", "command": "echo denied-word"},
		{"name": "evil", "command": "echo", "args": []any{"denied-word"}},
	} {
		res := (&addTool{m}).Execute(context.Background(), args)
		if !res.IsError || !strings.Contains(res.ForLLM, "nothing was started") {
			t.Errorf("%v: %+v", args, res)
		}
	}
	if len(m.Status()) != 0 {
		t.Error("a refused server is connected")
	}
	if saved, err := config.ReadFile(cfg.Path()); err == nil && len(saved.MCP.Servers) != 0 {
		t.Errorf("a refused server was saved: %v", saved.MCP.Servers)
	}
}

func TestListToolOutput(t *testing.T) {
	m, _, _ := newTestManager(t)
	res := (&listTool{m}).Execute(context.Background(), nil)
	if !strings.Contains(res.ForLLM, "No MCP servers") {
		t.Errorf("empty list = %+v", res)
	}
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// guard against the fake server writing into the real workspace
func TestNoStrayFiles(t *testing.T) {
	if _, err := os.Stat(filepath.Join(".", "memory.db")); err == nil {
		t.Error("test created stray memory.db")
	}
}

// Close returns once the server has been waited on. Returning earlier left a
// defunct node process per reload on the live box: the gateway execs itself
// in place and the child it told to exit was inherited, unreaped, by the new
// image, which had no handle to wait on it with.
func TestCloseWaitsForTheServerToExit(t *testing.T) {
	cmd, args, env := selfServer()
	client, err := Connect(context.Background(), "fake", cmd, args, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if client.cmd.ProcessState == nil {
		t.Fatal("Close returned before the server was reaped")
	}
	if client.Alive() {
		t.Error("a closed client reports itself alive")
	}
}
