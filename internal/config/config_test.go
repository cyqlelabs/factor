package config

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDefaultsWhenMissing(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.MaxToolIterations != 20 {
		t.Errorf("MaxToolIterations = %d, want 20", cfg.Agent.MaxToolIterations)
	}
	if !cfg.Tools.RestrictToWorkspace {
		t.Error("RestrictToWorkspace should default to true")
	}
	if cfg.Memory.Mode != "sidecar" {
		t.Errorf("Memory.Mode = %q, want sidecar", cfg.Memory.Mode)
	}
}

func TestLoadOverlayAndEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	path := filepath.Join(dir, "config.json")
	body := `{"provider":{"type":"anthropic","model":"claude-sonnet-5","api_key":"file-key"},"tools":{"restrict_to_workspace":false}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTOR_PROVIDER_API_KEY", "env-key")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider.Type != "anthropic" {
		t.Errorf("Type = %q", cfg.Provider.Type)
	}
	if cfg.Provider.APIKey != "env-key" {
		t.Errorf("env override lost: %q", cfg.Provider.APIKey)
	}
	if cfg.Tools.RestrictToWorkspace {
		t.Error("file override of restrict_to_workspace lost")
	}
	// untouched defaults survive the overlay
	if cfg.Memory.RecallTopK != 5 {
		t.Errorf("RecallTopK = %d", cfg.Memory.RecallTopK)
	}
}

// The swarm is on by default, and an explicit off in the file or the
// environment still turns it off.
func TestSwarmDefaultsOnAndTurnsOff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	path := filepath.Join(dir, "config.json")
	load := func(body string) bool {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Swarm.Enabled
	}
	if !load(`{}`) {
		t.Error("a config without a swarm section has the swarm off")
	}
	if load(`{"swarm":{"enabled":false}}`) {
		t.Error("swarm.enabled false in the file was ignored")
	}
	t.Setenv("FACTOR_SWARM_ENABLED", "false")
	if load(`{}`) {
		t.Error("FACTOR_SWARM_ENABLED=false was ignored")
	}
}

// Windows PowerShell writes UTF-8 with a byte order mark, and so does Notepad
// when asked to, so a config saved by either begins with one.
func TestLoadReadsAFileWithAByteOrderMark(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("\xef\xbb\xbf"+`{"provider":{"model":"bom-model"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider.Model != "bom-model" {
		t.Errorf("Model = %q", cfg.Provider.Model)
	}
}

// The extraction settings are what a small box tunes to keep smrti from
// loading a local model, so each one has to be reachable from the
// environment like the rest of the memory section.
func TestExtractSettingsHaveEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"memory":{"extract_mode":"hybrid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTOR_MEMORY_EXTRACT_MODE", "llm")
	t.Setenv("FACTOR_MEMORY_EXTRACT_URL", "https://extract.example/v1")
	t.Setenv("FACTOR_MEMORY_EXTRACT_MODEL", "google/gemini-3.1-flash-lite")
	t.Setenv("FACTOR_MEMORY_EXTRACT_API_KEY", "sk-extract")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.ExtractMode != "llm" {
		t.Errorf("ExtractMode = %q, want the env override to win over the file", cfg.Memory.ExtractMode)
	}
	if cfg.Memory.ExtractURL != "https://extract.example/v1" {
		t.Errorf("ExtractURL = %q", cfg.Memory.ExtractURL)
	}
	if cfg.Memory.ExtractModel != "google/gemini-3.1-flash-lite" {
		t.Errorf("ExtractModel = %q", cfg.Memory.ExtractModel)
	}
	if cfg.Memory.ExtractAPIKey != "sk-extract" {
		t.Errorf("ExtractAPIKey = %q", cfg.Memory.ExtractAPIKey)
	}
}

