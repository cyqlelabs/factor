package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// A server that dies, hangs and asks for things, run as this test binary. What
// happens to it goes into a file in the folder it is given, and it does not
// come up while that folder holds a file called down.
func init() {
	dir := os.Getenv("FACTOR_TEST_MCP_MOODY")
	if dir == "" {
		return
	}
	note := func(line string) {
		f, _ := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, line)
		_ = f.Close()
	}
	if _, err := os.Stat(filepath.Join(dir, "down")); err == nil {
		os.Exit(1)
	}
	note("start")
	say := func(msg map[string]any) {
		msg["jsonrpc"] = "2.0"
		data, _ := json.Marshal(msg)
		fmt.Printf("%s\n", data)
	}
	text := func(id any, says string) {
		say(map[string]any{"id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": says}}}})
	}
	var waiting any // the call that is answered once the client has answered ours
	for in := bufio.NewScanner(os.Stdin); in.Scan(); {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
			Result any            `json:"result"`
			Error  map[string]any `json:"error"`
		}
		_ = json.Unmarshal(in.Bytes(), &req)
		switch req.Method {
		case "": // the answer to one of ours
			if req.Error != nil {
				text(waiting, fmt.Sprintf("you answered %v", req.Error["code"]))
			} else {
				say(map[string]any{"id": "two", "method": "roots/list"})
			}
		case "initialize":
			say(map[string]any{"id": req.ID, "result": map[string]any{}})
		case "notifications/cancelled":
			note(fmt.Sprintf("cancelled %v", req.Params["requestId"]))
		case "tools/list":
			var list []any
			for _, name := range []string{"echo", "die", "hang", "asks", "file", "last"} {
				list = append(list, map[string]any{"name": name, "description": "does " + name, "inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": name == "echo" || name == "hang"}})
			}
			say(map[string]any{"id": req.ID, "result": map[string]any{"tools": list}})
		case "tools/call":
			note(fmt.Sprintf("call %v", req.Params["name"]))
			switch req.Params["name"] {
			case "echo":
				text(req.ID, fmt.Sprintf("pid %d", os.Getpid()))
			case "last":
				text(req.ID, "bye")
				os.Exit(0)
			case "die":
				os.Exit(1)
			case "asks": // under the number of the call that is waiting
				waiting = req.ID
				say(map[string]any{"id": req.ID, "method": "ping"})
			case "file":
				say(map[string]any{"id": req.ID, "result": map[string]any{"content": []any{
					map[string]any{"type": "text", "text": "here it is"},
					map[string]any{"type": "resource", "resource": map[string]any{"uri": "repo://a.go", "text": "package a"}},
					map[string]any{"type": "resource", "resource": map[string]any{"uri": "repo://a.bin", "mimeType": "application/zip", "blob": "AA=="}},
					map[string]any{"type": "resource_link", "uri": "repo://b.go", "name": "b.go"},
				}}})
			}
		}
	}
	os.Exit(0)
}

func moody(t *testing.T) (srv config.MCPServer, log func() string, down func(bool)) {
	t.Helper()
	dir := t.TempDir()
	srv = config.MCPServer{Command: os.Args[0], Args: []string{"-test.run=NONE"}, Env: map[string]string{"FACTOR_TEST_MCP_MOODY": dir}}
	log = func() string {
		data, _ := os.ReadFile(filepath.Join(dir, "log"))
		return string(data)
	}
	down = func(yes bool) {
		if yes {
			_ = os.WriteFile(filepath.Join(dir, "down"), nil, 0o600)
		} else {
			_ = os.Remove(filepath.Join(dir, "down"))
		}
	}
	return srv, log, down
}

func set[T any](t *testing.T, at *T, to T) {
	t.Helper()
	was := *at
	*at = to
	t.Cleanup(func() { *at = was })
}

