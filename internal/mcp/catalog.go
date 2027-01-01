package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Every tool a server has is a definition in every request, read or not, and
// servers come with a hundred of them: that is a long prompt to pay for on each
// turn, less room for the conversation, and a worse choice among the tools that
// matter. Over a budget (mcp.max_schema_tokens) the largest servers' tools are
// left out of the request. The model is told their names, looks up the ones it
// wants with mcp_find and runs them with mcp_call, and the list of tools in
// front of the conversation stays the same throughout, which the prompt cache
// depends on.

const (
	findToolName = "mcp_find"
	callToolName = "mcp_call"
)

// offer decides which servers' tools are offered one by one, and keeps the
// tools that are only sometimes of use out of every request where they are not.
func (m *Manager) offer() {
	m.offerMu.Lock()
	defer m.offerMu.Unlock()

	limit := m.cfg.MCP.MaxSchemaTokens
	if limit == 0 {
		limit = config.DefaultMCPSchemaTokens
	}
	m.mu.Lock()
	servers := slices.Collect(maps.Values(m.servers))
	// The largest first, so that what has to be looked up is as few servers as
	// will do.
	slices.SortFunc(servers, func(a, b *server) int {
		return cmp.Or(cmp.Compare(b.size, a.size), strings.Compare(a.name, b.name))
	})
	total := 0
	for _, s := range servers {
		total += s.size
	}
	deferred := false
	for _, s := range servers {
		s.deferred = limit > 0 && s.size > 0 && total/charsPerToken > limit
		if s.deferred {
			deferred = true
			total -= s.size
		}
	}
	held := len(m.held) > 0
	m.mu.Unlock()

	// Not under the lock: the registry asks a tool what it says while holding
	// its own.
	if deferred {
		m.registry.Register(&callTool{m}, &findTool{m: m})
	} else {
		m.registry.Unregister(callToolName, findToolName)
	}
	if held {
		m.registry.Register(&approveTool{m: m, agreements: m.agreements})
	} else {
		m.registry.Unregister(approveToolName)
	}
}

const charsPerToken = 4

// DeferredTo is mcp_call for the tools that are not offered themselves.
func (t *mcpTool) DeferredTo() string {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	if t.server.deferred {
		return callToolName
	}
	return ""
}

// lookup is every tool that is not offered itself, in name order.
func (m *Manager) lookup() []*mcpTool {
	m.mu.Lock()
	var names []string
	for _, s := range m.servers {
		if s.deferred {
			names = append(names, s.names...)
		}
	}
	m.mu.Unlock()
	slices.Sort(names)
	all := make([]*mcpTool, 0, len(names))
	for _, name := range names {
		if t, ok := m.registry.Get(name); ok {
			if tool, ok := t.(*mcpTool); ok {
				all = append(all, tool)
			}
		}
	}
	return all
}

// maxNames bounds the names that mcp_find carries in every request.
const maxNames = 4000

// index names the tools of each server that has to be looked up, as many as fit.
func (m *Manager) index() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var of []*server
	for _, name := range slices.Sorted(maps.Keys(m.servers)) {
		if s := m.servers[name]; s.deferred {
			of = append(of, s)
		}
	}
	var b strings.Builder
	for i, s := range of {
		room := (maxNames - b.Len()) / (len(of) - i)
		names := slices.Sorted(slices.Values(s.names))
		fmt.Fprintf(&b, "\n%s:", s.name)
		for j, name := range names {
			name = strings.TrimPrefix(name, s.name+"__")
			if room -= len(name) + 2; room < 0 {
				fmt.Fprintf(&b, " and %d more", len(names)-j)
				break
			}
			b.WriteString(" " + name)
		}
	}
	return b.String()
}

type findTool struct {
	tools.ReadOnly
	m *Manager
}

