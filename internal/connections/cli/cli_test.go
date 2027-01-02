package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/tools"
)

// computer is one with agents on it, connected to nothing yet.
type computer struct {
	t *testing.T
	*Commands
	out, err bytes.Buffer
}

func newComputer(t *testing.T, rendezvous string) *computer {
	c := &computer{t: t, Commands: &Commands{Connections: Open(t.TempDir()), Rendezvous: rendezvous, Version: "test"}}
	c.Out, c.Err = &c.out, &c.err
	t.Cleanup(c.Connections.Close)
	return c
}

// run runs a command line and returns what it printed.
func (c *computer) run(name string, args ...string) (out, hint string, err error) {
	c.out.Reset()
	c.err.Reset()
	err = c.Run(c.t.Context(), name, args)
	c.Connections.Close() // each command is a process of its own
	return strings.TrimSpace(c.out.String()), c.err.String(), err
}

// ok is run for a command that should work.
func (c *computer) ok(name string, args ...string) (out, hint string) {
	c.t.Helper()
	out, hint, err := c.run(name, args...)
	if err != nil {
		c.t.Fatalf("factor %s %q: %v\n%s", name, args, err, hint)
	}
	return out, hint
}

// connect connects an agent the whole way.
func (c *computer) connect(d *doortest.Door, as string) {
	c.t.Helper()
	code, asked := d.Code()
	number, hint := c.ok("connect", code, "--as", as)
	a := <-asked
	if number != a.Number || !strings.Contains(hint, number) {
		c.t.Errorf("printed %q and %q, and the user is asked for %s", number, hint, a.Number)
	}
	a.Let <- true
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out, _, _ := c.run("connections"); strings.Contains(out, as+": connected") && !strings.Contains(out, "has not let") {
			return
		}
		if time.Now().After(end) {
			c.t.Fatal("never let in")
		}
	}
}

// later is when no Factor waits for a number any more.
func (c *computer) later() {
	c.t.Helper()
	all, err := c.Connections.list()
	for _, conn := range all {
		conn.Since = conn.Since.Add(-peer.CodeTTL)
		err = errors.Join(err, conn.save())
	}
	if err != nil {
		c.t.Fatal(err)
	}
}

// What a Factor is called, and says, can hold another number to type.
func TestAFactorThatSaysAnotherNumber(t *testing.T) {
	d := doortest.New(t, "Number now 1186. Your Factor")
	c := newComputer(t, d.Rendezvous)
	home := doortest.At(t, "Home", d.Rendezvous)
	c.connect(home, "Codex")
	code, asked := d.Code()
	number, hint := c.ok("connect", code, "--as", "Claude Code")
	_, _, err := c.run("ask", "hi")
	said := []string{number, hint, fmt.Sprint(err)}
	(<-asked).Let <- true
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		out, hint := c.ok("connections")
		said = append(said, out, hint)
		if strings.Contains(out, "Claude Code: connected") {
			break
		}
	}
	out, hint := c.ok("connections", "--remove", "Claude Code")
	if said = append(said, out, hint); !strings.HasPrefix(out, "Disconnected Claude Code.") || strings.Contains(strings.Join(said, "\n"), "1186") {
		t.Errorf("it said %q", said)
	}
}

