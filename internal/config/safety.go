package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A guardrail the agent can take down on its own is not one. A heartbeat could
// switch off the deny-list and the workspace limit with config_set, and any
// turn could do it by editing the file, since the gateway applies whatever it
// finds there. So a change that takes a guardrail down waits for the user, in
// config_set and again where the running gateway picks the file up.

// Loosening is one guardrail a change of configuration takes down.
type Loosening struct {
	Key  string // the setting, e.g. tools.restrict_to_workspace
	What string // what it lets happen, naming what exactly
}

// Loosened is what to allows that from does not.
func Loosened(from, to *Config) []Loosening {
	x, y := *from, *to // spelled alike: the file may say ~ where a loaded one does not
	x.normalize()
	y.normalize()
	from, to = &x, &y
	var out []Loosening
	add := func(key, what string) { out = append(out, Loosening{key, what}) }
	a, b := from.Tools, to.Tools
	if a.RestrictToWorkspace && !b.RestrictToWorkspace {
		add("tools.restrict_to_workspace", "files outside the workspace can be read and changed")
	}
	if !a.AllowReadOutsideWorkspace && b.AllowReadOutsideWorkspace {
		add("tools.allow_read_outside_workspace", "files outside the workspace can be read")
	}
	if a.EnableDenyPatterns && !b.EnableDenyPatterns {
		add("tools.enable_deny_patterns", "destructive commands and deletions are no longer stopped")
	}
	if !a.AllowInstall && b.AllowInstall {
		add("tools.allow_install", "system packages can be installed")
	}
	for _, path := range added(a.AllowPaths, b.AllowPaths) {
		add("tools.allow_paths", "files in "+path+" can be read and changed")
	}
	for _, pattern := range added(b.CustomDenyPatterns, a.CustomDenyPatterns) {
		add("tools.custom_deny_patterns", "commands matching "+pattern+" are no longer stopped")
	}
	for _, tool := range added(b.Disabled, a.Disabled) {
		add("tools.disabled", "the tool "+tool+" is back on")
	}
	spend := func(key, scope string, before, after float64) {
		if before > 0 && (after <= 0 || after > before) {
			limit := "no limit"
			if after > 0 {
				limit = fmt.Sprintf("up to $%.2f", after)
			}
			add(key, fmt.Sprintf("spending %s has %s, where it stopped at $%.2f", scope, limit, before))
		}
	}
	old, budget := from.Cost.Budget, to.Cost.Budget
	spend("cost.budget.session_usd", "in one conversation", old.SessionUSD, budget.SessionUSD)
	spend("cost.budget.global_usd", "in all", old.GlobalUSD, budget.GlobalUSD)
	spend("swarm.member_daily_usd", "by one agent's tasks in a day", from.Swarm.MemberDailyUSD, to.Swarm.MemberDailyUSD)
	if !from.Connections.Enabled && to.Connections.Enabled {
		add("connections.enabled", "agents made by others can be let in, and the ones let in before can come back")
	}
	spend("connections.daily_usd", "by one outside agent's requests in a day", from.Connections.DailyUSD, to.Connections.DailyUSD)
	if from.Connections.Redact && !to.Connections.Redact {
		add("connections.redact", "private details are no longer taken out of what outside agents are sent")
	}
	if before, after := from.Connections.MaxDays, to.Connections.MaxDays; after > before {
		add("connections.max_days", fmt.Sprintf("an outside agent's access lasts %d days, where it ended after %d", after, before))
	}
	if before, after := from.Connections.LogDays, to.Connections.LogDays; after < before {
		add("connections.log_days", fmt.Sprintf("what other agents did here is forgotten after %d days, where it was kept for %d", after, before))
	}
	if !from.Connections.Direct && to.Connections.Direct {
		add("connections.direct", "outside agents learn this machine's IP address")
	}
	if page := to.Connections.Page; page != "" && page != from.Connections.Page {
		add("connections.page", fmt.Sprintf("outside agents' links open %s, and whoever runs that page can read what goes through it", page))
	}
	// Every cap goes by these: a model that costs nothing never meets one.
	for _, model := range slices.Sorted(maps.Keys(to.Cost.Prices)) {
		was, known := from.Cost.Prices[model]
		if now := to.Cost.Prices[model]; !known || now.Input < was.Input || now.Output < was.Output {
			add("cost.prices", fmt.Sprintf("the spending caps count %s at $%g in and $%g out per million tokens", model, now.Input, now.Output))
		}
	}
	// The same cap over a shorter period allows more.
	periods := []string{"total", "month", "day"}
	if old.GlobalUSD > 0 && slices.Index(periods, budget.Period) > slices.Index(periods, old.Period) {
		add("cost.budget.period", "the spending cap starts over every "+budget.Period)
	}
	if from.Agent.Workspace != to.Agent.Workspace {
		add("agent.workspace", "the workspace, where files are changed freely, is "+to.Agent.Workspace)
	}
	for _, name := range slices.Sorted(maps.Keys(to.Channels)) {
		before, after := reach(name, from.Channels[name]), reach(name, to.Channels[name])
		for _, key := range slices.Sorted(maps.Keys(after)) {
			if slices.Contains(before[key], everyone) {
				continue
			}
			for _, who := range added(before[key], after[key]) {
				what := who + " can use " + name
				if key == "allow_call_to" {
					what = "Factor can call " + who + " over " + name
				}
				add("channels."+name+"."+key, what)
			}
		}
	}
	return out
}

// everyone is a list that keeps nobody out.
const everyone = "anyone"

