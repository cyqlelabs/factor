package connections

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
	"github.com/cyqlelabs/factor/internal/tools"
)

// chat is a turn the user started in a chat, and did is what the tool says there.
func chat(t *testing.T, channel string) context.Context {
	return said(tools.WithToolContext(t.Context(), tools.ToolContext{
		Channel: channel, ChatID: "1", SessionKey: channel + ":1", Trigger: "user"}), "let Claude in")
}

func (r *rig) did(ctx context.Context, args map[string]any) *tools.Result {
	return r.svc.Tool().Execute(ctx, args)
}

// A tool Factor gains has to be placed on purpose: an outside agent is granted
// tools by name, and the user is warned about some.
func TestEveryToolIsMarked(t *testing.T) {
	names := toolNames(t)
	if len(names) < 60 {
		t.Fatalf("found only %d tools: %v", len(names), names)
	}
	for name := range names {
		places := 0
		for _, in := range []bool{slices.Contains(never, name), slices.Contains(named, name), warned[name] != "", slices.Contains(swarm.GuestTools, name)} {
			if in {
				places++
			}
		}
		if places != 1 {
			t.Errorf("%s is in %d of the lists in access.go; it belongs in exactly one", name, places)
		}
	}
	for _, list := range [][]string{never, named, swarm.GuestTools, readers} {
		for _, name := range list {
			if !names[name] {
				t.Errorf("access.go lists %s, which is not a tool", name)
			}
		}
	}
	for name := range warned {
		if !names[name] {
			t.Errorf("access.go lists %s, which is not a tool", name)
		}
	}
}