func (t *findTool) Name() string { return findToolName }
func (t *findTool) Description() string {
	return "Look up tools of the connected MCP servers that are not in your list because there are too many: " +
		"what each does and the arguments it takes. Then run one with " + callToolName + ". " +
		"Look here before saying that something cannot be done, or doing by hand what one of these does. They are:" + t.m.index()
}
func (t *findTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":  map[string]any{"type": "string", "description": "Names from the list, or what the tool should do in the words its name would use, e.g. 'create issue'"},
			"server": map[string]any{"type": "string", "description": "Only this server's tools; with no query, all of them, a line each"},
		},
	}
}

const (
	findFull  = 5     // tools shown with their arguments
	findChars = 10000 // and how much of the answer those may take
	findLines = 15    // further ones that are only named
)

func (t *findTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	query, server := tools.StringArg(args, "query"), strings.TrimSpace(tools.StringArg(args, "server"))
	all := slices.DeleteFunc(t.m.lookup(), func(tool *mcpTool) bool { return tools.Withheld(ctx, tool.name) })
	if server != "" {
		all = slices.DeleteFunc(all, func(tool *mcpTool) bool { return !strings.EqualFold(tool.server.name, server) })
		if len(all) == 0 {
			return tools.Errorf("no MCP server called %q has tools to look up. They are:%s", server, t.m.index())
		}
	}
	if len(words(query)) == 0 {
		if server == "" {
			return tools.Errorf("say what to look for (query), or whose tools to list (server). They are:%s", t.m.index())
		}
		var b strings.Builder
		for _, tool := range all {
			b.WriteString(tool.line())
		}
		return tools.Text(b.String() + "\nAsk for one by name to see its arguments.")
	}
	found := search(all, query)
	if len(found) == 0 {
		return tools.Textf("No tool matches %q. Try another word for it, or one of these names:%s", query, t.m.index())
	}
	var b strings.Builder
	shown := 0
	for _, tool := range found[:min(len(found), findFull)] {
		params, _ := json.Marshal(tool.params)
		entry := fmt.Sprintf("%s: %s\narguments: %s\n\n", tool.name, tool.spec.Description, params)
		if shown > 0 && b.Len()+len(entry) > findChars {
			break
		}
		b.WriteString(entry)
		shown++
	}
	if rest := found[shown:]; len(rest) > 0 {
		b.WriteString("Also:\n")
		for _, tool := range rest[:min(len(rest), findLines)] {
			b.WriteString(tool.line())
		}
		if more := len(rest) - findLines; more > 0 {
			fmt.Fprintf(&b, "and %d more that match less\n", more)
		}
	}
	return tools.Text(strings.TrimSpace(b.String()))
}

// line is a tool in one line: its name and the start of what it says.
func (t *mcpTool) line() string {
	says := strings.Join(strings.Fields(t.spec.Description), " ")
	if runes := []rune(says); len(runes) > 120 {
		says = string(runes[:120]) + "…"
	}
	return t.name + ": " + says + "\n"
}

// search is the tools that have something to do with the query, the likeliest
// first. A tool is found by its name before its description, and each word
// counts for less the more tools have it: on a server about issues, "issue"
// says nothing.
func search(all []*mcpTool, query string) []*mcpTool {
	type entry struct {
		tool       *mcpTool
		name, says []string
		score      float64
	}
	entries := make([]entry, len(all))
	for i, tool := range all {
		entries[i] = entry{tool: tool, name: words(tool.name), says: words(tool.spec.Description)}
	}
	for _, word := range words(query) {
		hits := make([]float64, len(entries))
		having := 0
		for i, e := range entries {
			hits[i] = max(3*match(word, e.name), match(word, e.says))
			if hits[i] > 0 {
				having++
			}
		}
		for i := range entries {
			if hits[i] > 0 {
				entries[i].score += hits[i] * (1 + float64(len(entries)-having)/float64(len(entries)))
			}
		}
	}
	asked := strings.ToLower(query)
	for i, e := range entries {
		// Asked for by name, with or without its server's.
		short := strings.TrimPrefix(e.tool.name, e.tool.server.name+"__")
		for _, field := range strings.FieldsFunc(asked, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(",;'\"`", r) }) {
			if field == strings.ToLower(e.tool.name) || field == strings.ToLower(short) {
				entries[i].score += 1000
			}
		}
	}
	entries = slices.DeleteFunc(entries, func(e entry) bool { return e.score == 0 })
	slices.SortStableFunc(entries, func(a, b entry) int { return cmp.Compare(b.score, a.score) })
	found := make([]*mcpTool, len(entries))
	for i, e := range entries {
		found[i] = e.tool
	}
	return found
}