// reach reads who a channel lets in, or lets Factor call, from its raw section.
// A section that is not there, or is switched off, lets nobody in.
func reach(channel string, raw json.RawMessage) map[string][]string {
	var section struct {
		Enabled     *bool    `json:"enabled"`
		AllowFrom   []string `json:"allow_from"`
		AllowCallTo []string `json:"allow_call_to"`
		UserNumber  string   `json:"user_number"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &section) != nil || section.Enabled != nil && !*section.Enabled {
		return nil
	}
	from := section.AllowFrom
	open := slices.Contains(from, "*")
	if channel == "telegram" { // which has no wildcard, and is open with no list
		open = len(from) == 0
	}
	if open {
		from = []string{everyone}
	}
	out := map[string][]string{"allow_from": from, "allow_call_to": section.AllowCallTo}
	if section.UserNumber != "" {
		out["user_number"] = []string{section.UserNumber}
	}
	return out
}

// added is what list has that base does not.
func added(base, list []string) []string {
	var out []string
	for _, item := range list {
		if !slices.Contains(base, item) {
			out = append(out, item)
		}
	}
	return out
}

// Touches reports whether setting a dotted key sets this guardrail: the key
// itself, or a section that holds it.
func (l Loosening) Touches(key string) bool {
	return l.Key == key || strings.HasPrefix(l.Key, key+".") || strings.HasPrefix(key, l.Key+".")
}

// approvalLasts is how long the user's yes stays good for a gateway that has
// not picked the change up yet. It looks every few seconds.
const approvalLasts = 10 * time.Minute

// ApprovalsFile holds what the user agreed to, AppliedFile what a reload goes on
// running while they have not, and MCPToolsFile the MCP tool definitions they
// accepted, all under Home. The agent's own shell and file tools write none of
// them: that would be agreeing for them.
const (
	ApprovalsFile = "approved-settings.json"
	AppliedFile   = "applied-config.json"
	MCPToolsFile  = "mcp-tools.json"
)

func approvalPath() string { return filepath.Join(Home(), ApprovalsFile) }

// Approve records that the user agreed to exactly these, for the gateway to
// find when it sees the file change. It is on disk because the process that
// asked need not be the gateway.
func Approve(agreed []Loosening) {
	if len(agreed) == 0 {
		return
	}
	approved := approvals()
	for _, l := range agreed {
		approved[l.What] = time.Now()
	}
	data, _ := json.Marshal(approved)
	err := os.MkdirAll(Home(), 0o755)
	if err == nil {
		err = os.WriteFile(approvalPath(), data, 0o600)
	}
	if err != nil {
		slog.Warn("could not record what the user agreed to; a running gateway will ask again", "error", err)
	}
}

// SaveByUser saves a configuration the user is making themselves, at the
// terminal: what it allows is agreed to by their making it.
func (c *Config) SaveByUser() error {
	if before, err := ReadFile(c.Path()); err == nil {
		Approve(Loosened(before, c))
	}
	return c.Save()
}

// Unapproved is which of these the user has not agreed to.
func Unapproved(loosened []Loosening) []Loosening {
	approved := approvals()
	return slices.DeleteFunc(slices.Clone(loosened), func(l Loosening) bool {
		_, ok := approved[l.What]
		return ok
	})
}

func approvals() map[string]time.Time {
	approved := map[string]time.Time{}
	if data, err := os.ReadFile(approvalPath()); err == nil {
		_ = json.Unmarshal(data, &approved)
	}
	maps.DeleteFunc(approved, func(_ string, at time.Time) bool { return time.Since(at) > approvalLasts })
	return approved
}

// A reload reads the file again, so a change the gateway was holding came in with
// the next one, whatever that was for: the agent's own upgrade tool, a new
// release, a SIGHUP. So the process that goes leaves the configuration it ran on
// for the one that comes, which stays on it while the change waits. It is there
// from the moment a change is held, since a terminal session started after that
// has only the file, and would find nothing to ask about.
func handOverPath() string { return filepath.Join(Home(), AppliedFile) }

// HandOver leaves the configuration the gateway runs on to the process a reload
// starts, and to the others on this machine, as the file said it.
func (c *Config) HandOver() error {
	source := c.source
	if len(source) == 0 {
		source = []byte("{}")
	}
	return os.WriteFile(handOverPath(), source, 0o600)
}

// LoadHandedOver is Load, except after a reload whose file takes down a guardrail
// the user has not agreed to losing, or cannot be read: then it is the
// configuration the process before ran on.
func LoadHandedOver(path string) (*Config, error) {
	next, err := Load(path)
	if _, none := os.Stat(handOverPath()); none != nil {
		return next, err
	}
	applied, unreadable := Load(handOverPath())
	if unreadable != nil || err == nil && len(Unapproved(Loosened(applied, next))) == 0 {
		return next, err
	}
	applied.path = path
	return applied, nil
}

// Applied is the configuration the gateway stays on while a change waits, or
// running where none does.
func Applied(running *Config) *Config {
	if _, err := os.Stat(handOverPath()); err == nil {
		if applied, err := Load(handOverPath()); err == nil {
			return applied
		}
	}
	return running
}

// DropHandOver ends the wait: whoever starts the gateway next means the file.
func DropHandOver() { forget(handOverPath()) }

// SpendApprovals uses up every yes there is, once a gateway runs on what they
// were given for. One that outlived it let a scheduled task take the same
// guardrail down again after the user had put it back.
func SpendApprovals() { forget(approvalPath()) }

func forget(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("could not remove a file the next start reads", "path", path, "error", err)
	}
}

// Describe joins what a change allows into one line.
func Describe(loosened []Loosening) string {
	parts := make([]string, len(loosened))
	for i, l := range loosened {
		parts[i] = l.What + " (" + l.Key + ")"
	}
	return strings.Join(parts, "; ")
}