// toolNames reads the name of every tool in the source: a registry holds only the
// ones this machine has the programs and the screen for.
func toolNames(t *testing.T) map[string]bool {
	t.Helper()
	type pkg struct {
		name   map[string]ast.Expr // what Name returns, by type
		params map[string]bool
		consts map[string]string
	}
	pkgs := map[string]*pkg{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		p := pkgs[filepath.Dir(path)]
		if p == nil {
			p = &pkg{map[string]ast.Expr{}, map[string]bool{}, map[string]string{}}
			pkgs[filepath.Dir(path)] = p
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, v := range n.Values {
					if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING && i < len(n.Names) {
						p.consts[n.Names[i].Name], _ = strconv.Unquote(lit.Value)
					}
				}
			case *ast.FuncDecl:
				if n.Recv == nil || n.Body == nil {
					return false
				}
				recv := n.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				on, _ := recv.(*ast.Ident)
				if on == nil {
					return false
				}
				switch n.Name.Name {
				case "Parameters":
					p.params[on.Name] = true
				case "Name":
					if ret, ok := n.Body.List[0].(*ast.ReturnStmt); ok {
						p.name[on.Name] = ret.Results[0]
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// An MCP server's tools carry names of its own.
	names := map[string]bool{}
	for dir, p := range pkgs {
		for on, value := range p.name {
			if !p.params[on] {
				continue
			}
			switch v := value.(type) {
			case *ast.BasicLit:
				name, _ := strconv.Unquote(v.Value)
				names[name] = true
			case *ast.Ident:
				names[p.consts[v.Name]] = true
			default:
				if on != "mcpTool" {
					t.Errorf("%s: the name of %s is not written out, so this test cannot place it", dir, on)
				}
			}
		}
	}
	return names
}

func TestAccess(t *testing.T) {
	r := newRig(t)
	r.connect("Claude")
	reports, notes := t.TempDir(), r.opts.Guard.Workspace()
	r.svc.opts.Private = []string{notes}
	ctx := chat(t, "telegram")
	refused := func(says string, args map[string]any) {
		t.Helper()
		args["action"], args["agent"] = "allow", "claude"
		if res := r.did(ctx, args); !res.IsError || !strings.Contains(res.ForLLM, says) {
			t.Errorf("%v: %q, not a refusal saying %q", args, res.ForLLM, says)
		}
	}
	refused("never given", map[string]any{"tools": []any{"config_set"}})
	refused("give it folders", map[string]any{"tools": []any{"read_file"}})
	refused("no tool called", map[string]any{"tools": []any{"fly"}})
	refused(filepath.Join(reports, "x"), map[string]any{"folders": []any{filepath.Join(reports, "x")}})
	refused("Factor's own files", map[string]any{"folders": []any{notes}})
	refused("Factor's own files", map[string]any{"folders": []any{filepath.Dir(notes)}})
	if res := r.did(ctx, map[string]any{"action": "allow", "agent": "gemini"}); !res.IsError || !strings.Contains(res.ForLLM, "say which agent") {
		t.Errorf("an agent nobody let in: %q", res.ForLLM)
	}
	if a := r.only(); len(a.Tools)+len(a.Folders) != 0 {
		t.Fatalf("a refused grant left %+v", a)
	}

	// A tool that reaches past the limits waits for the user's own yes.
	exec := map[string]any{"action": "allow", "agent": "claude", "tools": []any{"exec", "message_user"}}
	if res := r.did(ctx, exec); !res.IsError || !strings.Contains(res.ForLLM, "runs any command on this computer as you") {
		t.Errorf("the shell was granted with %q", res.ForLLM)
	}
	if res := r.did(said(ctx, "no"), exec); !res.IsError {
		t.Error("a no granted the shell")
	}
	if res := r.did(said(ctx, "yes"), exec); res.IsError {
		t.Errorf("a yes did not: %s", res.ForLLM)
	}
	res := r.did(ctx, map[string]any{"action": "allow", "agent": "claude", "tools": []any{"message_user"}, "folders": []any{reports}, "daily_usd": 3.0})
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	a := r.only()
	if !slices.Equal(a.Tools, []string{"message_user"}) || !slices.Equal(a.Folders, []string{reports}) || a.DailyUSD != 3 {
		t.Errorf("it may now %+v", a)
	}
	for tool, want := range map[string]bool{"message_user": true, "web_search": true, "read_file": true, "exec": false, "config_set": false, "write_file": false} {
		if a.allows(tool) != want {
			t.Errorf("allows(%s) = %v", tool, !want)
		}
	}
	if list := r.did(ctx, map[string]any{"action": "list"}).ForLLM; !strings.Contains(list, "Claude: may ask") ||
		!strings.Contains(list, reports) || !strings.Contains(list, "message_user") {
		t.Errorf("the list says %q", list)
	}

	// Extending goes up to the longest access there is, and no further.
	r.skip(20 * 24 * time.Hour)
	if res := r.did(ctx, map[string]any{"action": "extend", "agent": "claude", "days": 31}); !res.IsError {
		t.Error("extended past connections.max_days")
	}
	r.did(ctx, map[string]any{"action": "extend", "agent": "claude"})
	if left := r.only().Until.Sub(r.svc.now()).Round(24 * time.Hour); left != 30*24*time.Hour {
		t.Errorf("extended to %s from now", left)
	}
	if !slices.Contains(r.events(), "access changed Claude") {
		t.Error("the record does not say that its access changed")
	}
}

// said is ctx once the user has said something more.
func said(ctx context.Context, words string) context.Context {
	time.Sleep(20 * time.Millisecond) // a step of the clock on Windows, and less than it takes a person
	h := &tools.Heard{}
	h.Mark(words)
	return tools.WithHeard(ctx, h)
}

func (r *rig) only() *Agent {
	r.t.Helper()
	for _, a := range r.svc.book.read().Agents {
		return a
	}
	r.t.Fatal("there is no agent")
	return nil
}

func TestOnlyTheUserChangesAccess(t *testing.T) {
	r := newRig(t)
	r.connect("Claude")
	for _, trigger := range []string{"job", "heartbeat", "a2a", "system"} {
		ctx := tools.WithToolContext(t.Context(), tools.ToolContext{Channel: "telegram", ChatID: "1", Trigger: trigger})
		for _, action := range []string{"add", "allow", "extend", "remove"} {
			if res := r.did(ctx, map[string]any{"action": action, "agent": "claude"}); !res.IsError || !strings.Contains(res.ForLLM, "only the user") {
				t.Errorf("%s from a %s turn: %q", action, trigger, res.ForLLM)
			}
		}
	}
	if (&Agent{Tools: []string{ToolName}}).allows(ToolName) {
		t.Error("an outside agent can be given the tool that lets agents in")
	}
}

// From a chat, the code and the question go to the user, and the model hears of
// neither.
func TestAddingFromAChat(t *testing.T) {
	r := newRig(t)
	type asked struct{ channel, chat, number, question string }
	questions := make(chan asked, 1)
	r.svc.opts.AwaitNumber = func(_ context.Context, channel, chat, number, question string) (bool, error) {
		questions <- asked{channel, chat, number, question}
		return true, nil
	}
	res := r.did(chat(t, "telegram"), map[string]any{"action": "add", "question": "¿Qué número muestra {agent}?"})
	if res.IsError {
		t.Fatal(res.ForLLM)
	}
	note := <-r.bus.Outbound()
	code := regexp.MustCompile(`factor connect (\S+)`).FindStringSubmatch(note.Content)
	if note.Channel != "telegram" || code == nil || !strings.Contains(note.Content, `"Office"`) {
		t.Fatalf("the user was sent %+v", note)
	}
	if strings.Contains(res.ForLLM, code[1]) {
		t.Error("the model was shown the code")
	}
	id, _ := peer.NewIdentity()
	k := r.enter(code[1], id, "Claude")
	q := <-questions
	if q.channel != "telegram" || q.chat != "1" || q.number != k.Number || q.question != "¿Qué número muestra Claude?" {
		t.Errorf("the user was asked %+v", q)
	}
	if _, err := wait(t, k); err != nil {
		t.Fatal(err)
	}
	told := <-r.bus.Inbound()
	if !told.System || !strings.Contains(told.Content, `"Claude" is connected`) || strings.Contains(told.Content, k.Number) {
		t.Errorf("the model was told %+v", told)
	}

	for given, want := range map[string]string{"": "Codex wants to connect", "¿Número?": "Codex: ¿Número?"} {
		if got := ask(given, "Codex"); !strings.HasPrefix(got, want) {
			t.Errorf("ask(%q) = %q", given, got)
		}
	}
	// It starts only where a swarm's pairing may.
	r.svc.opts.Gate = swarm.TelegramGate([]byte(`{}`))
	for channel, says := range map[string]string{"telegram": "allow_from", "phone": "phone", "cli": "chat or the microphone"} {
		if res := r.did(chat(t, channel), map[string]any{"action": "add"}); !res.IsError || !strings.Contains(res.ForLLM, says) {
			t.Errorf("adding from %s: %q", channel, res.ForLLM)
		}
	}
}

// screen is a machine's screen and what gets typed on it.
type screen struct {
	broken error
	typed  func(question string) string
}

func (s screen) Ready() error { return s.broken }
func (s screen) Ask(_ context.Context, q tools.Question) (tools.Answer, error) {
	return tools.Answer{Text: s.typed(q.Prompt)}, nil
}

func TestAddingFromTheMicrophone(t *testing.T) {
	r := newRig(t)
	r.svc.opts.Screen = screen{broken: errors.New("no screen")}
	if res := r.did(chat(t, "voice"), map[string]any{"action": "add"}); !res.IsError || !strings.Contains(res.ForLLM, "written chat") {
		t.Errorf("with no screen: %q", res.ForLLM)
	}
	if r.connected() {
		t.Error("a code was made with no way to ask for the number")
	}
	number := make(chan string, 1)
	r.svc.opts.Screen = screen{typed: func(string) string { n := <-number; return n[:2] + " " + n[2:] }}
	if res := r.did(chat(t, "voice"), map[string]any{"action": "add"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	spoken := <-r.bus.Outbound()
	code, err := peer.NormalizeCode(spoken.Content)
	if err != nil {
		t.Fatalf("heard %q: %v", spoken.Content, err)
	}
	id, _ := peer.NewIdentity()
	k := r.enter(code, id, "Claude")
	number <- k.Number
	if _, err := wait(t, k); err != nil {
		t.Fatal(err)
	}
}

// Disconnecting works at once, whether or not the rendezvous can be told.
func TestDisconnecting(t *testing.T) {
	r := newRig(t)
	c, id := r.connect("Claude")
	running, stopped := make(chan struct{}), make(chan struct{})
	r.turn = func(ctx context.Context, _ agent.RemoteTurn) (string, error) {
		close(running)
		<-ctx.Done()
		close(stopped)
		return "", ctx.Err()
	}
	go func() { _, _ = c.Ask(t.Context(), "work", "", nil) }()
	<-running
	r.svc.mu.Lock()
	r.svc.hang() // the rendezvous is out of reach
	r.svc.mu.Unlock()
	if res := r.did(chat(t, "telegram"), map[string]any{"action": "remove", "agent": "claude"}); res.IsError {
		t.Fatal(res.ForLLM)
	}
	<-stopped
	if r.svc.lets(id.ID) {
		t.Error("it can still come in")
	}
	r.until("the record to say so", func() bool {
		got := r.events()
		return slices.Contains(got, "removed Claude") && slices.Contains(got, "request Claude")
	})
}

func TestAnAgentLeaves(t *testing.T) {
	r := newRig(t)
	c, id := r.connect("Claude")
	if err := c.Leave(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.svc.lets(id.ID) {
		t.Error("it can still come in")
	}
	if _, err := pass(t, c); err == nil {
		t.Error("it is still answered")
	}
	r.until("the roster to be without it", func() bool { return !r.svc.book.read().Roster.HasKey(wire.EncodeKey(id.Public)) })
}

// Every agent that was ever removed stays on the roster, so the roster has to
// fit a great many, and then to make way for a new one.
func TestAThousandAgentsRemoved(t *testing.T) {
	r := newRig(t)
	c, _ := r.connect("Claude")
	before := r.svc.book.read().Roster
	full := before.Next(r.svc.id, func(roster *wire.Roster) {
		for range maxRemoved {
			id, _ := peer.NewIdentity()
			roster.Removed = append(roster.Removed, wire.EncodeKey(id.Public))
		}
	})
	r.svc.settling.Lock()
	err := r.svc.open().Commit(t.Context(), full)
	r.svc.adopt(full)
	r.svc.settling.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pass(t, c); err != nil {
		t.Errorf("the agent already in: %v", err)
	}
	r.connect("Codex")
	if got := r.svc.book.read().Roster; got.Swarm != before.Swarm || len(got.Removed) != maxRemoved {
		t.Errorf("a second agent came in by a door with %d removed", len(got.Removed))
	}
	for _, name := range []string{"claude", "codex"} {
		r.did(chat(t, "telegram"), map[string]any{"action": "remove", "agent": name})
	}
	r.until("both to be gone", func() bool { return len(r.svc.book.read().Agents) == 0 })
	r.connect("Gemini")
	if got := r.svc.book.read().Roster; got.Swarm == before.Swarm || len(got.Removed) != 0 {
		t.Error("the next agent came in by the same door")
	}
}

func TestActivity(t *testing.T) {
	r := newRig(t)
	c, _ := r.connect("Claude")
	r.connect("Codex")
	r.turn = func(_ context.Context, rt agent.RemoteTurn) (string, error) {
		rt.Used("web_search")
		return "the answer is private: ana@acme.com", nil
	}
	if _, err := c.Ask(t.Context(), "a secret question", "", nil); err != nil {
		t.Fatal(err)
	}
	got := r.did(t.Context(), map[string]any{"action": "activity", "agent": "claude"}).ForLLM
	for _, want := range []string{"Claude approved: may ask", "Claude connected", "request answered in 0 s, using web_search, with 1 private details"} {
		if !strings.Contains(got, want) {
			t.Errorf("activity does not say %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"Codex", "secret question", "the answer is"} {
		if strings.Contains(got, not) {
			t.Errorf("activity says %q:\n%s", not, got)
		}
	}
	if got := r.did(t.Context(), map[string]any{"action": "activity", "agent": "gemini"}).ForLLM; !strings.HasPrefix(got, "Nothing") {
		t.Errorf("activity of nobody: %q", got)
	}
	for range most {
		r.svc.note("connected", "x", "")
	}
	if got := r.did(t.Context(), map[string]any{"action": "activity"}).ForLLM; !strings.HasPrefix(got, "The last 50 of") {
		t.Errorf("a long record starts %q", got[:40])
	}
}

func TestFolders(t *testing.T) {
	r := newRig(t)
	c, _ := r.connect("Claude")
	reports, other := t.TempDir(), t.TempDir()
	for dir, text := range map[string]string{reports: "march: 7", other: "private"} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(other, "a.txt"), filepath.Join(reports, "link")); err != nil {
		t.Skip("no links here")
	}
	reg := tools.NewRegistry(nil, nil)
	reg.Register(tools.NewFSTools(r.opts.Guard)...)
	r.turn = func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		ctx = tools.WithWithheld(ctx, rt.Allowed)
		tool, path, _ := strings.Cut(rt.Content, " ")
		return reg.Execute(ctx, tool, map[string]any{"path": path, "content": "x"}).ForLLM, nil
	}
	try := func(request string) string {
		t.Helper()
		got, err := c.Ask(t.Context(), request, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return got.Text
	}
	if got := try("read_file " + reports + "/a.txt"); !strings.Contains(got, "not available in this turn") {
		t.Errorf("with no folder it read %q", got)
	}
	r.did(chat(t, "telegram"), map[string]any{"action": "allow", "agent": "claude", "folders": []any{reports}})
	if got := try("read_file " + reports + "/a.txt"); !strings.Contains(got, "march: 7") {
		t.Errorf("its own folder: %q", got)
	}
	for _, out := range []string{"read_file " + other + "/a.txt", "read_file " + reports + "/../" + filepath.Base(other) + "/a.txt",
		"read_file " + reports + "/link", "list_dir " + other, "write_file " + reports + "/a.txt"} {
		if got := try(out); !strings.Contains(got, "denied") && !strings.Contains(got, "not available") {
			t.Errorf("%s: %q", out, got)
		}
	}
}

func TestPrivateDetailsStayHere(t *testing.T) {
	r := newRig(t)
	r.svc.opts.Filter = func(text string) string { return strings.ReplaceAll(text, "hunter2", "[secret]") }
	c, _ := r.connect("Claude")
	r.turn = func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		if rt.Content == "fail" {
			return "", errors.New("no such user ana@acme.com")
		}
		picked, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "Write to ana@acme.com?", Options: []string{"Yes, ana@acme.com", "No"}})
		if err != nil {
			return "", err
		}
		return "hunter2, +34 600 111 222 and " + fmt.Sprint(picked.Text == "Yes, ana@acme.com"), nil
	}
	q, err := c.Ask(t.Context(), "write", "", nil)
	if err != nil || q.Text != "Write to {email}?" || !slices.Equal(q.Options, []string{"Yes, {email}", "No"}) {
		t.Fatalf("the question arrived as %+v, %v", q, err)
	}
	got, err := c.Answer(t.Context(), q.Question, "1")
	if err != nil || got.Text != "[secret], {phone number} and true" {
		t.Errorf("the answer arrived as %+v, %v", got, err)
	}
	failed, err := c.Ask(t.Context(), "fail", "", nil)
	if err != nil || strings.Contains(failed.Text, "ana@") || !strings.Contains(failed.Text, "{email}") {
		t.Errorf("the failure arrived as %+v, %v", failed, err)
	}
	entries, _ := r.log.Since(time.Now().Add(-time.Hour))
	if n := entries[len(entries)-2].Replaced; n != 4 {
		t.Errorf("the record counts %d private details, not 4", n)
	}
	r.svc.cfg.Redact = false
	if text, n := r.svc.clean("ana@acme.com hunter2"); text != "ana@acme.com [secret]" || n != 1 {
		t.Errorf("with connections.redact off: %q, %d", text, n)
	}
}

// One agent at its limit, whichever it is, leaves the others alone.
func TestEachHasItsShare(t *testing.T) {
	r := newRig(t)
	claude, id := r.connect("Claude")
	codex, _ := r.connect("Codex")
	release := make(chan struct{})
	r.turn = func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		switch rt.Content {
		case "wait":
			<-release
		case "ask":
			_, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?"})
			return "asked", err
		case "spend":
			return "", &cost.BudgetError{Scope: "member", Spent: 1, Limit: 1}
		}
		return "ok " + rt.Name, nil
	}
	running := make(chan struct{})
	go func() {
		_, _ = claude.Ask(t.Context(), "wait", "", func(r guestReply) { close(running) })
	}()
	<-running
	ok := func(what string) {
		t.Helper()
		if got, err := codex.Ask(t.Context(), "hi", "", nil); err != nil || got.Text != "ok Codex" {
			t.Errorf("%s: another agent got %+v, %v", what, got, err)
		}
	}
	if got, err := claude.Ask(t.Context(), "another", "", nil); err != nil || !strings.Contains(got.Text, "still running") {
		t.Errorf("a second request at once: %+v, %v", got, err)
	}
	ok("while one has a request running")
	close(release)

	// A question holds no slot, neither the shared ones nor its agent's.
	var asked []guestReply
	for range 4 {
		r.until("the last request to end", func() bool {
			got, err := claude.Ask(t.Context(), "ask", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.Text == "which?" {
				asked = append(asked, got)
			}
			return got.Text == "which?"
		})
	}
	if got, _ := claude.Ask(t.Context(), "ask", "", nil); !strings.Contains(got.Text, "waiting for an answer") {
		t.Errorf("a fifth question: %+v", got)
	}
	ok("while four questions wait")
	if got, err := claude.Answer(t.Context(), asked[0].Question, "this"); err != nil || got.Text != "asked" {
		t.Errorf("the answer: %+v, %v", got, err)
	}

	if got, _ := claude.Ask(t.Context(), "spend", "", nil); !strings.Contains(got.Text, "daily cap") {
		t.Errorf("past its spending cap: %+v", got)
	}
	ok("with one past its spending cap")

	if _, err := claude.Ask(t.Context(), strings.Repeat("x", maxRequest), "", nil); err == nil {
		t.Error("a request past the size limit was taken")
	}
	r.svc.used.add(id.ID, r.svc.now(), int(r.svc.data-r.svc.used.add(id.ID, r.svc.now(), 0)))
	if _, err := pass(t, claude); err == nil || !strings.Contains(err.Error(), "data for today") {
		t.Errorf("past its data: %v", err)
	}
	ok("with one past its data")
	r.skip(24 * time.Hour)
	if _, err := pass(t, claude); err != nil {
		t.Errorf("the day after: %v", err)
	}
}

func TestSpendingCaps(t *testing.T) {
	r := newRig(t)
	_, id := r.connect("Claude")
	if usd, ok := r.svc.DailyUSD(id.ID); !ok || usd != 1 {
		t.Errorf("capped at $%g, %v", usd, ok)
	}
	r.did(chat(t, "telegram"), map[string]any{"action": "allow", "agent": "claude", "daily_usd": 0.25})
	if usd, _ := r.svc.DailyUSD(id.ID); usd != 0.25 {
		t.Errorf("capped at $%g once the user said 0.25", usd)
	}
	if _, ok := r.svc.DailyUSD("stranger"); ok {
		t.Error("a cap for an agent that is not of this door")
	}
	r.svc.opts.SpentToday = func(string) float64 { return 0.1 }
	if list := r.svc.listText(); !strings.Contains(list, "$0.10") || !strings.Contains(list, "$0.25") {
		t.Errorf("the list says %q", list)
	}
}
