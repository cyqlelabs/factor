// Package config loads, defaults, persists, and redacts Factor's configuration.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/caarlos0/env/v11"

	"github.com/cyqlelabs/factor/internal/machine"
	"github.com/rogpeppe/go-internal/robustio"
)

const Version = 1

// Config is the root configuration. Channel sections stay raw JSON so
// connectors can define and decode their own config without touching core.
type Config struct {
	ConfigVersion int                        `json:"version"`
	Agent         AgentConfig                `json:"agent"`
	Provider      ProviderConfig             `json:"provider"`
	Memory        MemoryConfig               `json:"memory"`
	Channels      map[string]json.RawMessage `json:"channels,omitempty"`
	MCP           MCPConfig                  `json:"mcp"`
	Tools         ToolsConfig                `json:"tools"`
	Desktop       DesktopConfig              `json:"desktop"`
	Browser       BrowserConfig              `json:"browser"`
	Heartbeat     HeartbeatConfig            `json:"heartbeat"`
	Cron          CronConfig                 `json:"cron"`
	Gateway       GatewayConfig              `json:"gateway"`
	Upgrade       UpgradeConfig              `json:"upgrade"`
	Cost          CostConfig                 `json:"cost"`
	Proxy         ProxyConfig                `json:"proxy"`
	Trace         TraceConfig                `json:"trace"`
	Decision      DecisionConfig             `json:"decision"`
	Swarm         SwarmConfig                `json:"swarm"`
	Connections   ConnectionsConfig          `json:"connections"`

	// LogLevel is the lowest severity that reaches the log: "debug", "info"
	// (the default), "warn", or "error". Debug is where the per-decision
	// detail lives — which profile a voice matched and how closely, how long
	// an utterance was, a memory write that was dropped — too noisy for a
	// normal run and the first thing wanted when one goes wrong.
	LogLevel string `json:"log_level,omitempty" env:"FACTOR_LOG_LEVEL"`

	path   string
	source []byte // the file as it was read, without the env overrides
}

type AgentConfig struct {
	Workspace          string `json:"workspace" env:"FACTOR_WORKSPACE"`
	MaxToolIterations  int    `json:"max_tool_iterations" env:"FACTOR_MAX_TOOL_ITERATIONS"`
	MaxConcurrentTurns int    `json:"max_concurrent_turns"`
	// ContextWindowTokens caps the window compaction budgets against. 0 means
	// auto: the model catalog answers per model. A set value can only shrink
	// what the catalog says, and stands alone for models it does not carry.
	ContextWindowTokens int `json:"context_window_tokens"`
	SummarizeAtPercent  int `json:"summarize_at_percent"`
	// MaxContextTokens is the working ceiling for one assembled request,
	// independent of what the model would accept. Quality falls off long
	// before a window is full, so a model with a huge window still answers
	// better from a small context than a large one — and a percentage of a
	// million-token window is not a budget at all. 0 means the default.
	MaxContextTokens   int    `json:"max_context_tokens"`
	KeepRecentMessages int    `json:"keep_recent_messages"`
	ExtraInstructions  string `json:"extra_instructions,omitempty"`
	// LearnSkills lets the idle sweep distill a finished multi-tool turn into
	// a reusable skill in the workspace catalog, so work figured out once by
	// trial and error is a recipe the next time it comes up.
	LearnSkills bool `json:"learn_skills" env:"FACTOR_LEARN_SKILLS"`
	// VersionWorkspace keeps a local git history of the workspace, so an
	// edit to the persona or a skill the agent wrote for itself can be read
	// back and undone. Off by default because it creates a repository in the
	// user's home directory, which is not something to inherit from an
	// upgrade. Session transcripts are excluded, and config.json is not in
	// the workspace at all — it holds API keys, and a diff is not worth
	// copying them into git objects for.
	VersionWorkspace bool `json:"version_workspace" env:"FACTOR_VERSION_WORKSPACE"`
}

// Candidate identifies one provider+model combination in the failover chain.
// A nil Reasoning inherits the provider-level setting.
type Candidate struct {
	Type      string           `json:"type"`
	APIKey    string           `json:"api_key,omitempty"`
	APIBase   string           `json:"api_base,omitempty"`
	Model     string           `json:"model"`
	Reasoning *ReasoningConfig `json:"reasoning,omitempty"`
}

// ReasoningConfig asks the model to think before answering. Each backend
// spells this differently (OpenRouter takes a reasoning object, OpenAI and
// Groq take reasoning_effort, Anthropic takes a thinking budget); Factor
// translates one setting into whichever the active provider understands.
// The fields are written even when empty: the section is overlaid on top of
// the defaults at load time, so an omitted "effort" would silently restore
// the default xhigh instead of the "off" the user asked for.
type ReasoningConfig struct {
	Effort    string `json:"effort"`     // xhigh | high | medium | low | minimal | none
	MaxTokens int    `json:"max_tokens"` // explicit thinking budget; wins over effort
	Exclude   bool   `json:"exclude"`    // think, but keep the reasoning out of the reply
}

// IsZero reports that nothing was configured (no reasoning parameters sent).
func (r ReasoningConfig) IsZero() bool {
	return r.Effort == "" && r.MaxTokens == 0 && !r.Exclude
}

// Off reports an explicit opt-out.
func (r ReasoningConfig) Off() bool { return r.Effort == "none" && r.MaxTokens == 0 }

