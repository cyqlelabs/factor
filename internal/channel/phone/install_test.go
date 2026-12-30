package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The installer decides whether to build a virtualenv, which Python to build
// it with, and whether the result is usable. All of that is exercised here
// without touching the machine's Python.

type fakeShell struct {
	t *testing.T
	// onPath is what exec.LookPath pretends to find.
	onPath map[string]bool
	// respond decides the outcome of one command; nil means success.
	respond func(argv []string) (string, error)
	ran     [][]string
}

func (f *fakeShell) install() {
	f.t.Helper()
	originalLook, originalRun := lookPath, runCmd
	f.t.Cleanup(func() { lookPath, runCmd = originalLook, originalRun })

	lookPath = func(file string) (string, error) {
		if f.onPath[file] {
			return "/usr/bin/" + file, nil
		}
		return "", exec.ErrNotFound
	}
	runCmd = func(_ context.Context, argv []string) (string, error) {
		f.ran = append(f.ran, argv)
		if f.respond == nil {
			return "", nil
		}
		return f.respond(argv)
	}
}

func (f *fakeShell) commands() string {
	var b strings.Builder
	for _, argv := range f.ran {
		b.WriteString(strings.Join(argv, " "))
		b.WriteString("\n")
	}
	return b.String()
}

// venvWith fakes a virtualenv on disk. installed says whether the pinned
// package is importable in it.
func venvWith(t *testing.T, home string) string {
	t.Helper()
	python := venvPython(home)
	if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(python, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return python
}

func TestFindVoiceShellPythonNeedsBothTheVenvAndThePackage(t *testing.T) {
	home := t.TempDir()

	shell := &fakeShell{t: t}
	shell.install()
	if _, ok := FindVoiceShellPython(home); ok {
		t.Error("found an interpreter with no virtualenv on disk")
	}

	python := venvWith(t, home)
	// The venv exists but Patter is not installed in it: reporting it ready
	// would make the supervisor restart-loop against an ImportError.
	shell.respond = func([]string) (string, error) { return "", errors.New("no such distribution") }
	if _, ok := FindVoiceShellPython(home); ok {
		t.Error("a virtualenv without Patter was reported as ready")
	}

	shell.respond = nil
	got, ok := FindVoiceShellPython(home)
	if !ok || got != python {
		t.Errorf("FindVoiceShellPython = %q, %v; want %q, true", got, ok, python)
	}
	if !strings.Contains(shell.commands(), "importlib.metadata") {
		t.Errorf("the package probe did not query the distribution:\n%s", shell.commands())
	}
	// A venv from before the voice detector has Patter and not its runtime.
	for _, needed := range []string{PackageName, "onnxruntime", "numpy"} {
		if !strings.Contains(shell.commands(), "'"+needed+"'") {
			t.Errorf("the probe did not ask for %s", needed)
		}
	}
}

func TestResolveInterpreter(t *testing.T) {
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true}}
	shell.install()

	dir := t.TempDir()
	existing := filepath.Join(dir, "python")
	if err := os.WriteFile(existing, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got, err := resolveInterpreter(existing); err != nil || got != existing {
		t.Errorf("an explicit path = %q, %v", got, err)
	}
	if _, err := resolveInterpreter(filepath.Join(dir, "nope")); err == nil {
		t.Error("a missing explicit path was accepted")
	} else if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error = %v", err)
	}
	if got, err := resolveInterpreter("python3"); err != nil || got != "/usr/bin/python3" {
		t.Errorf("a bare name = %q, %v", got, err)
	}
	if _, err := resolveInterpreter("python-that-is-not-here"); err == nil {
		t.Error("a bare name that is not on PATH was accepted")
	}
	if _, err := resolveInterpreter(dir); err == nil {
		t.Error("a directory was accepted as an interpreter")
	}
}

func TestSystemPythonPicksANewEnoughInterpreter(t *testing.T) {
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3.11": true, "python3": true}}
	shell.install()
	// Pretend only 3.11 satisfies the version check.
	shell.respond = func(argv []string) (string, error) {
		if strings.Contains(argv[0], "3.11") {
			return "", nil
		}
		return "", errors.New("exit status 1")
	}
	got, err := systemPython()
	if err != nil {
		t.Fatalf("systemPython: %v", err)
	}
	if got != "/usr/bin/python3.11" {
		t.Errorf("systemPython = %q, want the new-enough interpreter", got)
	}
}

