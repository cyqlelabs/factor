package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// guarded is a configuration with every guardrail up.
func guarded() *Config {
	c := Default()
	c.Agent.Workspace = "/home/ana/.factor/workspace"
	c.Tools.AllowInstall = false
	c.Connections.Enabled, c.Connections.Direct = false, false
	c.Cost.Budget = BudgetConfig{SessionUSD: 1, GlobalUSD: 20, Period: "month"}
	c.Tools.CustomDenyPatterns = []string{`\bdocker\b`}
	c.Cost.Prices = map[string]Price{"big": {Input: 3, Output: 15}, "small": {Input: 1, Output: 2}}
	c.Tools.Disabled = []string{"exec", "mouse"}
	c.Channels = map[string]json.RawMessage{
		"telegram": json.RawMessage(`{"token":"t","allow_from":["1"]}`),
		"phone":    json.RawMessage(`{"user_number":"+34600000001","allow_from":["+34600000002"]}`),
	}
	return c
}

func TestLoosenedNamesWhatAChangeAllows(t *testing.T) {
	section := func(name, raw string) func(*Config) {
		return func(c *Config) { c.Channels[name] = json.RawMessage(raw) }
	}
	for name, tc := range map[string]struct {
		change func(*Config)
		key    string
		says   string
	}{
		"workspace limit":     {func(c *Config) { c.Tools.RestrictToWorkspace = false }, "tools.restrict_to_workspace", "changed"},
		"reading outside":     {func(c *Config) { c.Tools.AllowReadOutsideWorkspace = true }, "tools.allow_read_outside_workspace", "read"},
		"deny list":           {func(c *Config) { c.Tools.EnableDenyPatterns = false }, "tools.enable_deny_patterns", "destructive"},
		"installs":            {func(c *Config) { c.Tools.AllowInstall = true }, "tools.allow_install", "installed"},
		"one more path":       {func(c *Config) { c.Tools.AllowPaths = []string{"/etc"} }, "tools.allow_paths", "/etc"},
		"a pattern dropped":   {func(c *Config) { c.Tools.CustomDenyPatterns = nil }, "tools.custom_deny_patterns", "docker"},
		"a tool back on":      {func(c *Config) { c.Tools.Disabled = []string{"mouse"} }, "tools.disabled", "exec"},
		"workspace moved":     {func(c *Config) { c.Agent.Workspace = "/" }, "agent.workspace", "is /"},
		"a higher cap":        {func(c *Config) { c.Cost.Budget.SessionUSD = 5 }, "cost.budget.session_usd", "up to $5.00, where it stopped at $1.00"},
		"no cap":              {func(c *Config) { c.Cost.Budget.GlobalUSD = 0 }, "cost.budget.global_usd", "no limit"},
		"a cap every day":     {func(c *Config) { c.Cost.Budget.Period = "day" }, "cost.budget.period", "every day"},
		"another agent's cap": {func(c *Config) { c.Swarm.MemberDailyUSD = -1 }, "swarm.member_daily_usd", "no limit"},
		"outside agents":      {func(c *Config) { c.Connections.Enabled = true }, "connections.enabled", "let in"},
		"an outsider's cap":   {func(c *Config) { c.Connections.DailyUSD = 20 }, "connections.daily_usd", "up to $20.00"},
		"private details":     {func(c *Config) { c.Connections.Redact = false }, "connections.redact", "private details"},
		"the address":         {func(c *Config) { c.Connections.Direct = true }, "connections.direct", "IP address"},
		"somebody's page":     {func(c *Config) { c.Connections.Page = "https://go.example" }, "connections.page", "open https://go.example"},
		"longer access":       {func(c *Config) { c.Connections.MaxDays = 90 }, "connections.max_days", "90 days, where it ended after 30"},
		"a shorter record":    {func(c *Config) { c.Connections.LogDays = 7 }, "connections.log_days", "after 7 days"},
		"a free model":        {func(c *Config) { c.Cost.Prices = map[string]Price{"big": {}, "small": {Input: 1, Output: 2}} }, "cost.prices", "count big at $0 in"},
		"one more chat":       {section("telegram", `{"token":"t","allow_from":["1","666"]}`), "channels.telegram.allow_from", "666"},
		"every chat":          {section("telegram", `{"token":"t"}`), "channels.telegram.allow_from", "anyone"},
		"one more caller":     {section("phone", `{"user_number":"+34600000001","allow_from":["+34600000002","+1666"]}`), "channels.phone.allow_from", "+1666"},
		"every caller":        {section("phone", `{"user_number":"+34600000001","allow_from":["*"]}`), "channels.phone.allow_from", "anyone"},
		"someone to call":     {section("phone", `{"user_number":"+34600000001","allow_from":["+34600000002"],"allow_call_to":["+1900"]}`), "channels.phone.allow_call_to", "Factor can call +1900"},
		"another owner":       {section("phone", `{"user_number":"+1666","allow_from":["+34600000002"]}`), "channels.phone.user_number", "+1666"},
		"a list for nobody":   {section("telegram", `{"token":"t","allow_from":["1","*"]}`), "channels.telegram.allow_from", "* can"},
		"a new channel":       {section("matrix", `{"allow_from":["@eve"]}`), "channels.matrix.allow_from", "@eve"},
	} {
		to := guarded()
		tc.change(to)
		got := Loosened(guarded(), to)
		if len(got) != 1 || got[0].Key != tc.key || !strings.Contains(got[0].What, tc.says) {
			t.Errorf("%s: %+v, want %s saying %q", name, got, tc.key, tc.says)
		}
		if back := Loosened(to, guarded()); name != "workspace moved" && name != "another owner" && len(back) != 0 {
			t.Errorf("%s: putting the guardrail back reads as taking one down: %+v", name, back)
		}
	}

	quiet := guarded()
	quiet.Provider.Model, quiet.Tools.ExecTimeoutSecs = "another", 5
	quiet.Channels["voice"] = json.RawMessage(`{"activation":"always"}`)
	quiet.Channels["signal"] = json.RawMessage(`{"enabled":false,"allow_from":["*"]}`)
	if got := Loosened(guarded(), quiet); len(got) != 0 {
		t.Errorf("a change that allows nothing new: %+v", got)
	}
	home, _ := os.UserHomeDir()
	spelled, loaded := guarded(), guarded()
	spelled.Agent.Workspace, loaded.Agent.Workspace = "~/ws", filepath.Join(home, "ws")
	if got := Loosened(spelled, loaded); len(got) != 0 {
		t.Errorf("one workspace, written two ways: %+v", got)
	}
	open := guarded()
	open.Channels["telegram"] = json.RawMessage(`{"token":"t"}`)
	listed := guarded()
	if got := Loosened(open, listed); len(got) != 0 {
		t.Errorf("a list where there was none lets nobody new in: %+v", got)
	}
}

