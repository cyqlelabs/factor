//go:build e2e && linux

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/connections/page/phonetest"
)

// An agent made by somebody else is let in by the user, in Telegram, and sends Factor
// requests: from a terminal with the command, and from a phone by the links its app
// writes. What lies between is `factor rendezvous`, which also serves the page.

var page struct {
	once sync.Once
	dir  string
	err  error
}

// newRendezvous runs one with the page on it, and returns its address.
func newRendezvous(t *testing.T) string {
	t.Helper()
	page.once.Do(func() {
		page.dir = filepath.Join(filepath.Dir(factorBin), "page")
		if out, err := exec.Command("go", "run", "github.com/cyqlelabs/factor/internal/connections/page/make", "-out", page.dir).CombinedOutput(); err != nil {
			page.err = fmt.Errorf("%w\n%s", err, out)
		}
	})
	if page.err != nil {
		t.Fatal(page.err)
	}
	port := freePorts(t, 1)
	at := fmt.Sprintf("127.0.0.1:%d", port)
	var log bytes.Buffer
	cmd := exec.Command(factorBin, "rendezvous", "--listen", at, "--stun", at, "--data", filepath.Join(t.TempDir(), "store"), "--init",
		"--page-dir", page.dir)
	cmd.Env, cmd.Stdout, cmd.Stderr = []string{"HOME=" + t.TempDir()}, &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("the rendezvous:\n%s", log.String())
		}
	})
	eventually(t, "the rendezvous coming up", func() bool { return answers("http://" + at + "/healthz") })
	return at
}

// outside is a Factor that agents can connect to, and nothing else.
func outside(t *testing.T, at string, direct bool, think func(asked) answer) *world {
	t.Helper()
	return start(t, setting{noPhone: true, noVoice: true, more: map[string]any{
		"swarm":       map[string]any{"rendezvous": "ws://" + at, "name": "Office"},
		"connections": map[string]any{"page": "https://go.example", "direct": direct},
	}}, func(a asked) answer {
		switch {
		case a.says("Let my agent connect"):
			return use("connections", map[string]any{"action": "add"})
		case a.result && strings.Contains(a.told, "The code went to the user directly"):
			return say("Paste that note into it.")
		case a.says("[system] The outside agent"):
			return say("It is connected.")
		case a.says("Who has been here?"):
			return use("connections", map[string]any{"action": "activity"})
		case a.says("Disconnect it"):
			return use("connections", map[string]any{"action": "remove", "agent": "ChatGPT"})
		case a.says("When is the dentist?"):
			return say("On Thursday at ten. Write to ana.perez@clinicasol.es to move it.")
		case a.says("Book the table"):
			return use("ask_user", map[string]any{"question": "For how many?", "options": []string{"Two", "Four"}})
		}
		return think(a)
	})
}

var (
	codeIn   = regexp.MustCompile(`factor connect (\S+)`)
	number   = regexp.MustCompile(`\b\d{4}\b`)
	answerBy = regexp.MustCompile(`--answer (\S+)`)
)

// invites has the user ask for a code, and returns the note they are to pass on.
func (w *world) invites() string {
	w.Helper()
	w.telegram.write("Let my agent connect")
	note := html.UnescapeString(w.telegram.next(w.T, "the user", "Connect to my Factor"))
	w.telegram.next(w.T, "the user", "Paste that note into it.")
	return note
}

// lets has the user type the number another agent shows.
func (w *world) lets(name, number string) {
	w.Helper()
	w.telegram.next(w.T, "the user", name+" wants to connect to me")
	w.telegram.write(number)
	w.telegram.next(w.T, "the user", "It is connected.")
}