func run(r *tools.Registry, name string) *tools.Result {
	return r.Execute(context.Background(), name, nil)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// A server that died took its tools with it until Factor was restarted.
func TestADeadServerIsStartedAgainByTheNextCall(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, log, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	before := run(registry, "moody__echo")

	// It was given the call and nobody knows what became of it.
	res := run(registry, "moody__die")
	if !res.IsError || !strings.Contains(res.ForLLM, "may have been done all the same") {
		t.Errorf("a call lost with its server answered %q", res.ForLLM)
	}
	after := run(registry, "moody__echo")
	if after.IsError || after.ForLLM == before.ForLLM {
		t.Errorf("after the server died the next call answered %+v", after)
	}
	if got := strings.Count(log(), "call die"); got != 1 {
		t.Errorf("the lost call was made %d times", got)
	}

	// It answers and goes: the call that finds it gone repeats nothing.
	if res := run(registry, "moody__last"); res.IsError {
		t.Fatalf("result = %+v", res)
	}
}

func TestOneServerIsStartedForManyCalls(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, log, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	run(registry, "moody__die")
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res := run(registry, "moody__echo"); res.IsError {
				t.Errorf("result = %+v", res)
			}
		}()
	}
	wg.Wait()
	if got := strings.Count(log(), "start"); got != 2 {
		t.Errorf("the server was started %d times, want the first and one more", got)
	}
}

// One that cannot stay up is not started for every call.
func TestAServerThatKeepsDyingIsLeftToRest(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, log, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	run(registry, "moody__die")
	run(registry, "moody__die")
	res := run(registry, "moody__echo")
	if !res.IsError || !strings.Contains(res.ForLLM, "can be tried again in") {
		t.Errorf("result = %+v", res)
	}
	if got := strings.Count(log(), "start"); got != 2 {
		t.Errorf("started %d times", got)
	}
	// The rest is over.
	set(t, &reviveWait, 0)
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("result = %+v", res)
	}
	// Having run for long enough, it starts over with a clean sheet.
	set(t, &reviveWait, time.Hour)
	set(t, &steadyFor, 0)
	run(registry, "moody__die")
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("result = %+v", res)
	}
}

// The machine is not online yet when the gateway starts with it, and npx
// fails. The tools are there all the same, and the next call tries again.
func TestToolsAreThereBeforeTheirServerIs(t *testing.T) {
	m, _, cfg := newTestManager(t)
	srv, _, down := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	m.CloseAll()

	down(true)
	cfg.MCP.Servers = map[string]config.MCPServer{"moody": srv}
	registry := tools.NewRegistry(nil, nil)
	next := NewManager(registry, cfg, m.commands)
	t.Cleanup(next.CloseAll)
	next.StartAll(context.Background())
	list := (&listTool{next}).Execute(context.Background(), nil).ForLLM
	if !strings.Contains(list, "moody: 6 tools, not running") || !strings.Contains(list, "the next call") {
		t.Errorf("mcp_list = %q", list)
	}
	// "file" acts, for all Factor knows, and here it was never asked to.
	if res := run(registry, "moody__file"); !res.IsError || !strings.Contains(res.ForLLM, "is not running") || strings.Contains(res.ForLLM, "may have been done") {
		t.Errorf("with the server down: %+v", res)
	}
	down(false)
	set(t, &reviveWait, 0)
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("once it can start: %+v", res)
	}
	if up := next.Status(); up["moody"] != 6 {
		t.Errorf("status = %v", up)
	}
}

func TestAServerThatNeverCameUpCanBeAddedAgain(t *testing.T) {
	m, registry, cfg := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, _, down := moody(t)
	down(true)
	cfg.MCP.Servers = map[string]config.MCPServer{"moody": srv}
	m.StartAll(context.Background())
	if list := (&listTool{m}).Execute(context.Background(), nil).ForLLM; !strings.Contains(list, "moody: 0 tools, not running") || !strings.Contains(list, "mcp_add") {
		t.Errorf("mcp_list = %q", list)
	}
	down(false)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("result = %+v", res)
	}
	if err := m.Connect(context.Background(), "moody", srv); err == nil {
		t.Error("a server that is up was added a second time")
	}
	m.CloseAll()
	if err := m.Connect(context.Background(), "moody", srv); err == nil {
		t.Error("a server was started while shutting down")
	}
}

