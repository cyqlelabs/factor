package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/tools"
)

// github is a server of the size that servers are: a hundred tools, and a few
// of them worth finding.
func github() []ToolSpec {
	schema := func(names ...string) map[string]any {
		props := map[string]any{}
		for _, name := range names {
			props[name] = map[string]any{"type": "string", "description": strings.Repeat("about "+name+" ", 12)}
		}
		return map[string]any{"type": "object", "properties": props, "required": []any{names[0]}}
	}
	specs := []ToolSpec{
		{Name: "create_issue", Description: "Create a new issue in a repository.", InputSchema: schema("title", "body")},
		{Name: "list_issues", Description: "List the issues of a repository.", InputSchema: schema("repo")},
		{Name: "add_issue_comment", Description: "Comment on an issue.", InputSchema: schema("issue", "body")},
		{Name: "mergePullRequest", Description: "Merge a pull request.", InputSchema: schema("number")},
	}
	for i := range 96 {
		specs = append(specs, ToolSpec{Name: fmt.Sprintf("metric_%02d", i), Description: "Read one number of a repository.", InputSchema: schema("repo")})
	}
	return specs
}

func names(defs []provider.ToolDefinition) string {
	var b strings.Builder
	for _, def := range defs {
		b.WriteString(def.Name + " ")
	}
	return b.String()
}

func connectBoth(t *testing.T, limit int) (*Manager, *tools.Registry) {
	t.Helper()
	m, registry, cfg := newTestManager(t)
	t.Cleanup(m.CloseAll)
	cfg.MCP.MaxSchemaTokens = limit
	registry.Register(NewTools(m)...)
	if err := m.Connect(context.Background(), "notes", serving([]ToolSpec{spec("save", "Save a note.")})); err != nil {
		t.Fatal(err)
	}
	if err := m.Connect(context.Background(), "github", serving(github())); err != nil {
		t.Fatal(err)
	}
	return m, registry
}

// The largest servers are the ones to look up, and only while they are there.
func TestABigServerIsNotInEveryRequest(t *testing.T) {
	m, registry := connectBoth(t, 0)
	if got := names(registry.Definitions()); got != "mcp_add mcp_call mcp_find mcp_list mcp_remove notes__save " {
		t.Errorf("offered: %s", got)
	}
	var says string
	for _, def := range registry.Definitions() {
		if def.Name == findToolName {
			says = def.Description
		}
	}
	for _, want := range []string{"\ngithub: add_issue_comment create_issue list_issues mergePullRequest metric_00"} {
		if !strings.Contains(says, want) {
			t.Errorf("mcp_find does not name what there is: %q", says)
		}
	}
	if list := (&listTool{m}).Execute(context.Background(), nil).ForLLM; !strings.Contains(list, "github: 100 tools, found with mcp_find") {
		t.Errorf("mcp_list = %q", list)
	}
	if err := m.Disconnect("github"); err != nil {
		t.Fatal(err)
	}
	if got := names(registry.Definitions()); got != "mcp_add mcp_list mcp_remove notes__save " {
		t.Errorf("offered with the big server gone: %s", got)
	}

	_, registry = connectBoth(t, -1)
	if got := len(registry.Definitions()); got != 104 {
		t.Errorf("with the limit off %d tools are offered, want every one", got)
	}
	_, registry = connectBoth(t, 1)
	if got := names(registry.Definitions()); strings.Contains(got, "notes__save") {
		t.Errorf("offered over the limit: %s", got)
	}
}

func TestFindingAnMCPTool(t *testing.T) {
	_, registry := connectBoth(t, 0)
	find := func(args map[string]any) string {
		t.Helper()
		return registry.Execute(context.Background(), findToolName, args).ForLLM
	}
	for query, first := range map[string]string{
		"create issue":                  "github__create_issue: Create a new issue",
		"github__list_issues":           "github__list_issues: ",
		"merge the pull requests":       "github__mergePullRequest: ",
		"comment":                       "github__add_issue_comment: ",
		"metric_07, something else too": "github__metric_07: ",
	} {
		got := find(map[string]any{"query": query})
		if !strings.HasPrefix(got, first) || !strings.Contains(got, `arguments: {"properties":{`) {
			t.Errorf("%q found %.300q, want %s first", query, got, first)
		}
	}
	if got := find(map[string]any{"query": "repository numbers"}); !strings.Contains(got, "Also:\ngithub__") || !strings.Contains(got, "more that match less") || len(got) > 15000 {
		t.Errorf("a query that matches everything gave %d characters: %.200q", len(got), got)
	}
	if got := find(map[string]any{"server": "GitHub"}); strings.Count(got, "\ngithub__") != 99 || strings.Contains(got, "arguments:") {
		t.Errorf("a server's list = %.300q", got)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"query": "weather"}, "No tool matches"},
		{map[string]any{"server": "notes"}, "no MCP server called"},
		{nil, "say what to look for"},
	} {
		if got := find(c.args); !strings.Contains(got, c.want) || !strings.Contains(got, "create_issue") {
			t.Errorf("%v gave %.200q, want %q and the names there are", c.args, got, c.want)
		}
	}
}