type ProviderConfig struct {
	Type      string          `json:"type" env:"FACTOR_PROVIDER_TYPE"`
	APIKey    string          `json:"api_key,omitempty" env:"FACTOR_PROVIDER_API_KEY"`
	APIBase   string          `json:"api_base,omitempty" env:"FACTOR_PROVIDER_API_BASE"`
	Model     string          `json:"model" env:"FACTOR_PROVIDER_MODEL"`
	Reasoning ReasoningConfig `json:"reasoning"`
	// MaxTokens caps one reply, reasoning included on the OpenAI dialects. A
	// tool call is emitted inside that cap, and a file written in one call
	// that runs past it arrives with its arguments cut off, so the ceiling
	// sits well above what a turn normally says.
	MaxTokens        int         `json:"max_tokens"`
	Temperature      float64     `json:"temperature,omitempty"`
	Fallbacks        []Candidate `json:"fallbacks,omitempty"`
	MaxRetries       int         `json:"max_retries"`
	RetryBackoffSecs int         `json:"retry_backoff_secs"`
	// Stream reads replies as the model writes them (nil means on). That is
	// what lets a spoken answer start on its first sentence and a reply that
	// stops arriving mid-stream be abandoned for the next candidate; false is
	// for a server that mishandles streaming in a way the adapters cannot
	// detect, and costs both.
	Stream *bool `json:"stream,omitempty"`
	// Utility is the chain for the calls the user never sees: the compaction
	// summary and the skill-induction verdict. Both are work the top of a
	// model range is not for — one summarizes text the model has already
	// read, the other answers SKIP or LEARN — and both are billed to the
	// user's session at whatever the conversation costs.
	//
	// Empty means they run on the main chain, which is the safe default: a
	// summary is what replaces a session's history, so a model too weak to
	// write a good one damages the conversation rather than just the bill.
	// Candidates inherit type, key and base from the main provider, so
	// naming a cheaper model of the same vendor is one line.
	Utility []Candidate `json:"utility,omitempty"`
	// Light is the chain for the line said while a turn is still working.
	// That call is the opposite of the conversation's: it carries a couple
	// of hundred tokens, its answer is a dozen words, and the only quality
	// that matters is arriving before the user decides nothing is happening.
	// Running it on the conversation's model spends thirty seconds and a
	// reasoning budget saying "give me a second".
	//
	// Unset resolves to the fastest thing this install can reach rather than
	// to nothing, because a filler that needs configuring is a filler nobody
	// has. See LightCandidates. It is one candidate rather than a chain:
	// there is no failover worth having for a line that is only worth saying
	// while the user is still waiting, and one object is what makes
	// `provider.light.model` a key config_set can reach.
	Light *Candidate `json:"light,omitempty"`
}

// DefaultLightModel is what an OpenRouter install reaches for when nothing is
// configured: one key already buys every vendor there, so the fastest model
// on the market is a model name away. Other backends have no such catalogue —
// a name picked for them would be a guaranteed 404 — so they run the filler
// on the model they already have, with the thinking switched off, which is
// most of what makes it slow.
const DefaultLightModel = "deepseek/deepseek-v4-flash-0731"

// DefaultLightEffort is how hard the filler is allowed to think, and it is
// stated rather than left out. Leaving it out is not "off": the fast models
// worth using here reason by default, and on the OpenAI dialects the token
// cap covers the thinking as well as the answer — so an unstated effort
// spends the whole cap on a chain of thought, comes back finish_reason
// "length" with no content at all, and the turn runs silent. Low, not none:
// a sentence about what is happening is worth a moment's thought, and "none"
// on this dialect means send no parameters, which is where this started.
const DefaultLightEffort = "low"

// LightCandidates resolves the filler chain. Unlike the utility chain it
// always names something: the line exists to keep a conversation from going
// silent, and falling back to "no filler" would answer the complaint with the
// thing complained about.
func (p ProviderConfig) LightCandidates() []Candidate {
	c := Candidate{}
	if p.Light != nil {
		c = *p.Light
	}
	if c.Model == "" {
		c.Model = p.Model
		if p.Type == "openrouter" {
			c.Model = DefaultLightModel
		}
	}
	if c.Reasoning == nil {
		c.Reasoning = &ReasoningConfig{Effort: DefaultLightEffort}
	}
	return p.inherit([]Candidate{c})
}

// inherit fills each candidate's blanks from the main provider and switches
// reasoning off. A model that thinks before saying "one moment" has missed
// the point of being asked.
func (p ProviderConfig) inherit(cands []Candidate) []Candidate {
	var out []Candidate
	for _, c := range cands {
		if c.Type == "" {
			c.Type = p.Type
		}
		if c.APIKey == "" && c.Type == p.Type {
			c.APIKey = p.APIKey
		}
		if c.APIBase == "" && c.Type == p.Type {
			c.APIBase = p.APIBase
		}
		if c.Model == "" {
			continue // a candidate with no model names nothing to call
		}
		if c.Reasoning == nil {
			c.Reasoning = &ReasoningConfig{}
		}
		out = append(out, c)
	}
	return out
}

// UtilityCandidates resolves the housekeeping chain, filling each candidate's
// blanks from the main provider. Nil when nothing is configured, which the
// caller reads as "use the main chain".
func (p ProviderConfig) UtilityCandidates() []Candidate { return p.inherit(p.Utility) }

// Candidates returns the primary candidate followed by the fallbacks, each
// carrying the reasoning settings it should use.
func (p ProviderConfig) Candidates() []Candidate {
	primary := Candidate{Type: p.Type, APIKey: p.APIKey, APIBase: p.APIBase, Model: p.Model}
	reasoning := p.Reasoning
	primary.Reasoning = &reasoning
	out := []Candidate{primary}
	for _, f := range p.Fallbacks {
		if f.Reasoning == nil {
			inherited := p.Reasoning
			f.Reasoning = &inherited
		}
		out = append(out, f)
	}
	return out
}