// A token runs out: the server worked, and now it does not come up until it is
// given another one. It was "already connected" until somebody removed it.
func TestAServerThatIsDownCanBeGivenOtherSettings(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	registry.Register(NewTools(m)...)
	srv, _, down := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	add := func(dir string) *tools.Result {
		return registry.Execute(context.Background(), "mcp_add", map[string]any{"name": "moody", "command": srv.Command,
			"args": []any{srv.Args[0]}, "env": map[string]any{"FACTOR_TEST_MCP_MOODY": dir}})
	}
	other := t.TempDir()
	if res := add(other); !res.IsError || !strings.Contains(res.ForLLM, "already connected") {
		t.Errorf("a server that is up was given other settings: %+v", res)
	}
	down(true)
	run(registry, "moody__die")
	run(registry, "moody__echo") // and it is down for a while now

	// Settings that do no better change nothing.
	if res := add(srv.Env["FACTOR_TEST_MCP_MOODY"]); !res.IsError || !strings.Contains(res.ForLLM, "is not running") {
		t.Errorf("with the same settings: %+v", res)
	}
	if _, mounted := registry.Get("moody__echo"); !mounted {
		t.Error("a failed mcp_add took the tools that were there")
	}
	if res := add(other); res.IsError || !strings.Contains(res.ForLLM, "6 tools") {
		t.Fatalf("with other settings: %+v", res)
	}
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(other, "log")); err != nil {
		t.Error("it runs with the settings it had")
	}
}

// A server went on working at a call that had timed out, behind the next one,
// and a model that was told only of a deadline asked for the same thing twice.
func TestACallThatIsGivenUpOnIsCancelled(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, log, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	set(t, &callTimeout, 100*time.Millisecond)
	res := run(registry, "moody__hang")
	if !res.IsError || !strings.Contains(res.ForLLM, "asking again is safe") {
		t.Errorf("result = %+v", res)
	}
	// initialize is 1, tools/list is 2, and this was 3.
	eventually(t, "the server hears of it", func() bool { return strings.Contains(log(), "cancelled 3") })
	set(t, &callTimeout, time.Minute)
	if res := run(registry, "moody__echo"); res.IsError {
		t.Errorf("after the cancelled call: %+v", res)
	}
}

// A server numbers its own requests from one, as Factor does.
func TestAServersOwnRequestIsNotTakenForAnAnswer(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, _, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	if res := run(registry, "moody__asks"); res.IsError || !strings.Contains(res.ForLLM, "you answered -32601") {
		t.Errorf("result = %+v", res)
	}
}

func TestWhatAnAnswerHoldsBesidesTextIsNamed(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, _, _ := moody(t)
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	res := run(registry, "moody__file")
	for _, want := range []string{"here it is", "repo://a.go:\npackage a", "repo://a.bin holds application/zip", "b.go repo://b.go"} {
		if !strings.Contains(res.ForLLM, want) {
			t.Errorf("the answer lost %q: %s", want, res.ForLLM)
		}
	}
}

// What a server says only reads runs beside other reads. It is the server's
// word now and no part of what the user accepted, so it raises no question.
func TestReadOnlyToolsRunSideBySide(t *testing.T) {
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	srv, _, _ := moody(t)
	p := pins{}
	m.accept(p, "moody", []ToolSpec{{Name: "echo", Description: "does echo", InputSchema: map[string]any{"type": "object"}}})
	if err := m.Connect(context.Background(), "moody", srv); err != nil {
		t.Fatal(err)
	}
	if !registry.ParallelSafe("moody__echo", nil) {
		t.Error("a read-only tool does not run beside others")
	}
	if waiting := m.held["moody"]; len(waiting) != 5 {
		t.Errorf("waiting for the user: %v, want the five tools that are new", waiting)
	}
}

func TestNamesAndSchemasEveryProviderTakes(t *testing.T) {
	long := strings.Repeat("search_", 12)
	m, registry, _ := newTestManager(t)
	t.Cleanup(m.CloseAll)
	if err := m.Connect(context.Background(), "my.notes", serving([]ToolSpec{
		{Name: "a/b"}, {Name: "a.b"}, {Name: long + "x"}, {Name: long + "y"}, {Name: "fine", InputSchema: map[string]any{"type": "object"}},
	})); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, def := range registry.Definitions() {
		if seen[def.Name] = true; len(def.Name) > 64 || strings.Trim(def.Name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			t.Errorf("%q is refused along with the whole request", def.Name)
		}
		if _, ok := def.Parameters["properties"].(map[string]any); !ok || def.Parameters["type"] != "object" {
			t.Errorf("%s: schema %v", def.Name, def.Parameters)
		}
	}
	if len(seen) != 5 {
		t.Errorf("five tools became %v", seen)
	}
}