func TestSystemPythonExplainsWhatItRejected(t *testing.T) {
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true}}
	shell.install()
	shell.respond = func([]string) (string, error) { return "", errors.New("exit status 1") }

	_, err := systemPython()
	if err == nil {
		t.Fatal("an old Python was accepted")
	}
	for _, want := range []string{"python3", "3.11"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	shell.onPath = map[string]bool{}
	if _, err := systemPython(); err == nil || !strings.Contains(err.Error(), "no Python interpreter found") {
		t.Errorf("with no Python at all, error = %v", err)
	}
}

// The boxes with a Python too old for Patter are the ones a small install is
// for, and uv is usually on them already: it runs the memory engine.
func TestInstallTakesPythonFromUvWhereTheMachineHasNone(t *testing.T) {
	home := t.TempDir()
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true, "uv": true}}
	shell.install()
	shell.respond = func(argv []string) (string, error) {
		switch {
		case strings.Contains(strings.Join(argv, " "), "version_info"):
			return "", errors.New("exit status 1")
		case argv[1] == "venv":
			venvWith(t, home)
		}
		return "", nil
	}
	if _, err := Install(context.Background(), home, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if want := "/usr/bin/uv venv --seed --allow-existing --python " + uvPython + " " + VenvDir(home); !strings.Contains(shell.commands(), want) {
		t.Errorf("ran:\n%s\nwant %q", shell.commands(), want)
	}

	shell.onPath["uv"] = false
	if _, err := Install(context.Background(), t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "none is Python 3.11") {
		t.Errorf("without uv either, error = %v", err)
	}
}

func TestInstallBuildsAVirtualenvAndPinsThePackage(t *testing.T) {
	home := t.TempDir()
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true}}
	shell.install()
	shell.respond = func(argv []string) (string, error) {
		// The venv appears the moment it is created.
		if len(argv) > 2 && argv[1] == "-m" && argv[2] == "venv" {
			venvWith(t, home)
		}
		return "", nil
	}

	var steps []string
	path, err := Install(context.Background(), home, func(format string, args ...any) {
		steps = append(steps, format)
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if path != venvPython(home) {
		t.Errorf("Install returned %q, want the venv interpreter", path)
	}
	ran := shell.commands()
	if !strings.Contains(ran, "-m venv "+VenvDir(home)) {
		t.Errorf("no virtualenv was created:\n%s", ran)
	}
	if !strings.Contains(ran, venvPip(home)+" install --upgrade "+PackageSpec) {
		t.Errorf("the pinned package was not installed:\n%s", ran)
	}
	if len(steps) == 0 {
		t.Error("the installer reported no progress")
	}
}

func TestInstallReusesAnExistingVirtualenv(t *testing.T) {
	home := t.TempDir()
	venvWith(t, home)
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true}}
	shell.install()

	if _, err := Install(context.Background(), home, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if strings.Contains(shell.commands(), "-m venv") {
		t.Errorf("an existing virtualenv was rebuilt:\n%s", shell.commands())
	}
}

func TestInstallReportsFailures(t *testing.T) {
	cases := []struct {
		name    string
		onPath  map[string]bool
		respond func(home string) func([]string) (string, error)
		wantErr string
	}{
		{
			name:    "no usable python",
			onPath:  map[string]bool{},
			wantErr: "no Python interpreter found",
		},
		{
			name:   "the virtualenv cannot be created",
			onPath: map[string]bool{"python3": true},
			respond: func(string) func([]string) (string, error) {
				return func(argv []string) (string, error) {
					if len(argv) > 2 && argv[2] == "venv" {
						return "permission denied", errors.New("exit status 1")
					}
					return "", nil
				}
			},
			wantErr: "could not create",
		},
		{
			name:   "pip fails",
			onPath: map[string]bool{"python3": true},
			respond: func(home string) func([]string) (string, error) {
				return func(argv []string) (string, error) {
					if strings.Contains(argv[0], "pip") {
						return "network unreachable", errors.New("exit status 1")
					}
					return "", nil
				}
			},
			wantErr: "could not install " + PackageSpec,
		},
		{
			name:   "pip lies about success",
			onPath: map[string]bool{"python3": true},
			respond: func(string) func([]string) (string, error) {
				return func([]string) (string, error) { return "", nil }
			},
			wantErr: "still not importable",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			shell := &fakeShell{t: t, onPath: c.onPath}
			shell.install()
			if c.respond != nil {
				shell.respond = c.respond(home)
			}
			_, err := Install(context.Background(), home, nil)
			if err == nil {
				t.Fatalf("Install succeeded; wanted %q", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %q, want it to mention %q", err, c.wantErr)
			}
		})
	}
}