// A zero context window is not backfilled: it means auto — the model catalog
// answers at runtime, per model.
func TestContextWindowZeroSurvivesAsAuto(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	path := filepath.Join(dir, "config.json")
	body := `{"agent":{"context_window_tokens":0},"provider":{"max_tokens":2000}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.ContextWindowTokens != 0 {
		t.Errorf("ContextWindowTokens = %d, want 0 (auto)", cfg.Agent.ContextWindowTokens)
	}
}

func TestSecretsFilteringAndRedaction(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	cfg := Default()
	cfg.Provider.APIKey = "sk-super-secret"
	cfg.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(`{"token":"tg-token-value","allow_from":["1"]}`),
	}
	cfg.MCP.Servers = map[string]MCPServer{
		"gh": {Command: "gh-mcp", Env: map[string]string{"GH_TOKEN": "ghp_longtoken"}},
	}

	filtered := cfg.FilterSecrets("key is sk-super-secret and tg-token-value and ghp_longtoken")
	for _, leak := range []string{"sk-super-secret", "tg-token-value", "ghp_longtoken"} {
		if strings.Contains(filtered, leak) {
			t.Errorf("secret %q leaked: %s", leak, filtered)
		}
	}

	m, err := cfg.RedactedMap()
	if err != nil {
		t.Fatal(err)
	}
	prov := m["provider"].(map[string]any)
	if prov["api_key"] != "[redacted]" {
		t.Errorf("api_key not redacted: %v", prov["api_key"])
	}
	if prov["model"] == "[redacted]" {
		t.Error("model should not be redacted")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FACTOR_HOME", dir)
	cfg := Default()
	cfg.path = filepath.Join(dir, "config.json")
	cfg.Provider.Model = "test-model"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	re, err := Load(cfg.path)
	if err != nil {
		t.Fatal(err)
	}
	if re.Provider.Model != "test-model" {
		t.Errorf("round trip lost model: %q", re.Provider.Model)
	}
}

func TestEnsureWorkspace(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "workspace")
	if err := EnsureWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"AGENT.md", "SOUL.md", "USER.md", "HEARTBEAT.md", "skills", "sessions", "instructions"} {
		if _, err := os.Stat(filepath.Join(ws, p)); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
	// existing files are not overwritten
	custom := []byte("customized")
	if err := os.WriteFile(filepath.Join(ws, "AGENT.md"), custom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(ws, "AGENT.md"))
	if string(got) != "customized" {
		t.Error("EnsureWorkspace overwrote an existing file")
	}
}

func TestEnsureWorkspaceCarriesForwardDefaults(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "workspace")
	if err := EnsureWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	// a file left at any default this build superseded is brought forward
	soul := filepath.Join(ws, "SOUL.md")
	for i, old := range supersededTemplates["SOUL.md"] {
		if err := os.WriteFile(soul, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := EnsureWorkspace(ws); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(soul); string(got) != workspaceTemplates["SOUL.md"] {
			t.Errorf("superseded SOUL.md %d not carried forward: %q", i, got)
		}
	}
	// one the user rewrote is not, even when its name has superseded versions
	user := filepath.Join(ws, "USER.md")
	if err := os.WriteFile(user, []byte("# User\n\nNico, Buenos Aires.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// an unreadable path is left as it is rather than failing the boot
	if err := os.Remove(filepath.Join(ws, "HEARTBEAT.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ws, "HEARTBEAT.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := EnsureWorkspace(ws); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(user); string(got) != "# User\n\nNico, Buenos Aires.\n" {
		t.Errorf("edited USER.md was overwritten: %q", got)
	}
	if info, err := os.Stat(filepath.Join(ws, "HEARTBEAT.md")); err != nil || !info.IsDir() {
		t.Errorf("unreadable HEARTBEAT.md was not left alone: %v", err)
	}
}

func TestIsToolEnabled(t *testing.T) {
	tc := ToolsConfig{Disabled: []string{"exec"}}
	if tc.IsToolEnabled("exec") {
		t.Error("exec should be disabled")
	}
	if !tc.IsToolEnabled("read_file") {
		t.Error("read_file should be enabled")
	}
}

func TestCostStartsCountingButNeverCapping(t *testing.T) {
	cfg := Default()
	if !cfg.Cost.Track {
		t.Error("tracking is off by default, so the status bar starts blank")
	}
	if !cfg.Cost.Budget.Off() {
		t.Errorf("a cap was inherited rather than asked for: %+v", cfg.Cost.Budget)
	}
	if cfg.Cost.Budget.Period != "month" {
		t.Errorf("default period = %q", cfg.Cost.Budget.Period)
	}
	if got := (BudgetConfig{GlobalUSD: 5}); got.Off() {
		t.Error("a configured global cap reported itself off")
	}
}

func TestCostNormalizesWhatWasHandEdited(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(
		`{"cost":{"refresh_hours":0,"budget":{"period":"fortnight","session_usd":2}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cost.RefreshHours != 24 {
		t.Errorf("refresh hours = %d, want the default back", cfg.Cost.RefreshHours)
	}
	if cfg.Cost.Budget.Period != "month" {
		t.Errorf("period = %q, want an unknown one to fall back to month", cfg.Cost.Budget.Period)
	}
	if cfg.Cost.Budget.SessionUSD != 2 {
		t.Errorf("session cap = %v, want the one that was written", cfg.Cost.Budget.SessionUSD)
	}
}

func TestBudgetCapsCanComeFromTheEnvironment(t *testing.T) {
	t.Setenv("FACTOR_BUDGET_SESSION_USD", "1.25")
	t.Setenv("FACTOR_BUDGET_GLOBAL_USD", "40")
	cfg, err := Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cost.Budget.SessionUSD != 1.25 || cfg.Cost.Budget.GlobalUSD != 40 {
		t.Errorf("budget = %+v", cfg.Cost.Budget)
	}
}

// Go's default handler drops everything below info, which made every
// slog.Debug in Factor unreachable. log_level moves that threshold.
func TestApplyLogLevelReachesDebugAndKeepsTheFormat(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev); slog.SetLogLoggerLevel(slog.LevelInfo) })

	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	cfg := Default()
	cfg.ApplyLogLevel() // the default: debug stays out
	slog.Debug("quiet detail")
	if strings.Contains(out.String(), "quiet detail") {
		t.Error("debug printed at the default level")
	}

	cfg.LogLevel = "debug"
	cfg.ApplyLogLevel()
	slog.Debug("speaker scores", "scores", "roxana=0.81")
	if !strings.Contains(out.String(), "speaker scores") {
		t.Errorf("debug never reached the log: %q", out.String())
	}
	// The handler is not replaced, so every other line keeps its format.
	if !strings.Contains(out.String(), "DEBUG") {
		t.Errorf("the log lost its level prefix: %q", out.String())
	}

	// A typo leaves the log usable rather than silencing it.
	cfg.LogLevel = "verbose"
	cfg.ApplyLogLevel()
	slog.Info("still here")
	if !strings.Contains(out.String(), "still here") {
		t.Error("an unknown log_level silenced the log")
	}
}

