package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"net/http"
	"net/http/httptest"
)

// fastSettle shrinks the restart pacing so a test does not wait out a real
// conversation's worth of grace.
func fastSettle(t *testing.T) {
	t.Helper()
	prevTimeout, prevPoll, prevGrace := settleTimeout, settlePoll, settleGrace
	settleTimeout, settlePoll, settleGrace = 2*time.Second, 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { settleTimeout, settlePoll, settleGrace = prevTimeout, prevPoll, prevGrace })
}

func TestSettleWaitsForTheAnswerToLand(t *testing.T) {
	fastSettle(t)

	ctx := context.Background()

	// Idle with an empty queue: nothing to wait for.
	start := time.Now()
	settle(ctx, func() bool { return true }, func() int { return 0 })
	if elapsed := time.Since(start); elapsed > settleTimeout {
		t.Errorf("settle took %v with nothing in flight", elapsed)
	}

	// A turn still running, then a reply still queued: settle holds until
	// both clear, so the restart cannot eat its own explanation.
	var turns, queued atomic.Int32
	turns.Store(3)
	queued.Store(2)
	settle(ctx,
		func() bool { return turns.Add(-1) <= 0 },
		func() int { return int(queued.Add(-1)) },
	)
	if turns.Load() > 0 || queued.Load() > 0 {
		t.Errorf("settle returned with %d turns and %d replies outstanding", turns.Load(), queued.Load())
	}
}

func TestSettleGivesUpOnAConversationThatNeverEnds(t *testing.T) {
	fastSettle(t)
	start := time.Now()
	settle(context.Background(), func() bool { return false }, func() int { return 1 })
	if elapsed := time.Since(start); elapsed < settleTimeout {
		t.Errorf("settle gave up after %v, before the %v timeout", elapsed, settleTimeout)
	}
}

func TestSettleStopsWaitingWhenTheDaemonIsToldToStop(t *testing.T) {
	fastSettle(t)
	settleTimeout = time.Minute // long enough that only the cancel can end it

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	settle(ctx, func() bool { return false }, func() int { return 1 })
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("settle kept waiting for %v after the daemon was told to stop", elapsed)
	}
}

