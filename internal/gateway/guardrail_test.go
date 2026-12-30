package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
)

// Any turn can write to config.json, so an edit there that takes down a
// guardrail is held and the user is told, until they have agreed to it.
func TestRunHoldsAnEditThatTakesDownAGuardrail(t *testing.T) {
	fastSettle(t)
	prevPoll := configPoll
	configPoll = 20 * time.Millisecond
	t.Cleanup(func() { configPoll = prevPoll })

	told := make(chan string, 8)
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			time.Sleep(50 * time.Millisecond)
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			body, _ := io.ReadAll(r.Body)
			told <- string(body)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(tg.Close)

	cfg, path := gatewayConfig(t)
	cfg.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(fmt.Sprintf(`{"token":"test-token","api_base":%q,"allow_from":["1"]}`, tg.URL)),
	}
	write := func() {
		t.Helper()
		if err := os.WriteFile(path, mustJSON(t, cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := os.WriteFile(filepath.Join(config.Home(), "last-channel.json"),
		[]byte(`{"channel":"telegram","chat_id":"42"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var relaunched atomic.Bool
	prev := relaunch
	relaunch = func() error { relaunched.Store(true); return nil }
	t.Cleanup(func() { relaunch = prev })

	running, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()
	if waitForHealth(t, fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port))), 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}

	cfg.Tools.EnableDenyPatterns = false
	write()
	select {
	case message := <-told:
		if !strings.Contains(message, "tools.enable_deny_patterns") || !strings.Contains(message, "not applied") {
			t.Errorf("the user was told %q", message)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the user was not told of the edit")
	}
	select {
	case err := <-errCh:
		t.Fatalf("the edit was applied (%v)", err)
	case <-time.After(300 * time.Millisecond):
	}

	next, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	config.Approve(config.Loosened(running, next))
	write()
	select {
	case err := <-errCh:
		if err != nil || !relaunched.Load() {
			t.Errorf("Run returned %v, relaunched %v", err, relaunched.Load())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the edit the user agreed to was never applied")
	}
}
