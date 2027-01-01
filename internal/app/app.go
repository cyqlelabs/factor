// Package app is the composition root: it wires config, provider chain,
// smrti memory, tools, skills, sessions, and the agent loop into one unit
// shared by the CLI and the gateway daemon.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/agent"
	"github.com/cyqlelabs/factor/internal/browser"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections"
	"github.com/cyqlelabs/factor/internal/cost"
	"github.com/cyqlelabs/factor/internal/cron"
	"github.com/cyqlelabs/factor/internal/decision"
	"github.com/cyqlelabs/factor/internal/decision/local"
	"github.com/cyqlelabs/factor/internal/desktop"
	"github.com/cyqlelabs/factor/internal/jobs"
	"github.com/cyqlelabs/factor/internal/mcp"
	"github.com/cyqlelabs/factor/internal/media"
	"github.com/cyqlelabs/factor/internal/memory"
	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/cyqlelabs/factor/internal/session"
	"github.com/cyqlelabs/factor/internal/skills"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/tools"
	"github.com/cyqlelabs/factor/internal/trace"
	"github.com/cyqlelabs/factor/internal/upgrade"
	"github.com/cyqlelabs/factor/internal/vcs"
	"github.com/cyqlelabs/factor/internal/version"
)

type App struct {
	Cfg   *config.Config
	Bus   *bus.MessageBus
	Chain *provider.Chain
	// Cost prices every provider call the loop makes and holds the budget
	// caps; the CLI bar and the tray overview read their numbers from it.
	Cost     *cost.Meter
	Memory   memory.Engine
	Ambient  *memory.Ambient
	Registry *tools.Registry
	// Guard is the path rule every file-touching tool obeys; the gateway
	// hands it to connectors that read or write files themselves.
	Guard    *tools.PathGuard
	Sessions *session.Store
	Skills   *skills.Loader
	// Ask carries the agent's questions to the user: into the chat whose
	// turn is asking, with a desktop dialog as the fallback for turns no
	// chat is behind; `factor chat` points it at the terminal instead.
	Ask  *tools.AskTool
	Loop *agent.Loop
	Jobs *jobs.Engine
	Cron *cron.Service
	MCP  *mcp.Manager
	// Media is the player the media tool drives; a listening connector is
	// bound to it so the microphone knows what Factor is playing.
	Media *media.Player
	// Restart is how the upgrade tool reloads this process into the release
	// it just installed. Only a daemon fills it in.
	Restart *upgrade.Restarter
	// SmrtiUpgrade keeps the memory engine current, and is nil when memory is
	// off — there is then no engine to keep current.
	SmrtiUpgrade *upgrade.Smrti

	// Tracer keeps the local record of what each turn did; the control bands
	// read it. Nil when tracing is off.
	Tracer *trace.Recorder

	// Swarm is this agent's membership in a swarm of Factor agents. It is nil
	// with swarm.enabled off, and only the gateway connects it.
	Swarm *swarm.Service
	// Connections is the door agents made by others come in by. It is nil when
	// connections.enabled is off.
	Connections *connections.Service

	// Decisions is the typed-decision model Factor runs itself, and is nil
	// on every other backend — a hosted endpoint and a server somebody else
	// runs are not this process's to supervise.
	Decisions *local.Backend

	closeBrowser func()

	// light is the chain the filler and field text run on, kept so Warm can
	// reach it; nil when there is none.
	light *provider.Chain

	// Background work this App owns, on a context of its own so Close can
	// end it without depending on whoever passed the parent in. The price
	// refresh writes into ~/.factor, so a Close that did not wait would let
	// a process that believes it has shut down touch the disk afterwards.
	bgCancel context.CancelFunc
	bg       sync.WaitGroup
}

// Traces is where the turn records live, or "" when tracing is off.
func (a *App) Traces() string { return a.Tracer.Dir() }

// Warm opens the connections a turn is about to need — the conversation's
// model and the light one its filler runs on — so a connector that knows a
// turn is coming (channel.Warming) can have the handshakes done before the
// request is. It returns once both have answered or ctx has ended, and is
// harmless to call when the connections are already open.
func (a *App) Warm(ctx context.Context) {
	var wg sync.WaitGroup
	for _, chain := range []*provider.Chain{a.Chain, a.light} {
		if chain == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			chain.Warm(ctx)
		}()
	}
	wg.Wait()
}