type MemoryConfig struct {
	Mode          string `json:"mode" env:"FACTOR_MEMORY_MODE"` // sidecar | external | off
	URL           string `json:"url,omitempty" env:"FACTOR_MEMORY_URL"`
	Command       string `json:"command"`
	AutoInstall   bool   `json:"auto_install"` // install smrti (uv/pipx/pip/venv) when missing
	KeepAlive     bool   `json:"keep_alive"`   // sidecar outlives Factor; later runs adopt it warm
	Host          string `json:"host"`
	Port          int    `json:"port" env:"FACTOR_MEMORY_PORT"`
	DBPath        string `json:"db_path"`
	Tenant        string `json:"tenant"`
	Space         string `json:"space"`
	SpaceStrategy string `json:"space_strategy"` // origin: conversations write to `space`, cron/job turns to `system_space`, each reading the other as an overlay (needs a smrti with space routing; older engines fall back to single). single: everything in `space`.
	SystemSpace   string `json:"system_space"`
	// GuestSpace begins the name of the one memory space each guest's tasks
	// read and write. Empty leaves guests without memory.
	GuestSpace          string   `json:"guest_space"`
	SharedSpace         string   `json:"shared_space"` // where a turn somebody else can hear is written and read; a private turn reads it too, a shared turn reads nothing else. Empty disables audience scoping, which makes a channel that reports one refuse to recall rather than recall everything.
	Personality         string   `json:"personality" env:"FACTOR_MEMORY_PERSONALITY"`
	APIKey              string   `json:"api_key,omitempty" env:"FACTOR_MEMORY_API_KEY"`
	RecallTopK          int      `json:"recall_top_k"`
	RecallMinConfidence float64  `json:"recall_min_confidence"`
	QueryContextMsgs    int      `json:"query_context_msgs"`
	QueryMaxChars       int      `json:"query_max_chars"`
	InjectMaxChars      int      `json:"inject_max_chars"`
	ReflectIntervalSecs int      `json:"reflect_interval_secs"`
	ExtractMode         string   `json:"extract_mode,omitempty" env:"FACTOR_MEMORY_EXTRACT_MODE"` // hybrid | llm | local | "" = auto
	ExtractURL          string   `json:"extract_url,omitempty" env:"FACTOR_MEMORY_EXTRACT_URL"`
	ExtractModel        string   `json:"extract_model,omitempty" env:"FACTOR_MEMORY_EXTRACT_MODEL"`
	ExtractAPIKey       string   `json:"extract_api_key,omitempty" env:"FACTOR_MEMORY_EXTRACT_API_KEY"`
	IgnorePatterns      []string `json:"ignore_patterns,omitempty"`
	StartupTimeoutSecs  int      `json:"startup_timeout_secs"`
	// RequestTimeoutSecs bounds one HTTP call to the engine, and
	// RecallTimeoutSecs bounds the per-turn ambient recall inside it. Both
	// keep their long-standing values by default; they are settings because
	// an engine reached over a network is not the loopback sidecar these
	// numbers were measured against, not because a slow engine should be
	// waited out. A recall is work the user is sitting through: when one
	// takes tens of seconds the engine is broken, and raising these buys a
	// stall on every turn rather than the memory back. 0 means the default.
	RequestTimeoutSecs int `json:"request_timeout_secs"`
	RecallTimeoutSecs  int `json:"recall_timeout_secs"`
	// MaxRSSMB is the memory the engine may hold before the supervisor
	// restarts it, once the graph is idle. The engine leaks under sustained
	// use — measured from 100 MB to 2 GB in two hours on a 3.5 GB box — and
	// a restart is the whole remedy: it comes back at 100 MB with every atom
	// it had. 0 means the default; a negative value turns the check off.
	MaxRSSMB int `json:"max_rss_mb"`
}

// BaseURL returns the effective smrti endpoint.
func (m MemoryConfig) BaseURL() string {
	if m.URL != "" {
		return m.URL
	}
	return fmt.Sprintf("http://%s:%d", m.Host, m.Port)
}

type MCPServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Enabled *bool             `json:"enabled,omitempty"` // nil means enabled
}

func (s MCPServer) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

type MCPConfig struct {
	Servers map[string]MCPServer `json:"servers,omitempty"`
	// MaxSchemaTokens is how much of every request the definitions of MCP tools
	// may take. Over it, the largest servers' tools are looked up when they are
	// wanted. 0 means DefaultMCPSchemaTokens, and a negative number offers
	// every tool outright, however many there are.
	MaxSchemaTokens int `json:"max_schema_tokens,omitempty"`
}

// DefaultMCPSchemaTokens is about what Factor's own tools for the browser and
// the desktop take together. One server can bring ten times as much, which is
// most of agent.max_context_tokens gone before anybody has said a word.
const DefaultMCPSchemaTokens = 6000

type ToolsConfig struct {
	Disabled                  []string `json:"disabled,omitempty"`
	RestrictToWorkspace       bool     `json:"restrict_to_workspace"`
	AllowReadOutsideWorkspace bool     `json:"allow_read_outside_workspace"`
	AllowPaths                []string `json:"allow_paths,omitempty"`
	ExecTimeoutSecs           int      `json:"exec_timeout_secs"`
	EnableDenyPatterns        bool     `json:"enable_deny_patterns"`
	CustomDenyPatterns        []string `json:"custom_deny_patterns,omitempty"`
	// AllowInstall lets Factor install system packages on its own: the
	// pkg_install tool, and the media player provisioning mpv and its own
	// yt-dlp. Off, none of it happens; the setup wizard still installs what
	// it asks about.
	AllowInstall bool `json:"allow_install"`
	// SkillRegistryURL points skill_find and skill_install at something other
	// than skills.sh: a mirror, a private index, a stub in a test.
	SkillRegistryURL string `json:"skill_registry_url,omitempty" env:"FACTOR_SKILL_REGISTRY_URL"`
}

// IsToolEnabled reports whether a tool name survives the user's disabled list.
func (t ToolsConfig) IsToolEnabled(name string) bool {
	for _, d := range t.Disabled {
		if d == name {
			return false
		}
	}
	return true
}

// DesktopConfig controls the desktop-control tools (windows, screenshots,
// mouse, keyboard, clipboard, notifications). Enabled is a tri-state: unset
// means "register them when a graphical session is detected", which keeps a
// headless server's prompt free of tools that could never work there.
type DesktopConfig struct {
	Enabled       *bool  `json:"enabled,omitempty"`
	ScreenshotDir string `json:"screenshot_dir,omitempty"`
	// Accessibility reads the operating system's accessibility tree beside
	// every screen_view — AT-SPI, UI Automation or the AX API — and tags the
	// controls it names on the grid's picture. Nil means on; false leaves the
	// grid alone, exactly as it was before the tree existed.
	Accessibility *bool `json:"accessibility,omitempty"`
}