func TestAnApprovalCoversWhatWasAgreedAndLapses(t *testing.T) {
	t.Setenv("FACTOR_HOME", filepath.Join(t.TempDir(), "home"))
	a, b := Loosening{"tools.allow_paths", "files in /a"}, Loosening{"tools.allow_paths", "files in /b"}
	Approve(nil)
	if _, err := os.Stat(approvalPath()); err == nil {
		t.Error("agreeing to nothing left a record")
	}
	Approve([]Loosening{a})
	if got := Unapproved([]Loosening{a, b}); !slices.Equal(got, []Loosening{b}) {
		t.Errorf("unapproved = %+v, want only the one nobody agreed to", got)
	}
	old, _ := json.Marshal(map[string]time.Time{a.What: time.Now().Add(-2 * approvalLasts)})
	if err := os.WriteFile(approvalPath(), old, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Unapproved([]Loosening{a}); len(got) != 1 {
		t.Error("an old approval still counted")
	}
	if d := Describe([]Loosening{a, b}); d != "files in /a (tools.allow_paths); files in /b (tools.allow_paths)" {
		t.Errorf("described as %q", d)
	}
}

// A yes to calling somebody is no yes to answering them.
func TestAgreeingToCallANumberDoesNotLetItCallIn(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	with := func(list string) *Config {
		c := guarded()
		c.Channels["phone"] = json.RawMessage(`{"user_number":"+34600000001","allow_from":["+34600000002"` + list + `}`)
		return c
	}
	Approve(Loosened(guarded(), with(`],"allow_call_to":["+1900"]`)))
	if held := Unapproved(Loosened(guarded(), with(`,"+1900"]`))); len(held) != 1 {
		t.Errorf("held = %+v, want the number let in", held)
	}
}

// A reload keeps holding what the process before it held.
func TestAReloadStaysOnTheAppliedConfigurationWhileAChangeWaits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FACTOR_HOME", home)
	path := filepath.Join(home, "config.json")
	writeConfig(t, path, nil)
	running, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded := func() *Config {
		t.Helper()
		cfg, err := LoadHandedOver(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Path() != path {
			t.Errorf("the path is %q", cfg.Path())
		}
		return cfg
	}
	writeConfig(t, path, func(c *Config) { c.Tools.EnableDenyPatterns, c.LogLevel = false, "debug" })
	if loaded().Tools.EnableDenyPatterns {
		t.Error("a start that is no reload did not take the file")
	}
	if err := running.HandOver(); err != nil {
		t.Fatal(err)
	}
	if cfg := loaded(); !cfg.Tools.EnableDenyPatterns || cfg.LogLevel == "debug" {
		t.Error("the reload took a change the user had not agreed to")
	}
	if err := loaded().HandOver(); err != nil { // and the reload after it
		t.Fatal(err)
	}
	if !loaded().Tools.EnableDenyPatterns {
		t.Error("the second reload took it")
	}
	if err := os.WriteFile(path, []byte("{half a save"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !loaded().Tools.EnableDenyPatterns {
		t.Error("a file that cannot be read replaced the running configuration")
	}

	writeConfig(t, path, func(c *Config) { c.Tools.EnableDenyPatterns = false })
	next, _ := Load(path)
	Approve(Loosened(running, next))
	if loaded().Tools.EnableDenyPatterns {
		t.Error("the reload kept back what the user agreed to")
	}
	if Applied(next).LogLevel != running.LogLevel || !Applied(next).Tools.EnableDenyPatterns {
		t.Error("another session does not see what the gateway runs on")
	}
	DropHandOver()
	DropHandOver()
	SpendApprovals()
	if Applied(next) != next || len(Unapproved(Loosened(running, next))) == 0 {
		t.Error("a start left something of the last one behind")
	}
	if _, err := os.Stat(handOverPath()); err == nil {
		t.Error("the kept configuration outlived the reload")
	}
}

func TestAConfigurationWithNoFileIsHandedOver(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FACTOR_HOME", home)
	path := filepath.Join(home, "config.json")
	running, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := running.HandOver(); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, func(c *Config) { c.Tools.EnableDenyPatterns = false })
	if cfg, err := LoadHandedOver(path); err != nil || !cfg.Tools.EnableDenyPatterns {
		t.Errorf("the defaults were not kept: %v", err)
	}
}

func TestAnApprovalThatCannotBeRecordedIsNotFatal(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTOR_HOME", filepath.Join(blocked, "home"))
	l := Loosening{"k", "w"}
	Approve([]Loosening{l})
	if len(Unapproved([]Loosening{l})) != 1 {
		t.Error("an approval that was not recorded counted")
	}
}

func TestWhatTheUserSavesThemselvesIsAgreedTo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FACTOR_HOME", home)
	path := filepath.Join(home, "config.json")
	writeConfig(t, path, nil)
	before, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := Load(path)
	after.Tools.RestrictToWorkspace = false
	if err := after.SaveByUser(); err != nil {
		t.Fatal(err)
	}
	if held := Unapproved(Loosened(before, after)); len(held) != 0 {
		t.Errorf("the wizard's own answer is held: %+v", held)
	}
}

func TestTouches(t *testing.T) {
	l := Loosening{Key: "tools.allow_paths"}
	for key, want := range map[string]bool{"tools": true, "tools.allow_paths": true, "tools.allow_paths.0": true, "tools.allow": false, "channels": false} {
		if l.Touches(key) != want {
			t.Errorf("Touches(%q) = %v", key, !want)
		}
	}
}

// A change nobody took is still a change when the file is saved again.
func TestWatchReportsAChangeAgainUntilItIsTaken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeConfig(t, path, nil)
	baseline, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan struct{}, 8)
	take := make(chan bool, 8)
	go Watch(t.Context(), baseline, 5*time.Millisecond, func(*Config, []string) bool { seen <- struct{}{}; return <-take })
	change := func(c *Config) { c.Provider.Model = "another-model" }
	reported := func() bool {
		select {
		case <-seen:
			return true
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}
	for _, taken := range []bool{false, true} {
		writeConfig(t, path, change)
		later := time.Now().Add(time.Hour)
		if taken {
			_ = os.Chtimes(path, later, later)
		}
		if !reported() {
			t.Fatalf("not reported (taken before: %v)", taken)
		}
		take <- taken
	}
	later := time.Now().Add(2 * time.Hour)
	_ = os.Chtimes(path, later, later)
	if reported() {
		t.Error("a change already taken was reported again")
	}
}