// match is how well a word is found among others: whole, or as the start of one
// or the other, which is what "issues" and "issue" are.
func match(word string, among []string) float64 {
	best := 0.0
	for _, other := range among {
		switch {
		case word == other:
			return 1
		case min(len(word), len(other)) >= 4 && (strings.HasPrefix(word, other) || strings.HasPrefix(other, word)):
			best = 0.6
		}
	}
	return best
}

// filler are words of a request that no tool is about.
var filler = []string{"a", "an", "and", "for", "from", "in", "my", "of", "on", "or", "the", "to", "tool", "with"}

// words takes a name or a sentence apart: create_issue, createIssue and "Create
// issue" are the same two words.
func words(text string) []string {
	var out []string
	var word []rune
	end := func() {
		if w := strings.ToLower(string(word)); w != "" && !slices.Contains(filler, w) {
			out = append(out, w)
		}
		word = word[:0]
	}
	var last rune
	for _, r := range text {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			end()
		} else {
			if unicode.IsUpper(r) && unicode.IsLower(last) {
				end()
			}
			word = append(word, r)
		}
		last = r
	}
	end()
	return out
}

// callTool runs a tool that is not offered itself. The registry does the work
// (tools.Carrier): what reaches Execute named no such tool.
type callTool struct{ m *Manager }

func (t *callTool) Name() string { return callToolName }
func (t *callTool) Description() string {
	return "Run an MCP tool found with " + findToolName + ". Look it up first: its arguments are its own, and a guess is refused or does the wrong thing."
}
func (t *callTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tool":      map[string]any{"type": "string", "description": "The tool's full name as " + findToolName + " shows it, e.g. 'github__create_issue'"},
			"arguments": map[string]any{"type": "object", "description": "The arguments that tool takes, by name"},
		},
		"required": []any{"tool"},
	}
}

func (t *callTool) Carries(args map[string]any) (string, map[string]any) {
	name := strings.TrimSpace(tools.StringArg(args, "tool"))
	inner, _ := args["arguments"].(map[string]any)
	inner = maps.Clone(inner)
	if inner == nil {
		inner = map[string]any{}
	}
	// Written beside the tool's name rather than under arguments, they are its
	// arguments all the same. Dropped, a note was saved with nothing in it.
	for key, value := range args {
		if _, said := inner[key]; !said && key != "tool" && key != "arguments" {
			inner[key] = value
		}
	}
	if _, ok := t.m.registry.Get(name); ok {
		return name, inner
	}
	// Without its server's name, where only one server has it.
	var only string
	for _, tool := range t.m.lookup() {
		if tool.spec.Name == name {
			if only != "" {
				return name, inner
			}
			only = tool.name
		}
	}
	return cmp.Or(only, name), inner
}

func (t *callTool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	name := strings.TrimSpace(tools.StringArg(args, "tool"))
	if _, ok := t.m.registry.Get(name); ok {
		return tools.Errorf("%s is not an MCP tool: call it directly", name)
	}
	var close []string
	for _, tool := range search(t.m.lookup(), name) {
		if len(close) < findFull && !tools.Withheld(ctx, tool.name) {
			close = append(close, tool.name)
		}
	}
	if len(close) == 0 {
		return tools.Errorf("there is no MCP tool called %q. Look it up with %s", name, findToolName)
	}
	return tools.Errorf("there is no MCP tool called %q. The nearest are %s: look one up with %s", name, strings.Join(close, ", "), findToolName)
}