// AccessibilityOn reports whether the accessibility tree is read.
func (d DesktopConfig) AccessibilityOn() bool { return d.Accessibility == nil || *d.Accessibility }

// Register reports whether the desktop tools should be registered.
func (d DesktopConfig) Register(hasDisplay bool) bool {
	if d.Enabled != nil {
		return *d.Enabled
	}
	return hasDisplay
}

// BrowserConfig controls the browser suite. Two engines answer the same
// tools: a Chromium driven over DevTools, and Camofox, a Firefox build with
// its fingerprint spoofed in C++ that sites blocking automation still serve.
// Engine picks between them: "auto" attaches to a browser already running on
// the DevTools port when there is one, runs Camofox when there is no display
// to open a window on (or Headless asks for none), and otherwise launches a
// visible Chromium; "camofox" and "chromium" force one engine.
type BrowserConfig struct {
	Enabled     bool   `json:"enabled"`
	Engine      string `json:"engine"`
	AttachURL   string `json:"attach_url,omitempty" env:"FACTOR_BROWSER_ATTACH_URL"`
	Command     string `json:"command,omitempty"`
	Headless    bool   `json:"headless"`
	NoSandbox   bool   `json:"no_sandbox"` // needed as root, in containers, and where user namespaces are restricted
	UserDataDir string `json:"user_data_dir,omitempty"`

	Camofox CamofoxConfig `json:"camofox"`
}

// CamofoxConfig is the headless engine's sidecar. It is a Node server Factor
// installs under its engine directory and spawns on first use; one already
// answering on Port is adopted instead, so a Camofox the user runs is the
// one Factor drives.
type CamofoxConfig struct {
	Port int `json:"port"`
	// Dir is where the package is installed; empty means Factor's own
	// engine directory.
	Dir string `json:"dir,omitempty"`
}

// The ceiling where the engine is restarted for size. A healthy engine with
// its embedding model loaded sits near 700 MB; a leaking one climbs past that
// within a couple of hours and has to be restarted before it takes the
// machine with it.
//
// How much is too much is a fact about the machine, not about the engine. A
// flat 1536 MB was sized for a 3.5 GB box and then applied to a 64 GB
// desktop, where an engine at 1743 MB was restarted every few minutes with
// 39 GB free — the restarts cost more than the leak did. So the ceiling is a
// share of what the machine has, between two bounds that are each measured:
// below the floor the engine cannot hold a real graph and restarts forever,
// and past the cap there is no evidence it still behaves, while a box at its
// limit is where recalls started timing out.
const (
	memoryCeilingShare = 4 // a quarter of the machine
	// MinMemoryMaxRSSMB is the floor, and what every box used to get.
	MinMemoryMaxRSSMB = 1536
	// MaxMemoryMaxRSSMB is the cap.
	MaxMemoryMaxRSSMB = 4096
)

// totalMemoryMB is what this machine has, or zero when it cannot be read.
var totalMemoryMB = func() int {
	mb, _ := machine.TotalMB()
	return mb
}

// DefaultMemoryMaxRSSMB is the ceiling for this machine.
func DefaultMemoryMaxRSSMB() int {
	total := totalMemoryMB()
	if total <= 0 {
		return MinMemoryMaxRSSMB
	}
	switch share := total / memoryCeilingShare; {
	case share < MinMemoryMaxRSSMB:
		return MinMemoryMaxRSSMB
	case share > MaxMemoryMaxRSSMB:
		return MaxMemoryMaxRSSMB
	default:
		return share
	}
}

// DefaultMemoryRequestTimeoutSecs bounds one call to the engine, and
// DefaultMemoryRecallTimeoutSecs the ambient recall a turn waits on. The
// second is the smaller because it is spent while the user waits for a
// reply and the turn goes on without its memory when it runs out; the
// first also covers the deliberate memory tools, which have a turn's
// patience rather than a sentence's.
const (
	DefaultMemoryRequestTimeoutSecs = 30
	DefaultMemoryRecallTimeoutSecs  = 10
)

type HeartbeatConfig struct {
	Enabled         bool `json:"enabled"`
	IntervalMinutes int  `json:"interval_minutes"`
}

// DefaultRendezvous is the rendezvous an agent pairs through when
// swarm.rendezvous names none. A swarm founded on it keeps meeting there, so
// the address must stay served for as long as any such swarm lives.
const DefaultRendezvous = "wss://rendezvous.fctr.app:8443"

// DefaultPage is the page an AI app's links open where connections.page is blank. It
// connects through DefaultRendezvous, and is of no use to an agent at another one.
const DefaultPage = "https://go.fctr.app"

// SwarmConfig joins this agent to a swarm: other Factor agents, on any
// machine, that hand each other work over A2A (docs/swarm.md). It is on by
// default, and an agent in no swarm opens no connection until it pairs.
// Turned off, it writes no key and offers the model no swarm tool.
type SwarmConfig struct {
	Enabled bool `json:"enabled" env:"FACTOR_SWARM_ENABLED"`
	// Rendezvous is the wss:// address this agent pairs and relays through;
	// blank is DefaultRendezvous. A newcomer inherits the address from the
	// pairing envelope, so only the first agent of a swarm on a rendezvous
	// of its own, or a code made with `factor init`, needs it set.
	Rendezvous string `json:"rendezvous,omitempty" env:"FACTOR_SWARM_RENDEZVOUS"`
	// Name is what this agent calls itself to the others ("home box").
	// Blank is the machine's host name.
	Name string `json:"name,omitempty"`
	// RemoteTasks is how many tasks from other agents run here at once, and
	// RemoteQueue how many more may wait for a turn. A small machine runs
	// one with one waiting.
	RemoteTasks int `json:"remote_tasks"`
	RemoteQueue int `json:"remote_queue"`
	// MemberDailyUSD caps what one member's tasks may spend here in a day,
	// on top of the session and global caps: a worker's credits are its
	// owner's money. Negative turns the cap off.
	MemberDailyUSD float64 `json:"member_daily_usd"`
	// LAN lets two members on one network talk directly instead of through
	// the relay. It opens a listening port on the local network, which is
	// why it is a separate switch.
	LAN bool `json:"lan"`
	// Agents are A2A agents outside the swarm — somebody else's, reached
	// over plain HTTPS — by the name the user calls them.
	Agents map[string]ExternalAgent `json:"agents,omitempty"`
}