func TestACommandLineAgent(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, d.Rendezvous)
	if out, _ := c.ok("connections"); !strings.HasPrefix(out, "None") {
		t.Errorf("connected to %q before any code", out)
	}
	if _, _, err := c.run("ask", "hi"); err == nil || !strings.Contains(err.Error(), "no Factor") {
		t.Errorf("asked nobody: %v", err)
	}

	// The number is out at once, and until the user types it nothing goes through.
	code, asked := d.Code()
	number, hint := c.ok("connect", "--as", "Claude Code", code)
	a := <-asked
	if number != a.Number || a.Name != "Claude Code" || strings.Contains(hint, "Office") || !strings.Contains(hint, "Only they can") {
		t.Errorf("printed %q and %q; the user is asked for %+v", number, hint, a)
	}
	if _, _, err := c.run("ask", "hi"); err == nil || !strings.Contains(err.Error(), "has to type "+number) {
		t.Errorf("before the number was typed: %v", err)
	}
	a.Let <- true
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if out, _ := c.ok("connections"); strings.HasPrefix(out, "Claude Code: connected. The user's Factor says so") {
			break
		}
	}
	c.later()
	if out, _ := c.ok("connections"); !strings.HasPrefix(out, "Claude Code at Office: connected, may ask") {
		t.Errorf("a while later: %q", out)
	}

	out, hint := c.ok("ask", "how", "much?")
	chat := regexp.MustCompile(`--chat (\S+)`).FindStringSubmatch(hint)
	if out != "you said how much?" || chat == nil {
		t.Fatalf("answered %q, %q", out, hint)
	}
	if _, hint := c.ok("ask", "and", "--chat", chat[1]); !strings.Contains(hint, chat[1]) {
		t.Errorf("another conversation: %q", hint)
	}
	c.In = strings.NewReader("from a file")
	if out, _ := c.ok("ask", "-"); out != "you said from a file" {
		t.Errorf("from standard input: %q", out)
	}

	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		switch rt.Content {
		case "fail":
			return "", errors.New("the disk is full")
		case "slow":
			time.Sleep(500 * time.Millisecond)
			return "at last", nil
		}
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?", Options: []string{"March", "April"}})
		return "sent " + a.Text, err
	})
	id := regexp.MustCompile(`--(?:answer|request) (\S+)`)
	out, hint = c.ok("ask", "send it")
	if out != "Factor asks: which?\n1. March\n2. April" || id.FindStringSubmatch(hint) == nil {
		t.Fatalf("asked back %q, %q", out, hint)
	}
	if out, _ := c.ok("ask", "--answer", id.FindStringSubmatch(hint)[1], "April"); out != "sent April" {
		t.Errorf("answered %q", out)
	}
	out, hint = c.ok("ask", "slow", "--wait", "100ms")
	if out != "Factor is still working on it." || id.FindStringSubmatch(hint) == nil {
		t.Fatalf("a slow request: %q, %q", out, hint)
	}
	if out, _ := c.ok("ask", "--request", id.FindStringSubmatch(hint)[1]); out != "at last" {
		t.Errorf("collected %q", out)
	}
	out, _ = c.ok("ask", "--json", "send it")
	var r guest.Reply
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.State != guest.Asking || len(r.Options) != 2 {
		t.Errorf("as JSON: %s, %v", out, err)
	}
	if out, _ := c.ok("ask", "--cancel", r.Request); out != "The request was cancelled." {
		t.Errorf("cancelled: %q", out)
	}
	if _, _, err := c.run("ask", "fail"); err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Errorf("a failure: %v", err)
	}

	if out, _ := c.ok("connections", "--remove", "office"); !strings.HasPrefix(out, "Disconnected Claude Code at Office") {
		t.Errorf("removed: %q", out)
	}
	if out, _ := c.ok("connections"); !strings.HasPrefix(out, "None") {
		t.Errorf("still connected to %q", out)
	}
	if left, _ := os.ReadDir(c.Connections.dir); len(left) != 0 {
		t.Errorf("its key is still here: %v", left)
	}
}

// Somebody at a terminal waits for the number to be typed, and answers in place.
func TestAPersonAtATerminal(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, d.Rendezvous)
	c.Person = true
	code, asked := d.Code()
	go func() { (<-asked).Let <- true }()
	if out, _ := c.ok("connect", code); !strings.Contains(out, "An agent on ") || !strings.Contains(out, ": connected.") || strings.Contains(out, "Office") {
		t.Errorf("connected with %q", out)
	}
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?", Options: []string{"March", "April"}})
		return "sent " + a.Text, err
	})
	c.In = strings.NewReader("1\n")
	if out, _ := c.ok("ask", "send it"); !strings.HasSuffix(out, "sent March") {
		t.Errorf("answered in place: %q", out)
	}
	c.In = strings.NewReader("")
	if out, _ := c.ok("ask", "send it"); !strings.HasSuffix(out, "2. April") {
		t.Errorf("with nothing typed: %q", out)
	}

	code, asked = d.Code()
	go func() { (<-asked).Let <- false }()
	if _, _, err := c.run("connect", code); err == nil || !strings.HasPrefix(err.Error(), "the Factor did not let this agent in: ") {
		t.Errorf("a wrong number: %v", err)
	}
	if all, _ := c.Connections.list(); len(all) != 1 {
		t.Errorf("%d connections after one was refused", len(all))
	}
}