// New assembles a fully wired Factor instance. The memory sidecar starts in
// the background; health flips asynchronously.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	// The one place both the daemon and a chat session pass through, so the
	// log level is settled here before anything below it logs a line.
	cfg.ApplyLogLevel()

	// Same reason, for the screen: a gateway started at login is handed no
	// DISPLAY, and everything that reaches the desktop below reads it from
	// the environment.
	if adopted := desktop.AdoptDisplay(desktop.DefaultEnv(), os.Setenv); adopted != "" {
		slog.Info("adopted the machine's screen", "display", adopted)
	}
	// A screen handed over by a launcher can be one nobody looks at.
	if moved := desktop.AdoptConsole(desktop.DefaultEnv(), os.Setenv); moved != "" {
		slog.Warn("moved off a virtual screen onto the console; whatever started this process set the wrong DISPLAY",
			"display", moved)
	}

	ws := cfg.Agent.Workspace
	if err := config.EnsureWorkspace(ws); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}

	sessions, err := session.NewStore(filepath.Join(ws, "sessions"))
	if err != nil {
		return nil, fmt.Errorf("sessions: %w", err)
	}

	chain, err := provider.BuildChain(cfg.Provider)
	if err != nil {
		return nil, fmt.Errorf("provider: %w", err)
	}

	// Everything the loop asks a provider goes through the meter, so
	// compaction and wrap-up calls are billed alongside the ones the user
	// can see, and a cap stops the turn before the next call is paid for.
	utilityChain, err := provider.BuildUtilityChain(cfg.Provider)
	if err != nil {
		return nil, fmt.Errorf("provider: %w", err)
	}

	lightChain, err := provider.BuildLightChain(cfg.Provider)
	if err != nil {
		return nil, fmt.Errorf("provider: %w", err)
	}

	// The catalog prices whatever answered, so it has to know the utility and
	// filler models too — an unpriced summary is reported in tokens rather
	// than money, which is the one thing worse than pricing it wrong.
	priced := append(cfg.Provider.Candidates(), cfg.Provider.UtilityCandidates()...)
	priced = append(priced, cfg.Provider.LightCandidates()...)
	catalog := cost.NewCatalog(cfg.Cost, priced, filepath.Join(config.Home(), "pricing.json"))
	ledger := cost.NewLedger(filepath.Join(config.Home(), "usage.json"))
	meter := cost.NewMeter(chain, catalog, ledger, cfg.Cost)

	// The housekeeping chain shares the ledger and the caps: routing a
	// summary to a cheaper model makes it cheaper, not free, and it is still
	// billed to the session that caused it.
	var utilityMeter agent.ChatProvider
	utilityCost := cost.NewMeter(utilityChain, catalog, ledger, cfg.Cost)
	if utilityChain != nil {
		utilityMeter = utilityCost
	}
	// The filler is metered on the same terms. It is pennies a turn by
	// design, and the way to find out it stopped being pennies is to have
	// been counting.
	var lightMeter agent.ChatProvider
	lightCost := cost.NewMeter(lightChain, catalog, ledger, cfg.Cost)
	if lightChain != nil {
		lightMeter = lightCost
	}

	// The trace is written next to everything else Factor keeps, and reads
	// tool arguments through the same secret filter tool results pass.
	tracer := trace.NewRecorder(filepath.Join(config.Home(), "traces"), trace.Config{
		Enabled:    cfg.Trace.Enabled,
		RecordArgs: cfg.Trace.RecordArgs,
		KeepDays:   cfg.Trace.KeepDays,
	}, cfg.FilterSecrets)
	// Money reaches the trace through the meter, which is the only place that
	// sees both the model that actually answered and the price it was billed
	// at. Both chains report, so a summary routed elsewhere still shows up.
	charge := func(sessionKey, model string, t cost.Totals, cacheWrite int) {
		tracer.Charge(sessionKey, trace.ModelCall{
			Model: model, Input: t.Input, Cached: t.Cached,
			Written: cacheWrite, Output: t.Output, USD: t.USD,
		})
	}
	meter.OnCharge(charge)
	utilityCost.OnCharge(charge)
	lightCost.OnCharge(charge)
	// Work another agent asks for is billed to that agent's daily cap here,
	// on top of the session and global caps: a worker's credits are its
	// owner's money.
	var door *connections.Service
	if cfg.Swarm.Enabled || cfg.Connections.Enabled {
		limit := func(agent string) float64 {
			if door != nil {
				if usd, ok := door.DailyUSD(agent); ok {
					return usd
				}
			}
			return cfg.Swarm.MemberDailyUSD
		}
		for _, m := range []*cost.Meter{meter, utilityCost, lightCost} {
			m.CapMembers(limit, swarm.MemberOf)
		}
	}
	// A failover is invisible in aggregate today: the chain logs a line and
	// nothing counts it, so "it got slower last week" has no answer.
	failover := func(ctx context.Context, name, reason string) {
		tracer.Event(tools.ToolContextFrom(ctx).SessionKey, trace.EventFailover, name+": "+reason)
		agent.NoteFailover(ctx)
	}
	chain.OnFailover(failover)
	if utilityChain != nil {
		utilityChain.OnFailover(failover)
	}
	if lightChain != nil {
		lightChain.OnFailover(failover)
	}

	// The typed-decision model. It runs on this machine, so there is nothing
	// to configure and nothing to authenticate: what the loop and the
	// browser executor ask it — which control to click, whether a reply is
	// backed by its tools — is answered in one forward pass of a small
	// encoder, and every verdict lands on the trace. It is started below,
	// once there is a context outliving this function.
	var decider *decision.Decider
	var decisionModel *local.Backend
	if cfg.Decision.On() {
		decisionModel = local.New(local.Config{
			Engine:      cfg.Decision.Engine,
			Port:        cfg.Decision.Port,
			Device:      cfg.Decision.Device,
			Command:     cfg.Decision.Command,
			AutoInstall: cfg.Decision.AutoInstall,
			// The student is served by smrti, found the way the memory
			// engine's supervisor finds it.
			Student: func(ctx context.Context) (string, error) {
				path, ok := memory.FindSmrti(cfg.Memory.Command, config.Home())
				if !ok {
					return "", fmt.Errorf("smrti is not installed yet; the student decision model runs once it is")
				}
				if runnable, detail := memory.Runnable(ctx, path); !runnable {
					return "", fmt.Errorf("the installed smrti cannot run on this machine: %s", detail)
				}
				return path, nil
			},
		}, config.Home())
		// A decision is nearly a pure function of its inputs, and the
		// repeats are the expensive kind: a page an action did not change,
		// a retried call, a re-verified reply. The memo answers those
		// without a round trip.
		backend := decision.Cached(decisionModel, cfg.Decision.CacheEntries)
		decider = decision.New(backend, decision.Options{
			Mode:          cfg.Decision.Mode,
			Timeout:       time.Duration(cfg.Decision.TimeoutMS) * time.Millisecond,
			MinConfidence: cfg.Decision.MinConfidence,
			Thresholds:    cfg.Decision.Thresholds,
		}).OnOutcome(func(ctx context.Context, o decision.Outcome) {
			// The trace is the whole record: there is no money to count for
			// a model that runs here, and in shadow mode these lines are
			// the calibration data.
			tracer.Decision(tools.ToolContextFrom(ctx).SessionKey, trace.Decision{
				Kind: o.Kind, Choice: o.Choice, Result: o.Result,
				Reason: o.Reason, Model: o.Model, Duration: o.Latency.Seconds(),
			})
		})
		slog.Info("typed decisions on", "mode", cfg.Decision.Mode, "model", decider.Backend())
	}

	extract := memory.DeriveExtract(cfg.Memory, cfg.Provider)
	if decisionModel != nil {
		// One copy of the decision model on this machine: smrti asks
		// Factor's server rather than loading its own.
		extract.DecisionURL = decisionModel.BaseURL()
		extract.DecisionTimeout = time.Duration(cfg.Decision.TimeoutMS) * time.Millisecond
	}
	extract.DecisionsOff = !cfg.Decision.On()
	engine, err := memory.NewEngine(ctx, cfg.Memory, extract, filepath.Join(config.Home(), "logs"))
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	spaces, err := memory.NewSpacePolicy(cfg.Memory.SpaceStrategy, cfg.Memory.Space, cfg.Memory.SystemSpace,
		cfg.Memory.SharedSpace)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	if spaces, err = spaces.WithGuest(cfg.Memory.GuestSpace); err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	ambient := memory.NewAmbient(engine,
		cfg.Memory.RecallTopK, cfg.Memory.RecallMinConfidence,
		cfg.Memory.QueryContextMsgs, cfg.Memory.QueryMaxChars, cfg.Memory.InjectMaxChars,
		cfg.Memory.IgnorePatterns, spaces)
	ambient.RecallTimeout = time.Duration(cfg.Memory.RecallTimeoutSecs) * time.Second

	registry := tools.NewRegistry(cfg.Tools.IsToolEnabled, cfg.FilterSecrets)
	guard := tools.NewPathGuard(ws, cfg.Tools.RestrictToWorkspace, cfg.Tools.AllowReadOutsideWorkspace, cfg.Tools.AllowPaths)
	registry.Register(tools.NewFSTools(guard)...)
	execTool, err := tools.NewExecTool(guard,
		time.Duration(cfg.Tools.ExecTimeoutSecs)*time.Second, cfg.Tools.EnableDenyPatterns, cfg.Tools.CustomDenyPatterns)
	if err != nil {
		return nil, fmt.Errorf("exec tool: %w", err)
	}
	registry.Register(execTool)
	registry.Register(tools.NewWebTools()...)
	registry.Register(memory.NewTools(engine, spaces)...)
	skillsRoot := filepath.Join(ws, "skills")
	skillLoader := skills.NewLoader(skillsRoot, filepath.Join(config.Home(), "skills"))
	skillReg := skills.NewRegistry(cfg.Tools.SkillRegistryURL)
	// The workspace is the half of Factor's context the user owns and git
	// never saw: the persona, the instructions, and the skills — including
	// the ones induction writes without being asked.
	repo := vcs.Open(ws, cfg.Agent.VersionWorkspace)
	skillCommit := repo.Committer("skill")
	registry.Register(&skills.InstallTool{Root: skillsRoot, Registry: skillReg,
		ChangeHook: skills.ChangeHook{OnChange: skillCommit}})
	registry.Register(&skills.WriteTool{Root: skillsRoot,
		ChangeHook: skills.ChangeHook{OnChange: skillCommit}})
	registry.Register(&skills.RemoveTool{Root: skillsRoot,
		ChangeHook: skills.ChangeHook{OnChange: skillCommit}})
	registry.Register(&skills.FindTool{Registry: skillReg, Installed: skillLoader})
	registry.Register(tools.NewConfigTools(cfg, execTool.Commands().Agreements())...)
	registry.Register(cost.NewTool(meter)...)
	if cfg.Tools.AllowInstall {
		registry.Register(tools.NewPkgInstallTool())
	}
	// A question needs somewhere to land: the chat whose turn is asking when
	// there is one (wired below, once the loop exists), the machine's screen
	// otherwise; a chat session swaps in its terminal instead (App.Ask).
	askEnv := tools.DefaultAskEnv()
	// The screen is re-checked at the moment the question is asked, not at
	// startup: the display adopted then dies with the session it belonged to,
	// and a dialog spawned at a dead one exits with the code that means the
	// user said no.
	askEnv.Display = desktop.ScreenReady
	dialogAsker := tools.NewDialogAsker(askEnv)
	askTool := tools.NewAskTool(dialogAsker)
	registry.Register(askTool)
	restarter := &upgrade.Restarter{}
	// The engine is upgraded in place, so what gates it is the graph being
	// idle rather than the process being about to exit.
	var smrtiUpgrade *upgrade.Smrti
	if cfg.Memory.Mode != "off" {
		smrtiUpgrade = upgrade.NewSmrti(cfg.Memory, memory.IdleFunc(engine, memory.UpgradeQuiet))
	}
	registry.Register(&upgrade.Tool{Current: version.Version, Restart: restarter, Smrti: smrtiUpgrade})

	// Desktop control: skipped on headless machines, where these tools would
	// be prompt weight that can only ever fail (desktop.enabled forces it).
	desktopEnv := desktop.DefaultEnv()
	desktopEnv.Accessibility = cfg.Desktop.AccessibilityOn()
	if cfg.Desktop.Register(desktop.HasDisplay(desktopEnv)) {
		shotDir := cfg.Desktop.ScreenshotDir
		if shotDir == "" {
			shotDir = filepath.Join(ws, "screenshots")
		}
		// desktop_run decides over the window's own list of controls — a
		// different list every time, like the browser's — which the student
		// has no head for, so it is Laya's alone.
		var deskOpts []desktop.Option
		if cfg.Decision.DesktopOn() && cfg.Decision.Active() && decisionModel.Engine() != local.EngineStudent {
			deskOpts = append(deskOpts, desktop.WithDecisions(decider, lightMeter))
		}
		registry.Register(desktop.NewTools(desktopEnv, guard, shotDir, deskOpts...)...)
	} else {
		slog.Info("desktop tools not registered: no graphical session (set desktop.enabled=true to force)")
	}

	closeBrowser := func() {}
	if cfg.Browser.Enabled {
		var browserTools []tools.Tool
		var browserSession *browser.Session
		browserSession, browserTools, closeBrowser = browser.NewSuite(cfg.Browser, ws, guard)
		registry.Register(browserTools...)
		// The bounded executor is mounted only where it can decide: an
		// active decider, and the light chain to write field text with (a
		// nil light chain leaves it able to click but not to type).
		// The browser's questions offer the page's controls, a different
		// list every time, which the student has no head for; its runs
		// would stop on the first refusal, so they are Laya's alone.
		if cfg.Decision.BrowserOn() && cfg.Decision.Active() && browser.Available() && decisionModel.Engine() != local.EngineStudent {
			registry.Register(browser.NewRunTool(browserSession, decider, lightMeter))
		}
	}

	mcpManager := mcp.NewManager(registry, cfg, execTool.Commands())
	registry.Register(mcp.NewTools(mcpManager)...)
	// Their tools are there from here on; dead servers must not stall startup.
	mcpManager.Start(ctx)

	builder := agent.NewContextBuilder(cfg, skillLoader, ambient)
	b := bus.New()
	loop := agent.NewLoop(cfg, b, meter, registry, sessions, builder, ambient).
		WithUtility(utilityMeter).
		WithLight(lightMeter).
		WithTracer(tracer).
		WithVersioner(repo.Committer("skill")).
		WithDecider(decider, agent.Policies{
			Verify:  cfg.Decision.VerifyOn(),
			Recover: cfg.Decision.RecoverOn(),
			Induce:  cfg.Decision.InduceOn(),
		})
	// A turn that arrived from a chat asks its questions there — the user the
	// question is for is by definition looking at that chat, not necessarily
	// at this machine's screen. The dialog stays for every turn without one.
	askTool.SetAsker(loop.Asker(dialogAsker))
	// Compaction budgets against the tightest window among the models the
	// chain can serve a turn with — failover must not overflow the fallback.
	// A model the catalog cannot size (locally served ones, above all) does
	// not shrink the answer; the loop falls back to config for those.
	loop.SetContextWindow(func() int {
		window := 0
		for _, cand := range cfg.Provider.Candidates() {
			if w := catalog.Window(cand.Model); w > 0 && (window == 0 || w < window) {
				window = w
			}
		}
		return window
	})

	// Background jobs: completion events re-enter the originating session as
	// inbound messages, so the agent proactively reports back to the user
	// (steering handles the case where that session is mid-turn).
	jobEngine := jobs.NewEngine(ctx, ws, execTool.Commands(),
		loop.ProcessDelegated,
		func(job *jobs.Job) {
			v := job.Snapshot()
			publishReport(b, v.Origin, fmt.Sprintf(
				"Background job %s (%s, %q) finished with state %s.\nOutput tail:\n%s\n\nReport the outcome to the user concisely.",
				v.ID, v.Kind, v.Description, v.State, job.OutputTail()))
		})
	registry.Register(jobs.NewTools(jobEngine)...)

	// Music: one player the agent owns, whose "playing" means the source
	// opened and the position is moving. When the queue runs out, the
	// conversation that asked for it is told the way a job's completion is.
	mediaPlayer := media.NewPlayer(config.Home(), func(origin media.Origin, text string) {
		b.PublishInbound(bus.InboundMessage{
			Channel:  origin.Channel,
			ChatID:   origin.ChatID,
			Content:  text,
			Time:     time.Now(),
			Audience: origin.Audience,
			System:   true,
		})
	})
	if !cfg.Tools.AllowInstall {
		mediaPlayer.RefuseInstall()
	}
	registry.Register(media.NewTool(mediaPlayer, guard))

	// The tasks that have run, by id. What one started — a call, a job — can end
	// after a one-shot is gone from the schedule.
	var ran sync.Map
	cronService, err := cron.NewService(filepath.Join(ws, "cron"),
		func(ctx context.Context, job cron.Job) (string, error) {
			ran.Store(job.ID, job)
			// Resolved before the turn as well as after it: the reply is
			// composed for the chat it lands in, which the turn has to be
			// told, since a cron session is nowhere the user reads.
			outlet, _, _ := cronTarget(job.Channel, job.ChatID, loop.Reachable, loop.LastChannel)
			return loop.ProcessScheduled(ctx, job.Message, "cron:"+job.ID, outlet)
		},
		func(channelName, chatID, content string) {
			channelName, chatID, ok := cronTarget(channelName, chatID, loop.Reachable, loop.LastChannel)
			if !ok {
				// Nowhere to send it. The turn ran and was paid for, so the
				// answer goes to the log rather than nowhere at all: a
				// reminder nobody can be told about is still worth reading
				// afterwards.
				slog.Error("a scheduled task has no reachable chat to report to", "content", content)
				return
			}
			if !b.PublishOutbound(bus.OutboundMessage{Channel: channelName, ChatID: chatID, Content: content}) {
				slog.Error("a scheduled task's answer was dropped by a full queue", "content", content)
			}
		})
	if err != nil {
		return nil, fmt.Errorf("cron: %w", err)
	}
	if cfg.Cron.JobTimeoutMinutes > 0 {
		cronService.SetJobTimeout(time.Duration(cfg.Cron.JobTimeoutMinutes) * time.Minute)
	}
	registry.Register(&cron.Tool{Service: cronService})
	loop.SetScheduledChat(func(taskID string) (string, string, bool) {
		task, _ := ran.Load(taskID)
		job, _ := task.(cron.Job)
		return cronTarget(job.Channel, job.ChatID, loop.Reachable, loop.LastChannel)
	})

	// The swarm opens nothing here: its state is read and its key made, and
	// the gateway is what connects it, since a second process holding the
	// same key would knock the first off the rendezvous.
	record := swarm.Recorder{Turns: loop, Log: activity.Open(activity.Dir(), cfg.Connections.LogDays),
		Spent: func(sessionKey string) float64 { return meter.Snapshot(sessionKey).Session.USD }}
	pairingGate := swarm.TelegramGate(cfg.Channels["telegram"])
	var swarmSvc *swarm.Service
	if cfg.Swarm.Enabled {
		if swarmSvc, err = swarm.New(cfg.Swarm, swarm.Dir(), version.Version, loop, b); err != nil {
			slog.Warn("the swarm could not start; carrying on without it", "error", err)
			swarmSvc = nil
		} else {
			// A pairing code is asked for the way ask_user asks anything, so
			// it reaches the chat the user is in — and goes to the pairing,
			// not to the model.
			swarmSvc.SetAsker(askTool.AskerFor)
			swarmSvc.SetActivity(record.Log, record.Spent)
			swarmSvc.SetPairingGate(pairingGate)
		}
	}
	// Agents made by others come in by a door of their own, under a key that is not
	// the swarm's. It opens in the gateway too.
	if cfg.Connections.Enabled {
		rendezvous := cfg.Swarm.Rendezvous
		if rendezvous == "" {
			rendezvous = config.DefaultRendezvous
		}
		name := swarm.MachineName(cfg.Swarm)
		if name == "" {
			name = "Factor"
		}
		if door, err = connections.New(cfg.Connections, connections.Dir(), connections.Options{
			Name: name, Version: version.Version, Rendezvous: rendezvous, Record: record,
			Bus: b, AwaitNumber: loop.AwaitNumber, Screen: dialogAsker, Gate: pairingGate,
			Registered: func(tool string) bool { _, ok := registry.Get(tool); return ok },
			Guard:      guard, Private: []string{ws, config.Home()},
			Agreements: execTool.Commands().Agreements(), Filter: cfg.FilterSecrets,
			SpentToday: meter.MemberToday,
			Tell: func(text string) {
				if channel, chatID, ok := loop.LastChannel(); ok {
					b.PublishInbound(bus.InboundMessage{Channel: channel, ChatID: chatID, Content: text, Time: time.Now(),
						Audience: loop.AudienceAt(channel, chatID), System: true})
				}
			},
		}); err != nil {
			slog.Warn("outside agents cannot connect; carrying on without them", "error", err)
			door = nil
		}
	}

	bgCtx, bgCancel := context.WithCancel(ctx)
	app := &App{
		Cfg:      cfg,
		Bus:      b,
		Chain:    chain,
		Cost:     meter,
		Memory:   engine,
		Ambient:  ambient,
		Registry: registry,
		Guard:    guard,
		Sessions: sessions,
		Skills:   skillLoader,
		Ask:      askTool,
		Loop:     loop,
		Tracer:   tracer,
		Jobs:     jobEngine,
		Cron:     cronService,
		MCP:      mcpManager,
		Media:    mediaPlayer,
		Restart:  restarter,

		SmrtiUpgrade: smrtiUpgrade,

		closeBrowser: closeBrowser,
		light:        lightChain,
		bgCancel:     bgCancel,
		Decisions:    decisionModel,
		Swarm:        swarmSvc,
		Connections:  door,
	}
	// The decision model is supervised for as long as the App lives: it is
	// spawned, health-probed and restarted on the background context, so a
	// checkpoint that takes a minute to load costs the turns in that minute
	// their fallback rather than costing them the wait.
	decisionModel.Start(bgCtx)
	// The price catalog refreshes on a daily tick for as long as the App
	// lives. Started here rather than where the catalog is built so Close
	// owns it: it is the one background task that writes to disk on its own
	// schedule, and nothing else knows when it is done.
	if meter.Active() {
		app.bg.Add(1)
		go func() {
			defer app.bg.Done()
			catalog.Watch(bgCtx)
		}()
	}
	// Scoping recall by audience splits the graph in two, and the bridge is
	// what keeps that from costing recall quality: a subject discussed both
	// alone and in company would otherwise sit in two islands neither side's
	// graph expansion can cross. It waits for a gathering to end rather than
	// polling, and returns at once when there is nothing to bridge, so
	// starting it is unconditional.
	app.bg.Add(1)
	go func() {
		defer app.bg.Done()
		ambient.WatchBridges(bgCtx)
	}()
	return app, nil
}