// What is called through mcp_call is the tool itself: its arguments are
// checked, its answer is marked as somebody else's, and a turn that may not use
// it may not use it this way.
func TestCallingAnMCPToolThatIsNotOffered(t *testing.T) {
	_, registry := connectBoth(t, 0)
	call := func(ctx context.Context, tool string, args any) *tools.Result {
		t.Helper()
		return registry.Execute(ctx, callToolName, map[string]any{"tool": tool, "arguments": args})
	}
	ctx := context.Background()
	for _, name := range []string{"github__create_issue", "create_issue"} {
		if res := call(ctx, name, map[string]any{"title": "x"}); res.IsError || !strings.HasPrefix(res.ForLLM, label) {
			t.Errorf("%s: %.200q (%v)", name, res.ForLLM, res.IsError)
		}
	}
	if res := call(ctx, "github__create_issue", `{"title":"x"}`); res.IsError {
		t.Errorf("arguments written as text: %.300q", res.ForLLM)
	}
	// Beside the name in place of under arguments.
	if name, args := registry.Target(callToolName, map[string]any{"tool": "create_issue", "title": "x"}); name != "github__create_issue" || args["title"] != "x" {
		t.Errorf("arguments beside the name: %s %v", name, args)
	}
	for _, c := range []struct {
		tool string
		args any
		want []string
	}{
		{"github__create_issue", map[string]any{"body": "x"}, []string{"invalid arguments for github__create_issue", `missing required argument "title"`, `Its arguments: {"properties"`}},
		{"github__create_issue", map[string]any{"title": "x", "labels": "bug"}, []string{"no argument called labels", "Nothing was done", `Its arguments: {"properties"`}},
		{"github__make_issue", nil, []string{"no MCP tool called", "github__create_issue", "mcp_find"}},
		{"zzz", nil, []string{"no MCP tool called", "mcp_find"}},
		{"mcp_list", nil, []string{"call it directly"}},
	} {
		res := call(ctx, c.tool, c.args)
		for _, want := range c.want {
			if !res.IsError || !strings.Contains(res.ForLLM, want) {
				t.Errorf("%s %v answered %.300q, want %q", c.tool, c.args, res.ForLLM, want)
			}
		}
	}

	but := func(name string) context.Context {
		return tools.WithWithheld(ctx, func(tool string) bool { return tool != name })
	}
	if res := call(but("github__create_issue"), "github__create_issue", map[string]any{"title": "x"}); !res.IsError || !strings.Contains(res.ForLLM, "not available in this turn") {
		t.Errorf("a withheld tool ran: %.200q", res.ForLLM)
	}
	if res := call(but(callToolName), "github__create_issue", map[string]any{"title": "x"}); !res.IsError || !strings.Contains(res.ForLLM, "mcp_call is not available") {
		t.Errorf("mcp_call ran where it is withheld: %.200q", res.ForLLM)
	}
	// Another agent that was given one tool of it is offered that one.
	only := tools.WithWithheld(ctx, func(tool string) bool { return tool == "github__create_issue" })
	if got := names(registry.DefinitionsFor(only)); got != "github__create_issue " {
		t.Errorf("offered under a grant: %q", got)
	}

	if name, args := registry.Target(callToolName, map[string]any{"tool": "create_issue", "arguments": map[string]any{"title": "x"}}); name != "github__create_issue" || args["title"] != "x" {
		t.Errorf("the call comes down to %s %v", name, args)
	}
	if name, _ := registry.Target(callToolName, map[string]any{"tool": "mcp_list"}); name != callToolName {
		t.Errorf("mcp_call carried %s, which is not an MCP server's", name)
	}
	if registry.ParallelSafe(callToolName, map[string]any{"tool": "github__create_issue"}) {
		t.Error("a tool that changes things runs beside others when it is called this way")
	}
}

// A schema may list no arguments, or only name them in its alternatives. Such a
// tool worked while it was offered and refused every argument once it was not.
func TestArgumentsThatASchemaDoesNotListAreForTheServerToJudge(t *testing.T) {
	m, registry, cfg := newTestManager(t)
	t.Cleanup(m.CloseAll)
	cfg.MCP.MaxSchemaTokens = 1
	byID := map[string]any{"properties": map[string]any{"id": map[string]any{"type": "string"}}}
	listing := map[string]any{"limit": map[string]any{"type": "integer"}}
	if err := m.Connect(context.Background(), "s", serving([]ToolSpec{
		{Name: "bare", InputSchema: map[string]any{"type": "object"}},
		{Name: "either", InputSchema: map[string]any{"type": "object", "anyOf": []any{byID}}},
		{Name: "both", InputSchema: map[string]any{"type": "object", "properties": listing, "oneOf": []any{byID}}},
		{Name: "none", InputSchema: map[string]any{"type": "object", "additionalProperties": false}},
	})); err != nil {
		t.Fatal(err)
	}
	for name, refused := range map[string]bool{"bare": false, "either": false, "both": false, "none": true} {
		res := registry.Execute(context.Background(), callToolName, map[string]any{"tool": "s__" + name, "arguments": map[string]any{"id": "42"}})
		if strings.Contains(res.ForLLM, "no argument called id") != refused {
			t.Errorf("%s: %.300q", name, res.ForLLM)
		}
	}
}

// However many names there are, what mcp_find says stays the size of a
// description, and no server takes the room of another.
func TestTheIndexOfNamesIsBounded(t *testing.T) {
	m, _, cfg := newTestManager(t)
	t.Cleanup(m.CloseAll)
	cfg.MCP.MaxSchemaTokens = 1
	many := func(name string, n int) []ToolSpec {
		var specs []ToolSpec
		for i := range n {
			specs = append(specs, spec(fmt.Sprintf("%s_%04d_with_a_long_name", name, i), "x"))
		}
		return specs
	}
	for name, n := range map[string]int{"aaa": 400, "zzz": 400, "mid": 2} {
		if err := m.Connect(context.Background(), name, serving(many(name, n))); err != nil {
			t.Fatal(err)
		}
	}
	index := m.index()
	if len(index) > maxNames+200 || strings.Count(index, " more") != 2 {
		t.Errorf("%d characters: %.300s", len(index), index)
	}
	for _, want := range []string{"aaa_0000", "mid_0001", "zzz_0000"} {
		if !strings.Contains(index, want) {
			t.Errorf("%s went unnamed", want)
		}
	}
}