// ConnectionsConfig is what agents made by others may do here once the user
// lets them in (docs/connect.md).
type ConnectionsConfig struct {
	// Enabled lets them in. Off, every one of them is refused, those already let
	// in as well, and the model has no tool to let in another.
	Enabled bool `json:"enabled" env:"FACTOR_CONNECTIONS_ENABLED"`
	// MaxDays is how long an agent's access lasts before the user has to approve
	// it again.
	MaxDays int `json:"max_days"`
	// DailyUSD caps what one agent's requests may spend in a day; the user can set
	// another for one of them. Negative turns the cap off.
	DailyUSD float64 `json:"daily_usd"`
	// Redact puts placeholders in place of the private details in everything sent
	// to them.
	Redact bool `json:"redact"`
	// LogDays is how long the record of what other agents did here is kept,
	// those of the swarm included.
	LogDays int `json:"log_days"`
	// Direct lets an agent reach this machine without the relay, which tells it this
	// machine's address on the internet.
	Direct bool `json:"direct"`
	// Page is the address of the web page an AI app's links open, for an agent that can
	// run nothing on the user's computer. Blank is DefaultPage, or none for an agent at
	// a rendezvous of its own, where only agents with a terminal then connect.
	Page string `json:"page,omitempty"`
}

// ExternalAgent is one agent outside the swarm and the grant for what Factor
// may tell it. Only a turn the user started can reach it.
type ExternalAgent struct {
	// URL is its A2A JSON-RPC endpoint.
	URL string `json:"url"`
	// Token is a bearer token it asks for, if any.
	Token string `json:"token,omitempty"`
	// Private lets a private conversation send it requests. Without it, only
	// a conversation with company present — already said in front of
	// others — can.
	Private bool `json:"private,omitempty"`
}

// CronConfig bounds the turns the scheduler runs. JobTimeoutMinutes is how
// long one scheduled task may run before it is cut off; the model is told how
// much of it is left at each checkpoint.
type CronConfig struct {
	JobTimeoutMinutes int `json:"job_timeout_minutes"`
}

type GatewayConfig struct {
	Host string `json:"host" env:"FACTOR_GATEWAY_HOST"`
	Port int    `json:"port" env:"FACTOR_GATEWAY_PORT"`
}

// ProxyConfig is the `-p` flag made durable. The flag reaches only the process
// a person typed it at, which leaves the one process that matters — the
// gateway systemd or the desktop starts at login, with no flags at all — the
// single Factor that can never be captured. Everything the daemon does on its
// own runs there: the heartbeat, cron, memory extraction, every proactive
// turn, and precisely the traffic worth watching when something goes wrong
// unattended.
//
// The flag still wins where both are set: a proxy someone typed is a decision
// about this run, and a stored one is a decision about the install.
type ProxyConfig struct {
	// Address is the proxy every HTTP client in this process and its children
	// routes through, host:port or a full URL. Empty is no proxy, which is
	// the default and the shipping state.
	Address string `json:"address,omitempty" env:"FACTOR_PROXY"`
	// CA is a certificate authority to trust on top of the system roots, for
	// a proxy that intercepts TLS. Empty falls back to the well-known
	// mitmproxy and Burp paths, which is what makes the ordinary local
	// capture need no second key.
	CA string `json:"ca,omitempty" env:"FACTOR_PROXY_CA"`
}

// UpgradeConfig controls the release check. The gateway only ever reports a
// newer version — installing it stays an explicit `factor upgrade` or a
// request to the agent, so a daemon never swaps its own binary out from
// under a live conversation.
type UpgradeConfig struct {
	Check              bool `json:"check"`
	CheckIntervalHours int  `json:"check_interval_hours"`
}

// Price is what one model charges, in USD per million tokens — the unit
// model pages quote, so a hand-written override reads the way it was copied.
type Price struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
}

// BudgetConfig caps spend. Zero is no cap, on both scopes: a budget that
// starts refusing turns is something you ask for, never something you
// inherit. Period says what "global" counts — this day, this month, or
// everything Factor has ever spent.
type BudgetConfig struct {
	SessionUSD float64 `json:"session_usd" env:"FACTOR_BUDGET_SESSION_USD"`
	GlobalUSD  float64 `json:"global_usd" env:"FACTOR_BUDGET_GLOBAL_USD"`
	Period     string  `json:"period"` // day | month | total
}

// Off reports that neither cap is set.
func (b BudgetConfig) Off() bool { return b.SessionUSD <= 0 && b.GlobalUSD <= 0 }

// TraceConfig keeps a local record of what each turn did: the models that
// answered, the tools that ran and for how long, and how it ended. It is on
// by default because everything it records is already happening and thrown
// away, and because the questions it answers — why was that slow, why did it
// cost that, what has started failing — cannot be answered afterwards from a
// log that was never written.
//
// It never leaves the machine. RecordArgs is the one part that is off by
// default: the shape of a turn is what debugging needs, and the arguments are
// the user's paths, searches and the things they asked to be remembered.
type TraceConfig struct {
	Enabled    bool `json:"enabled" env:"FACTOR_TRACE"`
	RecordArgs bool `json:"record_args"`
	KeepDays   int  `json:"keep_days"`
}