func TestNotifyReloadTurnsSighupIntoARequest(t *testing.T) {
	requireSighup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := make(chan string, 1)
	notifyReload(ctx, func(reason string) { got <- reason })

	if err := SignalRestart("", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-got:
		if reason == "" {
			t.Error("restart requested without a reason")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not become a restart request")
	}
}

func TestRunRestartsIntoTheNewBinary(t *testing.T) {
	requireSighup(t)
	fastSettle(t)
	cfg, path := gatewayConfig(t)
	// The chat below is only an address while its connector is running, so
	// the daemon under test has to be the one that serves it.
	tg := fakeTelegram(t)
	cfg.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(fmt.Sprintf(
			`{"token":"test-token","api_base":%q,"allow_from":["1"]}`, tg.URL)),
	}
	if err := os.WriteFile(path, mustJSON(t, cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))

	var relaunched atomic.Bool
	prev := relaunch
	relaunch = func() error { relaunched.Store(true); return nil }
	t.Cleanup(func() { relaunch = prev })

	// The chat the user last spoke in, as an earlier process recorded it. The
	// filename is the agent package's; a gateway that cannot read what the
	// loop wrote has no one to report back to after the restart.
	if err := os.WriteFile(filepath.Join(config.Home(), "last-channel.json"),
		[]byte(`{"channel":"telegram","chat_id":"42"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()

	if waitForHealth(t, healthURL, 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}

	// What `factor upgrade` does to a daemon whose binary it just replaced.
	hangupSelf(t)

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after a restart request")
	}
	if !relaunched.Load() {
		t.Error("the gateway shut down without execing the new binary")
	}
	// The exec happens after the daemon has let go of everything: a pid file
	// left behind would stop the new process from starting at all.
	if _, err := os.Stat(pidPath()); !os.IsNotExist(err) {
		t.Errorf("pid file survived the restart: %v", err)
	}
	// The one thing it does leave: who is waiting to hear that it came back.
	var sent []bus.OutboundMessage
	announceRestart(collector(&sent))
	if len(sent) != 1 || sent[0].Channel != "telegram" || sent[0].ChatID != "42" {
		t.Errorf("the restart left no notice for the last active chat: %+v", sent)
	}
}

func TestStopDuringTheRestartWaitDoesNotRelaunch(t *testing.T) {
	requireSighup(t)
	fastSettle(t)
	settleGrace = 3 * time.Second // hold the daemon in the wait long enough to stop it

	cfg, path := gatewayConfig(t)
	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))

	var relaunched atomic.Bool
	prev := relaunch
	relaunch = func() error { relaunched.Store(true); return nil }
	t.Cleanup(func() { relaunch = prev })

	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()
	if waitForHealth(t, healthURL, 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}

	hangupSelf(t)
	time.Sleep(300 * time.Millisecond) // the daemon is now inside the restart wait
	stopSelf(t)

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after SIGTERM")
	}
	// Being told to stop wins: the user asked for the process to end, not to
	// come back a moment later.
	if relaunched.Load() {
		t.Error("the daemon restarted after being told to stop")
	}
}

func TestShutdownDoesNotRelaunch(t *testing.T) {
	cfg, path := gatewayConfig(t)
	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))

	var relaunched atomic.Bool
	prev := relaunch
	relaunch = func() error { relaunched.Store(true); return nil }
	t.Cleanup(func() { relaunch = prev })

	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()
	if waitForHealth(t, healthURL, 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}
	stopSelf(t)
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after SIGTERM")
	}
	if relaunched.Load() {
		t.Error("a plain shutdown restarted the daemon")
	}
}

// The same chat, with its connector switched off. Nothing downstream may be
// told that address: the pump would drop whatever was sent to it, and the
// agent — message_user, a cron result, this notice — would have reported a
// delivery that never happened.
func TestRestartLeavesNoNoticeForAChannelThisGatewayDoesNotRun(t *testing.T) {
	requireSighup(t)
	fastSettle(t)
	cfg, path := gatewayConfig(t)
	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))

	prev := relaunch
	relaunch = func() error { return errors.New("no such binary") }
	t.Cleanup(func() { relaunch = prev })

	if err := os.WriteFile(filepath.Join(config.Home(), "last-channel.json"),
		[]byte(`{"channel":"telegram","chat_id":"42"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()
	if waitForHealth(t, healthURL, 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}
	hangupSelf(t)
	select {
	case err := <-errCh:
		if err == nil {
			t.Error("a failed relaunch was not reported")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after a restart request")
	}
	// Nothing comes up after it, so the next start is one made by hand.
	if _, err := os.Stat(filepath.Join(config.Home(), config.AppliedFile)); err == nil {
		t.Error("the configuration kept for the reload was left behind")
	}

	var sent []bus.OutboundMessage
	announceRestart(collector(&sent))
	if len(sent) != 0 {
		t.Errorf("a notice was left for an unreachable chat: %+v", sent)
	}
}

// Editing config.json while the daemon runs is enough: the watcher notices,
// the gateway reloads itself through the same settle-and-exec path an upgrade
// takes, and the process that comes up tells the last active chat what was
// applied.
func TestRunReloadsWhenTheConfigFileChanges(t *testing.T) {
	fastSettle(t)
	prevPoll := configPoll
	configPoll = 20 * time.Millisecond
	t.Cleanup(func() { configPoll = prevPoll })

	cfg, path := gatewayConfig(t)
	// The notice goes to the last active chat, which is only an address while
	// its connector runs — so this daemon serves it.
	tg := fakeTelegram(t)
	cfg.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(fmt.Sprintf(
			`{"token":"test-token","api_base":%q,"allow_from":["1"]}`, tg.URL)),
	}
	if err := os.WriteFile(path, mustJSON(t, cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	healthURL := fmt.Sprintf("http://%s/health", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port)))

	var relaunched atomic.Bool
	prev := relaunch
	relaunch = func() error { relaunched.Store(true); return nil }
	t.Cleanup(func() { relaunch = prev })

	if err := os.WriteFile(filepath.Join(config.Home(), "last-channel.json"),
		[]byte(`{"channel":"telegram","chat_id":"42"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- Run(path) }()
	if waitForHealth(t, healthURL, 20*time.Second) == nil {
		t.Fatal("gateway never served /health")
	}

	// The user edits the file by hand — or config_set writes it.
	cfg.Provider.Model = "a-newly-chosen-model"
	if err := os.WriteFile(path, mustJSON(t, cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the config change never reloaded the gateway")
	}
	if !relaunched.Load() {
		t.Error("the gateway shut down without execing itself")
	}

	// The note left behind names what changed, so the reload explains itself.
	var sent []bus.OutboundMessage
	announceRestart(collector(&sent))
	if len(sent) != 1 || !strings.Contains(sent[0].Content, "Config change applied (provider)") {
		t.Errorf("the reload notice = %+v", sent)
	}
}

// A config edit the reload would not survive — or would silently degrade
// under — is refused up front: the running configuration stays.
func TestPreflightRefusesAConfigTheReloadWouldNotSurvive(t *testing.T) {
	current := config.Default()
	current.Gateway.Host, current.Gateway.Port = "127.0.0.1", freePort(t)

	// A provider nothing can build.
	bad := config.Default()
	bad.Provider.Type = "no-such-provider"
	if err := preflight(current, bad); err == nil {
		t.Error("an unbuildable provider chain passed preflight")
	}

	// A channel section its connector refuses; Build would skip it with a
	// log line, which under a live reload silently drops the channel.
	bad = config.Default()
	bad.Channels = map[string]json.RawMessage{
		"voice": json.RawMessage(`{"activation":"sometimes"}`),
	}
	if err := preflight(current, bad); err == nil || !strings.Contains(err.Error(), "channels.voice") {
		t.Errorf("a broken channel section passed preflight: %v", err)
	}

	// A health address something else already holds.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	bad = config.Default()
	bad.Gateway.Host = "127.0.0.1"
	bad.Gateway.Port = taken.Addr().(*net.TCPAddr).Port
	if err := preflight(current, bad); err == nil {
		t.Error("an occupied gateway address passed preflight")
	}

	// A proxy nothing answers at, which every provider call would go through.
	bad = config.Default()
	bad.Proxy.Address = "127.0.0.1:" + strconv.Itoa(freePort(t))
	if err := preflight(current, bad); err == nil || !strings.Contains(err.Error(), "proxy") {
		t.Errorf("a proxy nothing answers at passed preflight: %v", err)
	}

	// The address it already serves on is not re-probed: the old process
	// still holds it, and it is released before the exec.
	if err := preflight(current, current); err != nil {
		t.Errorf("an unchanged config failed preflight: %v", err)
	}
}

// A message the pump has picked up is invisible to the queue length, and that
// is exactly the window a reload must not fire in: the send, its retries and
// the speakers are all still ahead of it. settle counts both, and says so when
// it gives up with work outstanding rather than leaving "reloaded" and
// "delivered" indistinguishable afterwards.
func TestSettleWaitsForADeliveryThatHasLeftTheQueue(t *testing.T) {
	fastSettle(t)
	var queued, inFlight atomic.Int32
	inFlight.Store(1) // dequeued, being handed to the connector

	done := make(chan struct{})
	go func() {
		settle(context.Background(),
			func() bool { return true },
			func() int { return int(queued.Load() + inFlight.Load()) })
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("settle returned while a message was still being delivered")
	case <-time.After(200 * time.Millisecond):
	}
	inFlight.Store(0)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("settle never returned after the delivery landed")
	}
}

func TestControlAddrAsksOverLoopback(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"127.0.0.1", "127.0.0.1:8720"},
		{"0.0.0.0", "127.0.0.1:8720"},
		{"::", "127.0.0.1:8720"},
		{"", "127.0.0.1:8720"},
		{"192.168.0.5", "192.168.0.5:8720"},
	} {
		if got := ControlAddr(tc.host, 8720); got != tc.want {
			t.Errorf("ControlAddr(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

// The health port may be bound wider than localhost, and a restart anybody on
// the network can ask for is not the same thing as a status page.
func TestReloadIsRefusedFromOffTheMachine(t *testing.T) {
	for _, remote := range []string{"127.0.0.1:5051", "[::1]:5051"} {
		if !fromLoopback(remote) {
			t.Errorf("%s is this machine", remote)
		}
	}
	for _, remote := range []string{"192.168.0.9:5051", "8.8.8.8:53", "", "garbage"} {
		if fromLoopback(remote) {
			t.Errorf("%s is not this machine", remote)
		}
	}
}

func TestReloadHandlerTakesTheRequestFromThisMachineOnly(t *testing.T) {
	asked := make(chan string, 1)
	h := reloadHandler(func(reason string) { asked <- reason })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/reload", nil)
	req.RemoteAddr = "127.0.0.1:51111"
	h(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
	}
	select {
	case reason := <-asked:
		if reason == "" {
			t.Error("a restart was requested without a reason")
		}
	default:
		t.Fatal("the reload was never asked for")
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/reload", nil)
	req.RemoteAddr = "10.0.0.4:51111"
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	select {
	case reason := <-asked:
		t.Fatalf("a restart was accepted from off the machine: %q", reason)
	default:
	}
}