func TestEnsurePatter(t *testing.T) {
	home := t.TempDir()
	shell := &fakeShell{t: t, onPath: map[string]bool{"python3": true}}
	shell.install()

	// Auto-install off and nothing installed: an actionable error, no work.
	_, installed, err := EnsurePatter(context.Background(), home, false, nil)
	if err == nil || installed {
		t.Fatalf("EnsurePatter installed with auto_install off (installed=%v, err=%v)", installed, err)
	}
	if !strings.Contains(err.Error(), InstallHint()) {
		t.Errorf("error %q does not tell the user how to install it", err)
	}

	shell.respond = func(argv []string) (string, error) {
		if len(argv) > 2 && argv[2] == "venv" {
			venvWith(t, home)
		}
		return "", nil
	}
	path, installed, err := EnsurePatter(context.Background(), home, true, nil)
	if err != nil || !installed || path == "" {
		t.Fatalf("EnsurePatter = %q, %v, %v", path, installed, err)
	}

	// Already installed: found, not reinstalled.
	shell.ran = nil
	_, installed, err = EnsurePatter(context.Background(), home, true, nil)
	if err != nil || installed {
		t.Errorf("EnsurePatter reinstalled an existing venv (installed=%v, err=%v)", installed, err)
	}
	if strings.Contains(shell.commands(), "-m venv") {
		t.Errorf("an existing install was rebuilt:\n%s", shell.commands())
	}
}

func TestEnsurePatterPropagatesInstallFailure(t *testing.T) {
	shell := &fakeShell{t: t, onPath: map[string]bool{}}
	shell.install()
	if _, _, err := EnsurePatter(context.Background(), t.TempDir(), true, nil); err == nil {
		t.Error("a failed install was reported as success")
	}
}