// DecisionConfig is the typed-decision model: the thing that answers Factor's
// small judgements — which observed control the browser executor clicks next,
// whether a reply's "done" is backed by a tool result, what to do when the
// same call has come back the same three times, whether a trajectory is worth
// paying a model to write a skill from.
//
// None of those is a question for a chat model. Each is a choice among
// candidates the code already enumerated, and sending one to a frontier model
// costs a whole request against the conversation's context to pick an item
// from a list. A 322M-parameter encoder answers it here, on this machine, in
// one forward pass — no key, no network, no bill, nothing to sign up for.
//
// So there is deliberately almost nothing here. There is no model to choose
// (there is one, and it is multilingual because the alternative fails badly
// in every language but English), no endpoint to name, no credential to hold
// and no provider to pick. Mode is the only knob most people would ever
// touch, and the rest exist for the machine that needs them: a port that is
// already taken, a GPU to pin to, an interpreter of one's own.
type DecisionConfig struct {
	// Mode is the dial. "active" is the default: the decisions are acted on
	// where they clear their confidence bar. "shadow" asks every question,
	// records the answer on the trace and acts on none of them, which is how
	// the bars get calibrated against a machine's own work. "off" is off.
	Mode string `json:"mode"` // active | shadow | off
	// TimeoutMS bounds one request. A decision is worth having while the
	// caller is still waiting on it; a slow one delays the generative path
	// it was meant to spare.
	TimeoutMS int `json:"timeout_ms"`
	// MinConfidence is the bar a verdict has to clear to be acted on, and
	// Thresholds raises or lowers it per decision kind (operation, target,
	// completion, recovery, induction), because a wrong click and a wrong
	// completion verdict are not the same size of mistake.
	MinConfidence float64            `json:"min_confidence"`
	Thresholds    map[string]float64 `json:"thresholds,omitempty"`
	// The scenarios, each switchable on its own so one can be turned off
	// without losing the rest. Nil means on, except for Verify, which is
	// off until it is asked for: replayed over real turns, the model could
	// not tell a reply that asked a question from one that reported work
	// nothing had done — it called the question overclaimed with 0.9 of the
	// probability, and the fabricated report verified as often as not — so
	// the bar held back every verdict but one in thirty-six, and each of
	// them cost the turn a model call before its reply went out.
	Browser *bool `json:"browser,omitempty"`
	Desktop *bool `json:"desktop,omitempty"`
	Verify  *bool `json:"verify,omitempty"`
	Recover *bool `json:"recover,omitempty"`
	Induce  *bool `json:"induce,omitempty"`
	// CacheEntries memoizes answers, since a decision is very nearly a pure
	// function of the model, the questions and the state: a page an action
	// did not change, a retried call and a re-verified reply all ask
	// something that has been asked. 0 turns it off.
	CacheEntries int `json:"cache_entries"`

	// Engine picks the model: "laya" (the 300M multilingual checkpoint,
	// answering anything), "student" (smrti's 6-layer distillation of it,
	// answering the fixed questions, for a machine that cannot run Laya),
	// or "auto" — the default — which runs the student where the CPU has
	// no AVX2 or the memory is short, and Laya everywhere else.
	Engine string `json:"engine,omitempty"`
	// Port is where the managed model listens. One already answering there
	// is adopted rather than started again, which is how a model somebody
	// runs themselves is used instead of a second copy.
	Port int `json:"port,omitempty"`
	// Device names the onnxruntime execution provider the server is spawned
	// with: blank lets the runtime choose, which is what everyone wants,
	// since the wheels installed here carry the CPU provider alone.
	Device string `json:"device,omitempty"`
	// Command runs the model on an interpreter of your choosing instead of
	// the private virtualenv Factor builds.
	Command string `json:"command,omitempty"`
	// AutoInstall lets Factor build that virtualenv when it is missing, the
	// way it installs the memory engine and the browser. Nil means yes.
	AutoInstall *bool `json:"auto_install,omitempty"`
}

// On reports whether decisions are asked at all. There is nothing to
// configure before they can be: the model is local, so a mode is the whole
// of it.
func (d DecisionConfig) On() bool { return d.Mode == "active" || d.Mode == "shadow" }

// Active reports whether decisions may change what the agent does.
func (d DecisionConfig) Active() bool { return d.Mode == "active" }

func enabled(b *bool) bool { return b == nil || *b }

// Streams reports whether replies are read as they are written.
func (p ProviderConfig) Streams() bool { return enabled(p.Stream) }

// BrowserOn, DesktopOn, VerifyOn, RecoverOn and InduceOn are the
// per-scenario switches read against the mode: a scenario is on when
// decisions are and it was not switched off by name — or, for Verify, was
// switched on by name.
func (d DecisionConfig) BrowserOn() bool { return d.On() && enabled(d.Browser) }
func (d DecisionConfig) DesktopOn() bool { return d.On() && enabled(d.Desktop) }
func (d DecisionConfig) VerifyOn() bool  { return d.On() && d.Verify != nil && *d.Verify }
func (d DecisionConfig) RecoverOn() bool { return d.On() && enabled(d.Recover) }
func (d DecisionConfig) InduceOn() bool  { return d.On() && enabled(d.Induce) }

// CostConfig turns token counts into money. Tracking is on by default
// because it costs nothing — every provider already reports the counts, and
// a spend you cannot see is one you find out about on an invoice. Prices are
// fetched from the model catalog and cached; an entry here overrides one for
// a model the catalog does not carry (a private endpoint, a negotiated rate).
type CostConfig struct {
	Track        bool             `json:"track"`
	Budget       BudgetConfig     `json:"budget"`
	Prices       map[string]Price `json:"prices,omitempty"` // model id -> USD per million tokens
	PricesURL    string           `json:"prices_url,omitempty"`
	RefreshHours int              `json:"refresh_hours"`
}

// Home returns $FACTOR_HOME or ~/.factor.
func Home() string {
	if h := os.Getenv("FACTOR_HOME"); h != "" {
		return expandHome(h)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".factor"
	}
	return filepath.Join(home, ".factor")
}