func TestAnAgentInATerminal(t *testing.T) {
	at := newRendezvous(t)
	w := outside(t, at, true, func(a asked) answer {
		if a.result && strings.Contains(a.told, "Four") {
			return say("Booked for four.")
		}
		return say("Done: " + a.told)
	})
	home := t.TempDir()
	// factor runs a command as the agent does, which is not at a terminal.
	factor := func(args ...string) (out, next string, err error) {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(factorBin, args...)
		cmd.Env, cmd.Stdout, cmd.Stderr = []string{"HOME=" + home, "FACTOR_HOME=" + home}, &stdout, &stderr
		err = cmd.Run()
		return stdout.String(), stderr.String(), err
	}
	must := func(args ...string) (out, next string) {
		t.Helper()
		out, next, err := factor(args...)
		if err != nil {
			t.Fatalf("factor %q: %v\n%s%s", args, err, out, next)
		}
		return out, next
	}

	code := codeIn.FindStringSubmatch(w.invites())[1]
	shown, _ := must("connect", code, "--as", "Claude Code", "--rendezvous", "ws://"+at)
	w.lets("Claude Code", number.FindString(shown))

	// It is told what it asks for, less the private details, and nothing is known to the
	// turn that only the user should hear.
	if out, _ := must("ask", "When is the dentist?"); !strings.Contains(out, "On Thursday at ten.") || strings.Contains(out, "ana.perez") {
		t.Errorf("the agent was told %q", out)
	}
	turn := w.model.once(t, "When is the dentist?")
	if strings.Contains(turn.context+turn.told, "4417") {
		t.Error("the turn of an outside agent was given what is about the user")
	}
	for _, tool := range []string{"exec", "write_file", "message_user", "connections"} {
		if turn.mayUse(tool) {
			t.Errorf("an outside agent may use %s", tool)
		}
	}

	// A question goes back to the agent, and not to the user's chat.
	out, next := must("ask", "Book the table")
	if !strings.Contains(out, "For how many?\n1. Two\n2. Four") {
		t.Fatalf("asked back: %q", out)
	}
	if out, _ := must("ask", "--answer", answerBy.FindStringSubmatch(next)[1], "2"); out != "Booked for four.\n" {
		t.Errorf("after the answer: %q", out)
	}

	// The connection outlives the gateway, and the days it was given do not.
	w.stop()
	w.run()
	if out, _ := must("ask", "Still there?"); !strings.HasPrefix(out, "Done: ") {
		t.Errorf("after a restart: %q", out)
	}
	w.stop()
	w.expire()
	w.run()
	if out, next, err := factor("ask", "And now?"); err == nil || len(w.model.when("And now?")) > 0 {
		t.Errorf("after its last day: %q %q", out, next)
	}
	w.telegram.nothingMore(t, "the user")
}

// expire moves the last day of every agent into the past.
func (w *world) expire() {
	w.Helper()
	path := filepath.Join(w.home, "connections", "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		w.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		w.Fatal(err)
	}
	for _, a := range state["agents"].(map[string]any) {
		a.(map[string]any)["until"] = time.Now().Add(-time.Hour)
	}
	if data, err = json.Marshal(state); err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		w.Fatal(err)
	}
}

func TestAnAppOnAPhone(t *testing.T) {
	for name, direct := range map[string]bool{"direct": true, "relayed": false} {
		t.Run(name, func(t *testing.T) { anAppOnAPhone(t, direct) })
	}
}

func anAppOnAPhone(t *testing.T, direct bool) {
	at := newRendezvous(t)
	w := outside(t, at, direct, func(a asked) answer {
		if a.result && strings.Contains(a.told, "Two") {
			return say("Booked for two.")
		}
		if a.result && strings.Contains(a.told, "ChatGPT request answered") {
			return say("ChatGPT, twice.")
		}
		return say("It is gone.")
	})
	p := phonetest.New(t, "ws://"+at)
	p.WatchDirect()

	// The app fills in the links the note shows it.
	links := regexp.MustCompile(`https://go\.example/(#\S+/)<`).FindAllStringSubmatch(w.invites(), -1)
	if len(links) != 2 {
		t.Fatalf("the note shows %d links", len(links))
	}
	connect, request := links[0][1], links[1][1]
	p.Open(connect + "ChatGPT")
	p.Sees("Connect an app to your Factor?")
	p.Taps("Connect")
	shown := number.FindString(p.Sees("Type this number into your Factor"))
	w.lets("ChatGPT", shown)
	p.Taps("Yes, it took it")
	p.Sees("ChatGPT is connected to")

	if got := direct && p.GoesDirect(); got != direct {
		t.Errorf("a direct path: %v", got)
	}
	ask := func(text string) {
		t.Helper()
		// Within the page that is open, whose connection is up already.
		p.Eval(`location.hash = "` + request + url.PathEscape(text) + `"; 0`)
		p.Sees("Send this to Office?")
		p.Taps("Send")
	}
	ask("When is the dentist?")
	if all := p.Sees("On Thursday at ten."); strings.Contains(all, "ana.perez") {
		t.Errorf("the page shows %q", all)
	}
	ask("Book the table")
	p.Sees("For how many?")
	p.Taps("Two")
	p.Sees("Booked for two.")

	w.telegram.write("Who has been here?")
	w.telegram.next(t, "the user", "ChatGPT, twice.")
	w.telegram.write("Disconnect it")
	w.telegram.next(t, "the user", "It is gone.")
	p.Open(request + "Still%20there%3F")
	p.Sees("Office no longer lets ChatGPT in")
	if len(w.model.when("Still there?")) > 0 {
		t.Error("a request of an agent that was removed reached the model")
	}
	w.telegram.nothingMore(t, "the user")
}
