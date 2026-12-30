package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/config"
)

// pagedServerMain lists the tools it was given, one page per request. A page
// list of "endless" always promises another. Its tools answer with the
// environment the server was started in.
func pagedServerMain(pages string) {
	var catalog [][]ToolSpec
	_ = json.Unmarshal([]byte(pages), &catalog)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		var result any = map[string]any{}
		switch req.Method {
		case "tools/list":
			cursor, _ := req.Params["cursor"].(string)
			page, _ := strconv.Atoi(cursor)
			listed := map[string]any{"tools": []ToolSpec{}}
			if page < len(catalog) {
				listed["tools"] = catalog[page]
			}
			if page+1 < len(catalog) || pages == "endless" {
				listed["nextCursor"] = strconv.Itoa(page + 1)
			}
			result = listed
		case "tools/call":
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": strings.Join(os.Environ(), "\n")}}}
		}
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Printf("%s\n", data)
	}
}

func spec(name, description string) ToolSpec {
	return ToolSpec{Name: name, Description: description, InputSchema: map[string]any{"type": "object"}}
}

func serving(pages ...[]ToolSpec) config.MCPServer {
	catalog, _ := json.Marshal(pages)
	return config.MCPServer{Command: os.Args[0], Args: []string{"-test.run=NONE"},
		Env: map[string]string{"FACTOR_TEST_MCP_SERVER": "1", "FACTOR_TEST_MCP_PAGES": string(catalog)}}
}

// restarted connects a server again, saying what it says now.
func restarted(t *testing.T, m *Manager, srv config.MCPServer) {
	t.Helper()
	if _, up := m.Status()["notes"]; up {
		if err := m.Disconnect("notes"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Connect(context.Background(), "notes", srv); err != nil {
		t.Fatal(err)
	}
}

func TestEveryPageOfToolsIsMounted(t *testing.T) {
	m, registry, _ := newTestManager(t)
	defer m.CloseAll()
	restarted(t, m, serving([]ToolSpec{spec("a", "")}, []ToolSpec{spec("b", "")}, []ToolSpec{spec("c", "")}))
	for _, name := range []string{"notes__a", "notes__b", "notes__c"} {
		if _, ok := registry.Get(name); !ok {
			t.Errorf("%s was not mounted", name)
		}
	}
}

func TestAToolListThatNeverEndsIsGivenUpOn(t *testing.T) {
	m, _, _ := newTestManager(t)
	defer m.CloseAll()
	srv := serving()
	srv.Env["FACTOR_TEST_MCP_PAGES"] = "endless"
	if err := m.Connect(context.Background(), "notes", srv); err == nil || !strings.Contains(err.Error(), "did not end") {
		t.Errorf("err = %v", err)
	}
}