// cronTarget resolves where a scheduled job's result should go. A job
// created outside a real conversation — from the CLI, from a heartbeat, from
// another cron job — has no chat of its own under the gateway, so it follows
// the user to the last external chat they used.
// cronTarget resolves where a scheduled task reports to. The chat it was
// created in wins while something is still serving that channel; a job made in
// the terminal — or in a chat whose connector has since been switched off —
// falls back to wherever the user last spoke. Nothing reachable is reported as
// such rather than handed to a pump that will drop it with a warning nobody
// connects to a missing reminder.
func cronTarget(channelName, chatID string, reachable func(string) bool,
	last func() (string, string, bool)) (string, string, bool) {
	if bus.External(channelName) && reachable(channelName) {
		return channelName, chatID, true
	}
	if ch, chat, ok := last(); ok {
		return ch, chat, true
	}
	return "", "", false
}

func (a *App) Close() {
	// First, because it is the only shutdown step with a deadline of its own
	// making: until the price refresh is off the disk, this process is still
	// writing files a caller may be about to delete.
	if a.bgCancel != nil {
		a.bgCancel()
		a.bg.Wait()
	}
	// The tasks other agents have running here end with the process, and say
	// so to their callers.
	if a.Connections != nil {
		a.Connections.Close()
	}
	if a.Swarm != nil {
		a.Swarm.Close()
	}
	// After the background context is cancelled, because that is what tells
	// the supervisor to stop respawning; this waits for the child to go.
	a.Decisions.Stop()
	a.closeBrowser()
	// Music does not outlive the process that can stop it.
	a.Media.Close()
	if a.MCP != nil {
		a.MCP.CloseAll()
	}
	if a.Memory != nil {
		_ = a.Memory.Close()
	}
	// Last: a turn ending during shutdown still has a record to write.
	_ = a.Tracer.Close()
}