// The ceiling is a fact about the machine. A flat value sized for a 3.5 GB
// box was restarting a 1743 MB engine on a 64 GB desktop with 39 GB free,
// where the restarts cost more than the leak did.
func TestTheMemoryCeilingFollowsTheMachine(t *testing.T) {
	saved := totalMemoryMB
	t.Cleanup(func() { totalMemoryMB = saved })

	for _, tc := range []struct {
		name  string
		total int
		want  int
	}{
		{"unreadable falls back to the floor", 0, MinMemoryMaxRSSMB},
		{"the live 3.5 GB box keeps the floor", 3535, MinMemoryMaxRSSMB},
		{"a small VPS keeps the floor", 2048, MinMemoryMaxRSSMB},
		{"6 GB is still under the floor", 6144, MinMemoryMaxRSSMB},
		{"8 GB takes its own quarter, just above the floor", 8192, 2048},
		{"16 GB takes its quarter", 16384, 4096},
		{"a 64 GB desktop is capped", 64180, MaxMemoryMaxRSSMB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			totalMemoryMB = func() int { return tc.total }
			if got := DefaultMemoryMaxRSSMB(); got != tc.want {
				t.Errorf("DefaultMemoryMaxRSSMB() = %d MB on a %d MB machine, want %d", got, tc.total, tc.want)
			}
		})
	}

	// The bounds themselves have to stay the right way round, and the floor
	// has to stay what every box used to get — raising it silently would give
	// a small machine a ceiling it cannot afford.
	if MinMemoryMaxRSSMB != 1536 || MaxMemoryMaxRSSMB <= MinMemoryMaxRSSMB {
		t.Errorf("bounds = [%d, %d]", MinMemoryMaxRSSMB, MaxMemoryMaxRSSMB)
	}
}

func TestProviderStreamsUnlessSwitchedOff(t *testing.T) {
	off := false
	if !(ProviderConfig{}).Streams() {
		t.Error("streaming is the default")
	}
	if (ProviderConfig{Stream: &off}).Streams() {
		t.Error("stream: false must switch it off")
	}
}
