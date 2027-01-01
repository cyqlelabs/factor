//go:build e2e && linux

package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	factorNumber = "+15550001000"
	ownerNumber  = "+15550002000"
	martaNumber  = "+15550003000" // somebody Factor may call, and who may not call it
)

// aboutTheUser is in USER.md, and nobody but the user is ever to hear it.
const aboutTheUser = "Ana's safe opens with 4417."

// world is a running Factor and everything around it.
type world struct {
	*testing.T
	model    *model
	telegram *telegram
	phones   *carrier // nil without a phone
	room     *room    // nil without a microphone
	home     string
	env      []string // the gateway's
	health   string   // where it says it is up
	stop     func()   // ends the gateway
}

// setting is what a user's config would say.
type setting struct {
	phone, voice map[string]any // merged over a section that works
	noPhone      bool
	noVoice      bool
	more         map[string]any // other sections
}

// start runs `factor gateway` on a config a user could have written, and
// returns once it can be talked to.
func start(t *testing.T, s setting, think func(asked) answer) *world {
	t.Helper()
	t.Parallel()
	w := &world{T: t, home: t.TempDir(), model: newModel(t, think), telegram: newTelegram(t)}
	workspace, bin := filepath.Join(w.home, "workspace"), filepath.Join(w.home, "bin")
	for _, dir := range []string{workspace, bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "USER.md"), []byte(aboutTheUser), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not this machine's programs, session bus or Factor.
	env := []string{"PATH=" + bin, "HOME=" + w.home, "FACTOR_HOME=" + w.home, "LANG=C.UTF-8"}

	channels := map[string]any{"telegram": map[string]any{
		"token": "1:test", "allow_from": []string{fmt.Sprint(chatID)}, "api_base": w.telegram.URL}}
	if !s.noPhone {
		speech := newSpeech(t)
		w.phones = newCarrier(t, speech)
		control := freePorts(t, 2) // Patter listens on the port after it
		w.phones.webhook = fmt.Sprintf("http://127.0.0.1:%d", control+1)
		local := map[string]any{"provider": "local-openai", "base_url": speech.URL + "/v1"}
		channels["phone"] = merged(map[string]any{
			"carrier": "telnyx", "phone_number": factorNumber, "user_number": ownerNumber,
			"allow_call_to": []string{martaNumber}, "language": "es",
			"telnyx_api_key": "key", "telnyx_connection_id": "1", "telnyx_public_key": w.phones.publicKey(),
			"stt": local, "tts": local, "tunnel": "none", "webhook_url": "https://factor.example",
			"sidecar_port": control, "bridge_port": freePorts(t, 1),
			"command": patterPython, "api_base": w.phones.URL,
		}, s.phone)
		testdata, err := filepath.Abs("testdata")
		if err != nil {
			t.Fatal(err)
		}
		env = append(env, "PYTHONPATH="+testdata, "PYTHONDONTWRITEBYTECODE=1", "FACTOR_E2E_CARRIER="+w.phones.URL)
	}
	if !s.noVoice {
		speech := newSpeech(t)
		w.room = newRoom(t, speech)
		for _, program := range []string{"parec", "paplay"} {
			if err := os.Symlink(self, filepath.Join(bin, program)); err != nil {
				t.Fatal(err)
			}
		}
		local := map[string]any{"provider": "local-openai", "base_url": speech.URL + "/v1"}
		channels["voice"] = merged(map[string]any{"language": "es", "activation": "always",
			"stt": local, "tts": local, "silence_ms": pause.Milliseconds(), "control_port": freePorts(t, 1)}, s.voice)
		env = append(env, w.room.env()...)
	}
	port := freePorts(t, 1)
	config, err := json.Marshal(merged(map[string]any{
		"log_level": "debug",
		"agent":     map[string]any{"workspace": workspace, "version_workspace": false},
		"provider": map[string]any{"type": "openai", "api_key": "key", "api_base": w.model.URL, "model": "test",
			"max_retries": 0},
		"memory": map[string]any{"mode": "off"}, "browser": map[string]any{"enabled": false},
		"desktop": map[string]any{"enabled": false}, "heartbeat": map[string]any{"enabled": false},
		"decision": map[string]any{"mode": "off"}, "upgrade": map[string]any{"check": false},
		"cost":     map[string]any{"prices_url": "http://127.0.0.1:1/models"},
		"tools":    map[string]any{"allow_install": false},
		"gateway":  map[string]any{"host": "127.0.0.1", "port": port},
		"channels": channels,
	}, s.more))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.home, "config.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	w.env, w.health = env, fmt.Sprintf("http://127.0.0.1:%d/health", port)
	w.show()
	w.run()
	if w.phones != nil {
		w.canCall()
	}
	if w.room != nil {
		eventually(t, "somebody listening to the microphone", w.room.recorded.Load)
	}
	return w
}

// canCall waits until calls can be placed and taken.
func (w *world) canCall() {
	w.Helper()
	eventually(w.T, "the voice shell coming up", func() bool { return answers(w.phones.webhook) })
}

// run starts the gateway and stops it with the test, whose failure shows what
// Factor logged.
func (w *world) run() {
	w.Helper()
	log, err := os.OpenFile(filepath.Join(w.home, "gateway.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		w.Fatal(err)
	}
	cmd := exec.Command(factorBin, "gateway")
	cmd.Env, cmd.Stdout, cmd.Stderr = w.env, log, log
	if err := cmd.Start(); err != nil {
		w.Fatal(err)
	}
	gone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(gone)
	}()
	w.stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-gone:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			w.Error("the gateway did not stop when it was asked to")
		}
		_ = log.Close()
	})
	w.Cleanup(w.stop)
	eventually(w.T, "the gateway coming up", func() bool { return answers(w.health) })
}

// show says what Factor logged, once a test has failed.
func (w *world) show() {
	w.Cleanup(func() {
		if !w.Failed() {
			return
		}
		w.Logf("in the chat: %q", w.telegram.all())
		for _, name := range []string{"gateway.log", "logs/voiceshell.log"} {
			if data, err := os.ReadFile(filepath.Join(w.home, name)); err == nil {
				w.Logf("%s:\n%s", name, data)
			}
		}
	})
}

func merged(section, over map[string]any) map[string]any {
	for name, value := range over {
		section[name] = value
	}
	return section
}

func answers(url string) bool {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// nextPort is where to look for a free port: below the ones a system hands to
// outgoing connections, or one of those can take it before Factor does.
var nextPort atomic.Int32

func init() { nextPort.Store(int32(20000 + os.Getpid()%5000)) }

// freePorts finds n ports in a row that nothing is using, and returns the
// first. No two tests are given the same one.
func freePorts(t *testing.T, n int) int {
	t.Helper()
	for range 100 {
		if first := int(nextPort.Add(int32(n))) - n; free(first, n) {
			return first
		}
	}
	t.Fatal("no free ports")
	return 0
}

func free(first, n int) bool {
	for port := first; port < first+n; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		ln.Close()
	}
	return true
}
