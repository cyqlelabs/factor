// Package gateway runs Factor as a daemon: channels, cron, heartbeat,
// background jobs, and a local health endpoint.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/app"
	"github.com/cyqlelabs/factor/internal/bands"
	"github.com/cyqlelabs/factor/internal/browser"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/channel"
	_ "github.com/cyqlelabs/factor/internal/channel/phone"    // register connector
	_ "github.com/cyqlelabs/factor/internal/channel/telegram" // register connector
	_ "github.com/cyqlelabs/factor/internal/channel/voice"    // register connector
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/heartbeat"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/proxy"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/upgrade"
	"github.com/cyqlelabs/factor/internal/version"
)

func pidPath() string { return filepath.Join(config.Home(), "factor.pid") }

// ReadPidFile reports the daemon pid and whether that process is alive.
func ReadPidFile() (int, bool) {
	data, err := os.ReadFile(pidPath())
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, pidAlive(pid)
}

func writePidFile() error {
	if pid, alive := ReadPidFile(); alive {
		return fmt.Errorf("gateway already running (pid %d)", pid)
	}
	if err := os.MkdirAll(config.Home(), 0o755); err != nil {
		return err
	}
	return os.WriteFile(pidPath(), []byte(strconv.Itoa(os.Getpid())), 0o600)
}

// A seam: a test must not exec away the process running it.
var relaunch = upgrade.Relaunch

// stopRequests carries a stop asked from inside this process — the tray's
// quit item — into serve's select, where it ends the daemon the way SIGTERM
// does. Buffered, so the click that delivers it never blocks on the loop.
var stopRequests = make(chan struct{}, 1)

// RequestStop asks the gateway running in this process to shut down cleanly.
func RequestStop() {
	select {
	case stopRequests <- struct{}{}:
	default: // one request is all it takes
	}
}

// Run starts the daemon and blocks until SIGINT/SIGTERM — or until an
// upgrade asks it to reload, in which case it shuts down cleanly and then
// execs the binary now on disk. The exec happens out here, after serve has
// closed the sidecars and dropped the pid file, so the new process inherits
// nothing the old one was still holding.
func Run(configPath string) error {
	reloading, err := serve(configPath)
	if err != nil || !reloading {
		return err
	}
	slog.Info("restarting into the newly installed factor")
	if err := relaunch(); err != nil {
		config.DropHandOver()
		return fmt.Errorf("restarting into the new factor: %w", err)
	}
	return nil
}

func handOver(cfg *config.Config) {
	if err := cfg.HandOver(); err != nil {
		slog.Warn("could not keep the running configuration; a reload applies the file as it is", "error", err)
	}
}