// DefaultPath returns the default config file location.
func DefaultPath() string { return filepath.Join(Home(), "config.json") }

// Default returns a fully populated configuration.
func Default() *Config {
	home := Home()
	return &Config{
		ConfigVersion: Version,
		Agent: AgentConfig{
			Workspace:          filepath.Join(home, "workspace"),
			MaxToolIterations:  20,
			MaxConcurrentTurns: 4,
			SummarizeAtPercent: 75,
			MaxContextTokens:   48000,
			KeepRecentMessages: 8,
			LearnSkills:        true,
		},
		Trace: TraceConfig{Enabled: true, KeepDays: 14},
		Provider: ProviderConfig{
			Type:             "openrouter",
			Model:            "google/gemini-3.1-pro-preview",
			Reasoning:        ReasoningConfig{Effort: "xhigh"},
			MaxTokens:        16384,
			MaxRetries:       2,
			RetryBackoffSecs: 2,
		},
		Memory: MemoryConfig{
			Mode:          "sidecar",
			Command:       "smrti",
			AutoInstall:   true,
			MaxRSSMB:      DefaultMemoryMaxRSSMB(),
			KeepAlive:     true,
			Host:          "127.0.0.1",
			Port:          8420,
			DBPath:        filepath.Join(home, "memory.db"),
			Tenant:        "default",
			Space:         "main",
			SpaceStrategy: "origin",
			SystemSpace:   "system",
			SharedSpace:   "shared",
			GuestSpace:    "guest",
			Personality:   "balanced",
			RecallTopK:    5,
			// smrti never prunes a user-stated episode or belief — it pins
			// them at an LTI floor above the prune line — but their confidence
			// decays toward zero forever. A floor near the 0.5 an atom is born
			// with therefore makes recall lose facts smrti is still storing.
			RecallMinConfidence: 0.05,
			QueryContextMsgs:    5,
			QueryMaxChars:       500,
			InjectMaxChars:      500,
			// Confidence decays once per consolidation epoch, and smrti's
			// personality presets are tuned per epoch, not per hour, so this
			// interval is the real decay rate. At 60s a belief born at 0.5
			// falls under a 0.1 floor within hours on every preset.
			ReflectIntervalSecs: 3600,
			IgnorePatterns:      []string{"^HEARTBEAT_OK$", "^# Heartbeat"},
			StartupTimeoutSecs:  90,
			RequestTimeoutSecs:  DefaultMemoryRequestTimeoutSecs,
			RecallTimeoutSecs:   DefaultMemoryRecallTimeoutSecs,
		},
		MCP: MCPConfig{Servers: map[string]MCPServer{}},
		Tools: ToolsConfig{
			RestrictToWorkspace: true,
			ExecTimeoutSecs:     120,
			EnableDenyPatterns:  true,
			AllowInstall:        true,
		},
		Browser: BrowserConfig{
			Enabled:     true,
			Engine:      "auto",
			UserDataDir: filepath.Join(home, "browser"),
			Camofox:     CamofoxConfig{Port: 9377},
		},
		Heartbeat: HeartbeatConfig{Enabled: true, IntervalMinutes: 30},
		Cron:      CronConfig{JobTimeoutMinutes: 30},
		Gateway:   GatewayConfig{Host: "127.0.0.1", Port: 8720},
		Upgrade:   UpgradeConfig{Check: true, CheckIntervalHours: 24},
		Cost:      CostConfig{Track: true, Budget: BudgetConfig{Period: "month"}, RefreshHours: 24},
		Decision: DecisionConfig{
			Mode:          "active",
			TimeoutMS:     4000,
			MinConfidence: 0.6,
			CacheEntries:  512,
		},
		Swarm:       SwarmConfig{Enabled: true, RemoteTasks: 1, RemoteQueue: 1, MemberDailyUSD: 1},
		Connections: ConnectionsConfig{Enabled: true, MaxDays: 30, DailyUSD: 1, Redact: true, LogDays: 90, Direct: true},
	}
}

// Load reads the config file (DefaultPath when path is empty), overlays it on
// defaults, then applies FACTOR_* environment overrides.
func Load(path string) (*Config, error) {
	cfg, err := loadFile(path)
	if err != nil {
		return nil, err
	}
	if err := env.Parse(cfg); err != nil {
		return nil, fmt.Errorf("env overrides: %w", err)
	}
	cfg.normalize()
	return cfg, nil
}

// loadFile reads defaults + file WITHOUT env overrides — the form safe to
// write back to disk (env secrets must never be persisted).
func loadFile(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath()
	}
	cfg := Default()
	cfg.path = path
	data, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		// defaults only
	case err != nil:
		return nil, fmt.Errorf("read config: %w", err)
	default:
		// Windows PowerShell and Notepad's "UTF-8 with BOM" open the file
		// with a byte order mark, which a JSON parser may skip and Go's
		// does not: the config refused to load over three invisible bytes.
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		cfg.source = data
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	return cfg, nil
}

var fileMu sync.Mutex

// Update atomically load-modifies-saves the config FILE. The live in-memory
// Config is deliberately immutable after startup (concurrent turns read it
// lock-free); durable changes go through here, and the gateway's Watch is
// what turns the saved file back into running state — by reloading the
// process, not by mutating what concurrent readers hold.
func Update(path string, fn func(*Config) error) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	cfg, err := loadFile(path)
	if err != nil {
		return err
	}
	if err := fn(cfg); err != nil {
		return err
	}
	return cfg.Save()
}

// ReadFile returns a fresh file-backed copy (no env overlay), for
// introspection consistent with what Update sees.
func ReadFile(path string) (*Config, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	return loadFile(path)
}

// Path returns where this config was loaded from (or will be saved to).
func (c *Config) Path() string {
	if c.path == "" {
		return DefaultPath()
	}
	return c.path
}

// Save writes the config as indented JSON, creating parent directories.
func (c *Config) Save() error {
	path := c.Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return robustio.Rename(tmp, path)
}