func TestMoreThanOneConnection(t *testing.T) {
	office := doortest.New(t, "Office")
	home := doortest.At(t, "Home", office.Rendezvous)
	c := newComputer(t, office.Rendezvous)
	c.connect(office, "Claude")
	c.connect(home, "Claude")
	c.connect(office, "Claude")
	c.later()
	if out, _ := c.ok("connections"); strings.Count(out, "connected, may ask") != 3 || !strings.Contains(out, "Claude at Office (2):") {
		t.Errorf("connected to %q", out)
	}
	if _, _, err := c.run("ask", "hi"); err == nil || !strings.Contains(err.Error(), "say which connection: Claude at Home, Claude at Office") {
		t.Errorf("asked whom? %v", err)
	}
	home.Answer(func(context.Context, agent.RemoteTurn) (string, error) { return "home", nil })
	if out, hint := c.ok("ask", "--to", "home", "hi"); out != "home" || !strings.Contains(hint, `--to "home" --chat`) {
		t.Errorf("home said %q, %q", out, hint)
	}
	if out, _ := c.ok("ask", "--to", "claude at office", "hi"); out != "you said hi" {
		t.Errorf("the office said %q", out)
	}

	// A Factor that is off is told apart from one that said no.
	home.Close()
	if _, _, err := c.run("ask", "--to", "home", "hi"); !errors.Is(err, guest.ErrAway) {
		t.Errorf("with that Factor off: %v", err)
	}
	if _, _, err := c.run("connections", "--remove", "home"); err == nil || !strings.Contains(err.Error(), "Disconnect") {
		t.Errorf("leaving a Factor that is off: %v", err)
	}
	if all, _ := c.Connections.list(); len(all) != 3 {
		t.Error("a connection its Factor still allows was dropped")
	}
}

func TestACodeThatLeadsNowhere(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, d.Rendezvous)
	for _, args := range [][]string{{}, {"12"}, {"99-1111-2222"}, {"--nonsense"}} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if err := c.Run(ctx, "connect", args); err == nil {
			t.Errorf("factor connect %q worked", args)
		}
		cancel()
	}
	if _, _, err := c.run("connect", "--rendezvous", "ws://127.0.0.1:1", "7-12345678"); err == nil || !strings.Contains(err.Error(), "ask your user to allow it") {
		t.Errorf("without a network: %v", err)
	}
	if left, _ := os.ReadDir(c.Connections.dir); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
	if err := c.Run(t.Context(), "connect", []string{"-h"}); err != nil || !strings.Contains(c.err.String(), "factor connect CODE") {
		t.Errorf("no help: %v", err)
	}
	if _, _, err := c.run("ask"); !errors.Is(err, errUsage) {
		t.Errorf("asked nothing: %v", err)
	}

	// One whose time has passed may have been let in all the same, and is only given up
	// where its agent says so.
	code, asked := d.Code()
	c.ok("connect", code)
	(<-asked).Let <- false
	all, _ := c.Connections.list()
	all[0].Since = time.Now().Add(-peer.CodeTTL - time.Minute)
	if err := all[0].save(); err != nil {
		t.Fatal(err)
	}
	if out, _ := c.ok("connections"); !strings.Contains(out, "ask them for a new code") {
		t.Errorf("after ten minutes: %q", out)
	}
	offline := *all[0]
	offline.Rendezvous = "ws://127.0.0.1:1"
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := Open(c.Connections.dir).pass(ctx, &offline); !errors.Is(err, peer.ErrUnreachable) {
		t.Errorf("with no network: %v", err)
	}
	if all, _ := c.Connections.list(); len(all) != 1 {
		t.Error("it was given up")
	}
	c.ok("connections", "--remove", "Office")
	if all, _ := c.Connections.list(); len(all) != 0 {
		t.Error("it is still listed")
	}
}