func TestWriteScriptIsIdempotentAndSelfHealing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "voiceshell.py")
	if err := WriteScript(path); err != nil {
		t.Fatalf("WriteScript: %v", err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && first.Mode().Perm() != 0o600 {
		t.Errorf("script mode = %v, want 0600 (it carries no secrets, but nothing else should edit it)", first.Mode().Perm())
	}

	// An unchanged script is left alone…
	if err := WriteScript(path); err != nil {
		t.Fatalf("second WriteScript: %v", err)
	}
	// …and an edited or truncated one is restored, so a Factor upgrade always
	// ships the script its Go side expects.
	if err := os.WriteFile(path, []byte("# tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteScript(path); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != string(voiceShellScript) {
		t.Error("an edited script was not restored")
	}
	beside, err := os.ReadFile(filepath.Join(filepath.Dir(path), "phonecall.py"))
	if err != nil || string(beside) != string(conversationScript) {
		t.Errorf("the module the script imports is not beside it: %v", err)
	}
}

func TestWriteScriptReportsAnUnusableLocation(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteScript(filepath.Join(blocker, "sub", "voiceshell.py")); err == nil {
		t.Error("WriteScript succeeded under a file")
	}
}

// The embedded script is the whole Patter integration; if it is not valid
// Python nothing else in this package matters.
func TestEmbeddedScriptIsValidPython(t *testing.T) {
	if len(voiceShellScript) == 0 {
		t.Fatal("the voice shell script was not embedded")
	}
	for _, marker := range []string{"sys.stdin.readline()", "/internal/call-event", "getpatter"} {
		if !strings.Contains(string(voiceShellScript), marker) {
			t.Errorf("the embedded script never mentions %q", marker)
		}
	}

	python, err := systemPython()
	if err != nil {
		t.Skip("no Python interpreter this machine can run the voice shell with")
	}
	path := filepath.Join(t.TempDir(), "voiceshell.py")
	if err := WriteScript(path); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python, "-m", "py_compile", path).CombinedOutput()
	if err != nil {
		t.Errorf("the embedded script does not compile: %v\n%s", err, out)
	}
}

// carrierCall is one request the fake carrier saw.
type carrierCall struct {
	method string
	path   string
	body   map[string]string
	auth   string
}

// runShellFunc executes the embedded script against a fake carrier and calls
// one of its functions. The script's imports of Patter all sit inside
// functions, so it loads on a machine that has never installed it.
func runShellFunc(t *testing.T, carrierBase, snippet string) string {
	t.Helper()
	python, err := systemPython()
	if err != nil {
		t.Skip("no Python interpreter this machine can run the voice shell with")
	}
	path := filepath.Join(t.TempDir(), "voiceshell.py")
	if err := WriteScript(path); err != nil {
		t.Fatal(err)
	}
	driver := `
import importlib.util, os, sys
sys.path.insert(0, os.path.dirname(os.environ["SCRIPT"]))
spec = importlib.util.spec_from_file_location("voiceshell", os.environ["SCRIPT"])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
mod.TELNYX_API = os.environ["CARRIER_BASE"]
` + snippet
	cmd := exec.Command(python, "-c", driver)
	cmd.Env = append(os.Environ(), "SCRIPT="+path, "CARRIER_BASE="+carrierBase)
	cmd.Stdin = strings.NewReader(`{"bridge_url":"http://127.0.0.1:1","bridge_token":"tok",` +
		`"carrier":{"name":"telnyx","api_key":"telnyx-secret","connection_id":"285123",` +
		`"phone_number":"+15550002222"}}` + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the shell script failed: %v\n%s", err, out)
	}
	return string(out)
}

// The Telnyx webhook is the one piece of carrier setup Patter does not do
// itself, so it is exercised for real rather than trusted: the script has to
// read the application back before updating it, because Telnyx rejects an
// update that drops the name.
func TestScriptPointsTheTelnyxWebhookAtThisShell(t *testing.T) {
	var mu sync.Mutex
	var seen []carrierCall
	current := "https://stale.example/webhooks/telnyx/voice"

	carrier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, carrierCall{r.Method, r.URL.EscapedPath(), body, r.Header.Get("Authorization")})
		reply := fmt.Sprintf(`{"data":{"application_name":"factor-voice","webhook_event_url":%q}}`, current)
		mu.Unlock()
		_, _ = w.Write([]byte(reply))
	}))
	defer carrier.Close()

	const wanted = "https://tunnel.example/webhooks/telnyx/voice"
	runShellFunc(t, carrier.URL, fmt.Sprintf("mod.point_telnyx_webhook(%q)", wanted))

	mu.Lock()
	got := append([]carrierCall{}, seen...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("the carrier saw %d requests, want a read then an update: %+v", len(got), got)
	}
	if got[0].method != http.MethodGet || got[0].path != "/v2/call_control_applications/285123" {
		t.Errorf("first request = %s %s, want a read of the call control application", got[0].method, got[0].path)
	}
	if got[1].method != http.MethodPatch {
		t.Errorf("second request = %s, want PATCH", got[1].method)
	}
	if got[1].body["webhook_event_url"] != wanted {
		t.Errorf("webhook_event_url = %q, want %q", got[1].body["webhook_event_url"], wanted)
	}
	// Telnyx requires the name on every update, and inventing one would rename
	// the user's application.
	if got[1].body["application_name"] != "factor-voice" {
		t.Errorf("application_name = %q, want the name it already had", got[1].body["application_name"])
	}
	for _, call := range got {
		if call.auth != "Bearer telnyx-secret" {
			t.Errorf("%s %s went out with auth %q", call.method, call.path, call.auth)
		}
	}

	// A webhook that is already right is left alone: every gateway restart
	// would otherwise write to the carrier for nothing.
	mu.Lock()
	seen, current = nil, wanted
	mu.Unlock()
	runShellFunc(t, carrier.URL, fmt.Sprintf("mod.point_telnyx_webhook(%q)", wanted))
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].method != http.MethodGet {
		t.Errorf("an unchanged webhook was rewritten: %+v", seen)
	}
}