// ApplyLogLevel installs log_level process-wide. It moves the default
// handler's threshold rather than replacing the handler, so the log keeps the
// format every other line is already written in — and so Factor's slog.Debug
// calls, which Go's default drops on the floor, become reachable at all.
// An unrecognized name is reported and left at info rather than silencing the
// log over a typo.
func (c *Config) ApplyLogLevel() {
	level, err := parseLogLevel(c.LogLevel)
	if err != nil {
		slog.Warn("keeping the log at info", "error", err)
	}
	slog.SetLogLoggerLevel(level)
}

func parseLogLevel(name string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("unknown log_level %q (want debug, info, warn, or error)", name)
	}
}

func (c *Config) normalize() {
	c.Agent.Workspace = expandHome(c.Agent.Workspace)
	c.Memory.DBPath = expandHome(c.Memory.DBPath)
	if c.Agent.MaxToolIterations <= 0 {
		c.Agent.MaxToolIterations = 20
	}
	if c.Agent.MaxConcurrentTurns <= 0 {
		c.Agent.MaxConcurrentTurns = 4
	}
	if c.Provider.MaxTokens <= 0 {
		c.Provider.MaxTokens = 16384
	}
	if c.Memory.MaxRSSMB == 0 {
		c.Memory.MaxRSSMB = DefaultMemoryMaxRSSMB()
	}
	if c.Memory.RequestTimeoutSecs <= 0 {
		c.Memory.RequestTimeoutSecs = DefaultMemoryRequestTimeoutSecs
	}
	if c.Memory.RecallTimeoutSecs <= 0 {
		c.Memory.RecallTimeoutSecs = DefaultMemoryRecallTimeoutSecs
	}
	if c.Browser.Engine == "" {
		c.Browser.Engine = "auto"
	}
	if c.Browser.Camofox.Port <= 0 {
		c.Browser.Camofox.Port = 9377
	}
	if c.Cost.RefreshHours <= 0 {
		c.Cost.RefreshHours = 24
	}
	if c.Swarm.RemoteTasks <= 0 {
		c.Swarm.RemoteTasks = 1
	}
	if c.Swarm.RemoteQueue < 0 {
		c.Swarm.RemoteQueue = 0
	}
	if c.Connections.MaxDays <= 0 {
		c.Connections.MaxDays = 30
	}
	if c.Connections.LogDays <= 0 {
		c.Connections.LogDays = 90
	}
	switch c.Cost.Budget.Period {
	case "day", "month", "total":
	default:
		c.Cost.Budget.Period = "month"
	}
	switch c.Decision.Mode {
	case "shadow", "active", "off":
	default:
		c.Decision.Mode = "active"
	}
	switch c.Decision.Engine = strings.ToLower(strings.TrimSpace(c.Decision.Engine)); c.Decision.Engine {
	case "laya", "student":
	default:
		c.Decision.Engine = "auto"
	}
	if c.Decision.CacheEntries < 0 {
		c.Decision.CacheEntries = 0
	}
	if c.Decision.TimeoutMS <= 0 {
		c.Decision.TimeoutMS = 4000
	}
	if c.Decision.MinConfidence <= 0 || c.Decision.MinConfidence > 1 {
		c.Decision.MinConfidence = 0.6
	}
}

// minSecretLen is the floor for treating a configured value as a secret.
// Filtering is a blind string replacement, so a one- or two-character "key"
// would rewrite ordinary text wherever it appeared — "1.0k tokens" becoming
// "1.0[redacted]". Nothing that authenticates anything is this short.
const minSecretLen = 8

// SecretValues returns every configured secret worth filtering out of output.
func (c *Config) SecretValues() []string {
	secrets := []string{c.Provider.APIKey, c.Memory.APIKey, c.Memory.ExtractAPIKey}
	minted.mu.Lock()
	secrets = append(secrets, minted.values...)
	minted.mu.Unlock()
	for _, f := range c.Provider.Fallbacks {
		secrets = append(secrets, f.APIKey)
	}
	for _, raw := range c.Channels {
		secrets = append(secrets, rawSecretValues(raw)...)
	}
	for _, srv := range c.MCP.Servers {
		for _, v := range srv.Env {
			secrets = append(secrets, v)
		}
	}
	out := secrets[:0]
	for _, s := range secrets {
		if len(s) >= minSecretLen {
			out = append(out, s)
		}
	}
	return out
}

// minted holds the secrets this process made rather than read: the boot
// tokens it hands its own children. They are in no file, yet a child's
// environment is one read of /proc away from a tool result.
var minted struct {
	mu     sync.Mutex
	values []string
}

// AddSecret makes FilterSecrets hide a secret minted at runtime.
func AddSecret(s string) {
	minted.mu.Lock()
	defer minted.mu.Unlock()
	minted.values = append(minted.values, s)
}

// FilterSecrets replaces occurrences of secret values in s with a placeholder.
func (c *Config) FilterSecrets(s string) string {
	for _, secret := range c.SecretValues() {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	return s
}

var secretKeyRe = []string{"api_key", "apikey", "token", "secret", "password"}

func isSecretKey(key string) bool {
	k := strings.ToLower(key)
	for _, s := range secretKeyRe {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// RedactedMap returns the config as a generic map with secret-looking values masked.
func (c *Config) RedactedMap() (map[string]any, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	redactMap(m)
	return m, nil
}

func redactMap(m map[string]any) {
	for k, v := range m {
		switch val := v.(type) {
		case map[string]any:
			redactMap(val)
		case []any:
			for _, item := range val {
				if sub, ok := item.(map[string]any); ok {
					redactMap(sub)
				}
			}
		case string:
			if isSecretKey(k) && val != "" {
				m[k] = "[redacted]"
			}
		}
	}
}

func rawSecretValues(raw json.RawMessage) []string {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	var out []string
	for k, v := range m {
		if s, ok := v.(string); ok && isSecretKey(k) && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
		}
	}
	return p
}