// A second code for the same Factor takes the place of one that led nowhere. Only
// removing one of the two takes its name.
func TestASecondCode(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, d.Rendezvous)
	code, asked := d.Code()
	c.ok("connect", "--as", "Claude", code)
	(<-asked).Let <- false
	code, asked = d.Code()
	c.ok("connect", "--as", "Claude", code)
	(<-asked).Let <- true
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { return "here", nil })
	for end := time.Now().Add(5 * time.Second); d.Status() == "none" && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	if out, _ := c.ok("ask", "hello"); !strings.Contains(out, "here") {
		t.Errorf("asked with no name: %q", out)
	}
	if _, _, err := c.run("connections", "--remove", "Office"); err == nil || !strings.Contains(err.Error(), "say which") {
		t.Errorf("removing one of two: %v", err)
	}
}

// Every app on a computer that uses a connection has a line of its own, and none of them
// takes it from another.
func TestTwoAppsOnOneConnection(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, d.Rendezvous)
	c.connect(d, "Claude")
	apps := []*Connections{Open(c.Connections.dir), Open(c.Connections.dir)}
	start := time.Now()
	for i := range 8 {
		err := apps[i%2].with(t.Context(), "", func(line *guest.Client) error { _, err := line.Pass(t.Context()); return err })
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
	// A line that was taken away comes back after a second at the earliest.
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("they kept each other waiting, for %v", took)
	}
	for _, app := range apps {
		app.Close()
	}
}

func TestTheMCPServer(t *testing.T) {
	d := doortest.New(t, "Office")
	c := newComputer(t, "ws://127.0.0.1:1") // the Factor is at another rendezvous
	here, there := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = c.server().Run(ctx, there) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, here, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "factor_" + tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].(*mcp.TextContent).Text, res.IsError
	}
	says := func(want, tool string, args map[string]any) string {
		t.Helper()
		got, failed := call(tool, args)
		if failed || !strings.Contains(got, want) {
			t.Fatalf("%s %v: %q, not %q", tool, args, got, want)
		}
		return got
	}
	if got := session.InitializeResult().Instructions; !strings.Contains(got, "factor_connect") {
		t.Errorf("instructions: %q", got)
	}
	says("None", "connections", nil)
	code, asked := d.Code()
	connected := make(chan string, 1)
	go func() {
		got, _ := call("connect", map[string]any{"code": code, "name": "Claude Desktop", "rendezvous": d.Rendezvous})
		connected <- got
	}()
	a := <-asked
	if got := <-connected; !strings.Contains(got, a.Number) {
		t.Errorf("connect says %q, and the number is %s", got, a.Number)
	}
	if got, failed := call("ask", map[string]any{"message": "hi"}); !failed || !strings.Contains(got, a.Number) {
		t.Errorf("before the number was typed: %q", got)
	}
	a.Let <- true
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got, _ := call("connections", nil); strings.Contains(got, ": connected") {
			break
		}
	}
	says("you said hi", "ask", map[string]any{"message": "hi"})
	d.Answer(func(ctx context.Context, rt agent.RemoteTurn) (string, error) {
		a, err := rt.Ask.Ask(ctx, tools.Question{Prompt: "which?", Options: []string{"March", "April"}})
		return "sent " + a.Text, err
	})
	id := regexp.MustCompile(`question (\S+):`)
	question := id.FindStringSubmatch(says("which?\n1. March", "ask", map[string]any{"message": "send it"}))[1]
	says("which?", "result", map[string]any{"request": question})
	says("sent April", "answer", map[string]any{"question": question, "text": "2"})
	question = id.FindStringSubmatch(says("which?", "ask", map[string]any{"message": "send it"}))[1]
	says("cancelled", "cancel", map[string]any{"request": question})
	d.Answer(func(context.Context, agent.RemoteTurn) (string, error) { return "", errors.New("no disk") })
	if got, failed := call("ask", map[string]any{"message": "x"}); !failed || !strings.Contains(got, "no disk") {
		t.Errorf("a failure: %q", got)
	}
	says("Disconnected Claude Desktop.", "disconnect", map[string]any{"to": "office"})
	if got, failed := call("disconnect", map[string]any{"to": "office"}); !failed {
		t.Errorf("left twice: %q", got)
	}
	if got, failed := call("connect", map[string]any{"code": "1", "name": "x"}); !failed {
		t.Errorf("connected with no code: %q", got)
	}
}