// Patter attaches the number to Factor on Twilio and not on Telnyx, so the
// shell does it — a number bound to no application rings nowhere. The carrier
// here answers the way Telnyx does: a number's settings live under its id, and
// asking for them by the number itself is a 404.
func TestScriptBindsTheTelnyxNumberToTheApplication(t *testing.T) {
	const id = "1293384261075731499"
	for _, tc := range []struct {
		name, listed, connection string
		attaches                 bool
		logged                   string
	}{
		{"assigned to nothing", "+15550002222", "", true, "number attached"},
		{"assigned to another application", "+15550002222", "999", true, "number attached"},
		{"already ours", "+15550002222", "285123", false, ""},
		{"not on this account", "+155500022229", "", false, "not on this telnyx account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []carrierCall
			carrier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := map[string]string{}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				seen = append(seen, carrierCall{r.Method, r.URL.EscapedPath(), body, r.Header.Get("Authorization")})
				mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v2/phone_numbers" &&
					r.URL.Query().Get("filter[phone_number]") == "+15550002222":
					_, _ = fmt.Fprintf(w, `{"data":[{"id":%q,"phone_number":%q,"connection_id":%q}]}`,
						id, tc.listed, tc.connection)
				case r.URL.Path == "/v2/phone_numbers/"+id+"/voice":
					_, _ = w.Write([]byte(`{"data":{}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer carrier.Close()

			out := runShellFunc(t, carrier.URL, "mod.bind_telnyx_number()")

			mu.Lock()
			defer mu.Unlock()
			if !strings.Contains(out, tc.logged) {
				t.Errorf("the log does not say %q:\n%s", tc.logged, out)
			}
			want := 1
			if tc.attaches {
				want = 2
			}
			if len(seen) != want {
				t.Fatalf("the carrier saw %d requests, want %d: %+v", len(seen), want, seen)
			}
			if !tc.attaches {
				return
			}
			if seen[1].method != http.MethodPatch || seen[1].path != "/v2/phone_numbers/"+id+"/voice" {
				t.Errorf("bind = %s %s", seen[1].method, seen[1].path)
			}
			if seen[1].body["connection_id"] != "285123" {
				t.Errorf("connection_id = %q", seen[1].body["connection_id"])
			}
		})
	}
}

// The hangup is what enforces the call-length cap and turns away callers who
// are not on the allowlist, so it has to reach the right carrier.
func TestScriptHangsUpAtTelnyx(t *testing.T) {
	var mu sync.Mutex
	var seen []carrierCall
	carrier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, carrierCall{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization")})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	defer carrier.Close()

	runShellFunc(t, carrier.URL, `mod.carrier_hangup("v3:call-control-id")`)

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("the carrier saw %d requests, want 1: %+v", len(seen), seen)
	}
	if seen[0].method != http.MethodPost || seen[0].path != "/v2/calls/v3%3Acall-control-id/actions/hangup" {
		t.Errorf("hangup = %s %s", seen[0].method, seen[0].path)
	}
}

// With two machines on one number, the one that only places calls must leave
// the number where it is, and still hear back from the carrier about its own.
func TestAMachineThatOnlyPlacesCallsLeavesTheNumberAlone(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	carrier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"application_name":"factor-desk","webhook_event_url":""}}`))
	}))
	defer carrier.Close()
	out := runShellFunc(t, carrier.URL, `
import asyncio, types
mod.ANSWER_CALLS = False
async def ready():
    return "desk.example"
asyncio.run(mod.register_telnyx_webhook(types.SimpleNamespace(tunnel_ready=ready())))

class TwilioAdapter:
    async def configure_number(self, number, webhook_url):
        print("twilio was told")
sys.modules["getpatter.providers.twilio_adapter"] = types.SimpleNamespace(TwilioAdapter=TwilioAdapter)
sys.modules.setdefault("getpatter", types.ModuleType("getpatter"))
sys.modules.setdefault("getpatter.providers", types.ModuleType("getpatter.providers"))
mod.leave_twilio_number_alone()
asyncio.run(TwilioAdapter().configure_number("+15550002222", "https://desk.example"))
`)
	const app = "/v2/call_control_applications/285123"
	if want := []string{"GET " + app, "PATCH " + app}; !slices.Equal(seen, want) {
		t.Errorf("the carrier saw %v, want only the application's webhook: %v", seen, want)
	}
	if strings.Contains(out, "twilio was told") {
		t.Error("twilio's number was pointed at this machine")
	}
	for _, c := range []struct {
		section string
		want    bool
	}{{`{}`, true}, {`{"answer_calls": false}`, false}} {
		var cfg Config
		if err := json.Unmarshal([]byte(c.section), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := renderShellConfig(cfg, 1, "").AnswerCalls; got != c.want {
			t.Errorf("%s gives answer_calls %v", c.section, got)
		}
	}
}