func serve(configPath string) (reloading bool, err error) {
	cfg, err := config.LoadHandedOver(configPath)
	if err != nil {
		return false, err
	}
	if err := writePidFile(); err != nil {
		return false, err
	}
	config.DropHandOver()
	config.SpendApprovals()
	defer func() { _ = os.Remove(pidPath()) }()
	defer func() {
		if !reloading {
			config.DropHandOver()
		}
	}()

	// The binary an earlier upgrade replaced is only removable once nothing is
	// executing it, which on Windows is not true until the gateway running it
	// has gone — this process is the proof it has.
	if exe, err := os.Executable(); err == nil {
		upgrade.SweepStaged(exe)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	a, err := app.New(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer a.Close()

	// Both ways of asking for a reload land here: the upgrade tool mid
	// conversation, and a SIGHUP from `factor upgrade` in a terminal.
	restart := make(chan restartRequest, 1)
	request := func(reason string, target upgrade.Target) {
		select {
		case restart <- restartRequest{reason: reason, target: target}:
		default: // one request is all it takes
		}
	}
	a.Restart.Set(request)
	// A SIGHUP asks from a terminal, with no conversation behind it.
	notifyReload(ctx, func(reason string) { request(reason, upgrade.Target{}) })
	// The config file is watched for as long as the daemon runs: a change —
	// hand-edited, or written by config_set from any session — reloads the
	// gateway through the same settle-and-exec path an upgrade takes. That is
	// what makes every parameter apply within seconds of saving, without
	// dropping the turn in flight or restarting the sidecars, whose live
	// engines the new process finds on their ports and adopts. An edit the
	// reload would not survive is refused up front, and the refusal reaches
	// the user rather than only the log: a live reload must not turn a typo
	// into an outage. Neither must it take down a guardrail the user has not
	// agreed to losing: any turn can write to that file.
	go config.Watch(ctx, cfg, configPoll, func(next *config.Config, sections []string) bool {
		notApplied := func(why string) bool {
			if ch, chat, ok := a.Loop.LastChannel(); ok {
				a.Bus.PublishOutbound(bus.OutboundMessage{Channel: ch, ChatID: chat, Content: "The config change was not applied — " +
					why + ". The previous configuration is still running."})
			}
			return false
		}
		if err := preflight(cfg, next); err != nil {
			slog.Warn("config changed on disk but cannot be applied; keeping the running one", "error", err)
			return notApplied(err.Error())
		}
		if held := config.Unapproved(config.Loosened(cfg, next)); len(held) > 0 {
			slog.Warn("config changed on disk in a way that takes down a guardrail; keeping the running one until the user agrees. "+
				"Stopping and starting the gateway applies the file as it is", "allows", config.Describe(held))
			handOver(cfg)
			return notApplied("it takes down a guardrail: " + config.Describe(held) +
				". If you want that, tell me to set it and say yes when I ask, or stop and start the gateway yourself. If it was not you, put the file back")
		}
		slog.Info("config changed on disk; reloading to apply it", "sections", sections)
		request(configReloadPrefix+strings.Join(sections, ", "), upgrade.Target{})
		return true
	})

	channels := channel.Build(cfg.Channels, a.Bus)
	if len(channels) == 0 {
		slog.Warn("no channels configured; the gateway is only reachable via cron/heartbeat",
			"known_connectors", channel.Registered())
	}
	// Optional connector capabilities, both daemon-only: a connector whose
	// conversations are synchronous (the phone) runs turns itself, and one
	// that brings its own tools contributes them here — so a CLI session never
	// sees a tool that has no connector behind it.
	for _, ch := range channels {
		channel.BindTurns(ch, a.Loop.ProcessDirectNotice, a.Loop.ProcessDirectSteering)
		if guarded, ok := ch.(channel.Guarded); ok {
			guarded.BindPathGuard(a.Guard)
		}
		if hearing, ok := ch.(channel.Hearing); ok {
			hearing.BindSound(a.Media)
		}
		if warming, ok := ch.(channel.Warming); ok {
			warming.BindWarmup(a.Warm)
		}
		if provider, ok := ch.(channel.Toolset); ok {
			a.Registry.Register(provider.Toolset()...)
		}
	}
	a.Registry.Register(a.Loop.MessageTool())
	began := time.Now()
	manager := channel.NewManager(a.Bus, channels)
	// Everything Factor says on its own initiative follows the user to the
	// chat they last used — which is only an address while that connector is
	// running and takes messages nobody asked for. Without this, a gateway
	// started with Telegram switched off keeps writing to it: the message is
	// dropped by the pump, and the agent, told the tool succeeded, says it
	// sent something it did not.
	a.Loop.SetReachable(manager.Serves)
	a.Loop.SetUnprompted(manager.TakesUnprompted)
	// ask_user follows the same rule one step further: a question raised by a
	// turn from a bus-riding chat is asked in that chat, and only a turn with
	// no such chat behind it falls back to the desktop dialog.
	a.Loop.SetConversational(manager.Conversational)
	// And a reply headed for a synthesized voice is composed in the language
	// that voice speaks — the one thing a heartbeat, with no user message to
	// match, cannot work out for itself.
	a.Loop.SetLanguage(manager.Language)
	// And a reply about to be composed is scoped to whoever can hear it now,
	// which is not always who could hear it when the work was asked for: a
	// background job or a scheduled task is answered into whatever room it
	// lands in, and only the connector knows what that room is.
	a.Loop.SetAudience(manager.Audience)
	// Before the first message can arrive, or what it starts is not written
	// down.
	a.KeepUnfinished()
	manager.Start(ctx)
	// The swarm connects here and nowhere else: one outbound socket to the
	// rendezvous, held by the process that lives long enough to answer the
	// tasks that arrive on it.
	if a.Swarm != nil {
		a.Swarm.OnNotice(swarm.NoticeTo(a.Bus, a.Loop.LastChannel))
		// What the other agents may ask this one for, told to them as they
		// connect: the voice voice_say speaks in, the chats message_user
		// writes to.
		a.Swarm.SetReach(func() swarm.Reach {
			return swarm.Reach{Voice: manager.Serves("voice"), Chats: a.Loop.WrittenChats()}
		})
		a.Registry.Register(a.Swarm.Tools()...)
		a.Swarm.Connect()
		a.Swarm.Start()
	}
	if a.Connections != nil {
		a.Registry.Register(a.Connections.Tool())
		a.Connections.Start()
	}
	// Only the process that lives long enough to see an adopted engine
	// through an upgrade restarts it on stale settings.
	memory.WatchSettings(a.Memory)

	// The tray's overview reads from here for as long as serve runs; the
	// deferred nil runs before a.Close, so a late ask never reaches a closed
	// engine.
	setStatusSource(func() []string {
		lines := statusLines(version.Version, time.Since(began),
			a.Memory.Enabled(), a.Memory.Healthy(), manager.Running(), manager.Failed(), a.Cost.OverviewLine())
		if a.Swarm != nil {
			lines = append(lines, "swarm: "+a.Swarm.Status())
		}
		if a.Connections != nil {
			lines = append(lines, "outside agents: "+a.Connections.Status())
		}
		return lines
	})
	defer setStatusSource(nil)

	// If the last process went down on purpose, say so: an upgrade asked over
	// Telegram is only finished once the new binary answers in that chat.
	announceRestart(a.Bus.PublishOutbound)

	// Let the chat show that a turn is running: every phase but the last is
	// still work in progress, and what the agent says on its way to an answer
	// is sent as it happens rather than held until the turn ends.
	a.Loop.OnActivity(func(act agent.Activity) {
		manager.SetTyping(act.SessionKey, act.Phase != agent.PhaseDone)
		if act.Phase == agent.PhaseNotice {
			manager.Interim(act.SessionKey, act.Detail)
		}
	})

	go a.Cron.Run(ctx)

	if cfg.Heartbeat.Enabled {
		hb := heartbeat.NewService(
			cfg.Agent.Workspace,
			time.Duration(cfg.Heartbeat.IntervalMinutes)*time.Minute,
			a.Loop.ProcessEphemeral,
			func(content string) bool {
				ch, chat, ok := a.Loop.LastChannel()
				if !ok {
					return false
				}
				return a.Bus.PublishOutbound(bus.OutboundMessage{Channel: ch, ChatID: chat, Content: content})
			},
		)
		// Detection is arithmetic over the traces this process already
		// writes, so the heartbeat now has something to notice besides what
		// the user wrote down — and still spends nothing when nothing moved.
		if dir := a.Traces(); dir != "" {
			hb = hb.WithBands(bands.New(dir).Check).
				WithVerdicts(filepath.Join(config.Home(), "heartbeat-verdicts.jsonl"))
		}
		go hb.Run(ctx)
	}

	if cfg.Upgrade.Check {
		every := time.Duration(cfg.Upgrade.CheckIntervalHours) * time.Hour
		go upgrade.Watch(ctx, every, version.Version,
			func(rel upgrade.Release) { announceRelease(rel, a.Loop.LastChannel, a.Bus.PublishOutbound) })
		if a.SmrtiUpgrade != nil {
			go a.SmrtiUpgrade.Watch(ctx, every,
				func(rel upgrade.SmrtiRelease) { announceEngine(rel, a.Loop.LastChannel, a.Bus.PublishOutbound) })
		}
	}

	healthSrv, err := startHealthServer(cfg, a, manager, func(reason string) { request(reason, upgrade.Target{}) })
	if err != nil {
		return false, err
	}
	defer func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		_ = healthSrv.Shutdown(shutdownCtx)
	}()

	go a.Loop.Run(ctx)
	a.PickUpUnfinished()

	slog.Info("factor gateway running",
		"version", version.Version,
		"channels", manager.Running(),
		"channels_failed", manager.Failed(),
		"health", fmt.Sprintf("http://%s:%d/health", cfg.Gateway.Host, cfg.Gateway.Port))

	// The daemon is where a gigabyte of engine is worth fetching unasked: it
	// stays up to finish, and it is what an upgraded install runs first. A
	// terminal session leaves that to the first page it is asked for.
	browser.ProvisionInBackground(ctx, cfg.Browser, config.Home())
	// The decision model is provisioned here for the same reason the browser
	// engine is: this process lives long enough to finish the download, and
	// a terminal one-shot does not.
	a.Decisions.Provision(ctx)
	// And the music player, for the machine upgraded into it: a first "play
	// something" should not be the moment the install starts. Unless installs
	// are off, where the first play says so instead of a warning every start.
	if cfg.Tools.AllowInstall {
		a.Media.ProvisionInBackground(ctx)
	}

	select {
	case <-ctx.Done():
	case <-stopRequests:
		cancel()
	case req := <-restart:
		slog.Info("restart requested", "reason", req.reason)
		settle(ctx, func() bool { return a.Loop.Idle() && a.Cron.Idle() },
			func() int { return a.Bus.PendingOutbound() + manager.InFlight() })
		// A stop that lands while the answer is still going out wins: the
		// user asked for this process to end, not to come back.
		reloading = ctx.Err() == nil
		if reloading {
			a.Loop.Reloading()
			noteRestart(req, a.Loop.LastChannel, manager.Serves)
			handOver(cfg)
		}
		cancel()
	}
	slog.Info("shutting down")
	// Before the channels go: a scheduled turn cut off here has an answer to
	// publish, and the pump that carries it stops with them.
	a.Cron.Wait(cronDrain)
	manager.Stop()
	a.Jobs.Wait()
	a.Loop.WaitBackground(30 * time.Second) // in-flight turns, memory stores, compaction
	return reloading, nil
}

// Restart pacing, as variables so a test does not sit through a real
// conversation.
var (
	settleTimeout = 60 * time.Second
	// How long the way out waits for a scheduled turn that is already
	// running. It has been cancelled by then, so this is the time it needs to
	// notice, not the time it needs to finish.
	cronDrain   = 10 * time.Second
	settlePoll  = 200 * time.Millisecond
	settleGrace = 2 * time.Second

	// configPoll is how often the config file is checked for changes — the
	// ceiling on how long a saved edit waits to take effect.
	configPoll = 3 * time.Second
)

// preflight rejects a config edit the reload would not survive, or would
// silently degrade under: a provider chain that cannot be built, a channel
// section its connector refuses, a health address nothing can listen on, a
// proxy that will not carry a request. Cheap static checks, and that one
// probe — a proxy nothing answers at fails every provider call, which is the
// outage the reload exists not to cause. What they cannot see (a wrong
// credential, a bad memory endpoint) fails exactly as it would after a hand
// restart.
func preflight(current, next *config.Config) error {
	if _, err := provider.BuildChain(next.Provider); err != nil {
		return fmt.Errorf("provider: %w", err)
	}
	if err := channel.Validate(next.Channels); err != nil {
		return err
	}
	if next.Proxy != current.Proxy && next.Proxy.Address != "" {
		if err := proxy.Check(next.Proxy.Address, next.Proxy.CA); err != nil {
			return fmt.Errorf("proxy: %w", err)
		}
	}
	nextAddr := net.JoinHostPort(next.Gateway.Host, strconv.Itoa(next.Gateway.Port))
	if nextAddr != net.JoinHostPort(current.Gateway.Host, strconv.Itoa(current.Gateway.Port)) {
		ln, err := net.Listen("tcp", nextAddr)
		if err != nil {
			return fmt.Errorf("gateway address %s: %w", nextAddr, err)
		}
		_ = ln.Close()
	}
	return nil
}

// settle waits for the conversation that asked for the restart to be
// answered: every turn ends, its reply drains off the outbound queue, and
// the connector gets a moment to hand that reply to the network. Reloading
// any earlier is a restart that eats its own explanation.
func settle(ctx context.Context, idle func() bool, pending func() int) {
	deadline := time.Now().Add(settleTimeout)
	for time.Now().Before(deadline) && (!idle() || pending() > 0) {
		if !pause(ctx, settlePoll) {
			return
		}
	}
	// The wait is bounded, so it can end with work still going: a connector
	// that has stopped answering must not hold a reload forever. Saying so is
	// the difference between a reply that was delivered and one that was
	// given up on, which is otherwise indistinguishable afterwards.
	if done, undelivered := idle(), pending(); !done || undelivered > 0 {
		slog.Warn("reloading with work still outstanding",
			"waited", settleTimeout, "turns_idle", done, "undelivered", undelivered)
	}
	pause(ctx, settleGrace) // the last send is still on the wire
}

// pause waits out d, or gives up the moment ctx ends.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// announceRelease tells the user a newer Factor exists, wherever they last
// spoke to this one. It is a log line and nothing more when no chat has
// happened yet: there is no one to tell, and the news keeps.
func announceRelease(rel upgrade.Release, last func() (string, string, bool), publish func(bus.OutboundMessage) bool) {
	slog.Info("a newer factor is available", "release", rel.Version, "running", version.Version)
	ch, chat, ok := last()
	if !ok {
		return
	}
	publish(bus.OutboundMessage{Channel: ch, ChatID: chat, Content: fmt.Sprintf(
		"factor %s is out — this one is %s. Ask me to upgrade, or run `factor upgrade`.\n%s",
		rel.Version, version.Version, rel.Notes)})
}

// announceEngine does the same for a newer smrti image. Installing it never
// takes Factor down — the engine is swapped in place while the graph is idle —
// but it is still the user's call, not the daemon's.
func announceEngine(rel upgrade.SmrtiRelease, last func() (string, string, bool), publish func(bus.OutboundMessage) bool) {
	slog.Info("a newer smrti is available", "published", rel.Version, "running", rel.Running, "mode", rel.Mode)
	ch, chat, ok := last()
	if !ok {
		return
	}
	publish(bus.OutboundMessage{Channel: ch, ChatID: chat, Content: fmt.Sprintf(
		"smrti %s is out — the memory engine here runs %s. Ask me to upgrade it, or run `factor upgrade`.",
		rel.Version, rel.RunningVersion())})
}

func startHealthServer(cfg *config.Config, a *app.App, manager *channel.Manager, reload func(string)) (*http.Server, error) {
	started := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		health := map[string]any{
			"version":        version.Version,
			"uptime_seconds": int(time.Since(started).Seconds()),
			"memory_healthy": a.Memory.Healthy(),
			// What a `factor upgrade` in a terminal waits for before it swaps
			// the engine's container: only this process knows what it has in
			// flight against the graph.
			"memory_idle": memory.IdleFunc(a.Memory, memory.UpgradeQuiet)(),
			// Running rather than configured: a connector that did not come
			// up is not an address, and saying it is here is how a message
			// gets reported as delivered and then dropped.
			"channels":        manager.Running(),
			"channels_failed": manager.Failed(),
		}
		// Only an agent that joined the swarm feature says anything about it.
		if a.Swarm != nil {
			health["swarm"] = a.Swarm.Status()
		}
		if a.Connections != nil {
			health["connections"] = a.Connections.Status()
		}
		_ = json.NewEncoder(w).Encode(health)
	})
	mux.Handle("POST /reload", reloadHandler(reload))
	addr := net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("health listener on %s: %w", addr, err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("health server failed", "error", err)
		}
	}()
	return srv, nil
}
