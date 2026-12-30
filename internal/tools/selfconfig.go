package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/proxy"
)

// NewConfigTools lets the agent inspect and modify its own configuration.
// Both tools operate on the config FILE (the live in-memory config is
// immutable while running): reads are secret-redacted, writes are
// schema-validated and persisted atomically. A running gateway watches the
// file and reloads itself to apply what changed; a plain chat session picks
// the change up on its next start.
func NewConfigTools(cfg *config.Config, agreements *Agreements) []Tool {
	path := cfg.Path()
	return []Tool{
		&configGetTool{path: path},
		&configSetTool{path: path, running: cfg, agreements: agreements},
	}
}

type configGetTool struct {
	ReadOnly
	path string
}

func (t *configGetTool) Name() string { return "config_get" }
func (t *configGetTool) Description() string {
	return "Read Factor's configuration file (secrets are redacted). Optional dotted key, e.g. 'provider.model' or 'tools.disabled'; omit for the full config."
}
func (t *configGetTool) Parameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"key": map[string]any{"type": "string", "description": "Dotted path such as provider.model; omit to return the whole config"}},
	}
}
func (t *configGetTool) Execute(_ context.Context, args map[string]any) *Result {
	cfg, err := config.ReadFile(t.path)
	if err != nil {
		return Errorf("%v", err)
	}
	val, err := cfg.Get(StringArg(args, "key"))
	if err != nil {
		return Errorf("%v", err)
	}
	data, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return Errorf("%v", err)
	}
	return Text(string(data))
}

type configSetTool struct {
	path string
	// running is what this process loaded. A change is measured against what the
	// gateway runs on, or this where there is none, along with the file: another
	// turn may have written to the file since.
	running    *config.Config
	agreements *Agreements
}

func (t *configSetTool) Name() string { return "config_set" }
func (t *configSetTool) Description() string {
	return "Set one configuration value by dotted key (e.g. key='heartbeat.interval_minutes', value=15) and persist it to the config file. Under the gateway it applies once this turn is over — the daemon reloads itself between turns — so what depends on the new value waits for the next turn; a plain chat session applies it on the next start. Confirm with the user before changing provider credentials. A proxy address is probed before it is saved, and is never changed from a heartbeat; neither is tools.disabled, which is the user's decision. A change that takes down a guardrail waits for the user's yes. MCP servers are added with mcp_add."
}
func (t *configSetTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"key":   map[string]any{"type": "string", "description": "Dotted path such as heartbeat.interval_minutes; read it with config_get first if unsure it exists"},
			"value": map[string]any{"description": "New value (any JSON type)"},
		},
		"required": []any{"key", "value"},
	}
}
func (t *configSetTool) Execute(ctx context.Context, args map[string]any) *Result {
	key := StringArg(args, "key")
	// Every provider call goes through the proxy, so a turn nobody is
	// watching may not move it, and no turn may point it at an address that
	// will not carry a request (proxy.Check has the incident).
	touchesProxy := key == "proxy" || strings.HasPrefix(key, "proxy.")
	if touchesProxy && ToolContextFrom(ctx).Channel == "system" {
		return Errorf("the proxy is not changed from a heartbeat; ask for it in a conversation")
	}
	// Which tools exist is the user's decision. A heartbeat judging a tool
	// from an hour of its own calls has switched off config_get for refusing
	// a key that did not exist — its own mistake, read back as the tool's.
	if (key == "tools" || key == "tools.disabled") && ToolContextFrom(ctx).Channel == "system" {
		return Errorf("tools are not disabled from a heartbeat; tell the user which one and why, and let them decide")
	}
	err := config.Update(t.path, func(cfg *config.Config) error {
		before := *cfg
		if err := cfg.Set(key, args["value"]); err != nil {
			return err
		}
		if err := newServer(before.MCP.Servers, cfg.MCP.Servers); err != nil {
			return err
		}
		if touchesProxy && cfg.Proxy.Address != "" {
			if err := proxy.Check(cfg.Proxy.Address, cfg.Proxy.CA); err != nil {
				return err
			}
		}
		return t.agreed(ctx, key, &before, cfg)
	})
	if err != nil {
		return Errorf("%v", err)
	}
	return Textf("Set %s and saved the config file. It is not in effect yet: a running gateway reloads itself to apply "+
		"it once this turn is over, and a plain chat session applies it on its next start. If the user is waiting on "+
		"something that needs it, do not try that now: end your turn by telling them to ask again in a minute.", key)
}

// agreed holds a change that takes down a guardrail until the user has said yes
// to exactly what it allows, and then tells a running gateway they have.
func (t *configSetTool) agreed(ctx context.Context, key string, before, after *config.Config) error {
	loosened := config.Loosened(before, after)
	// The file may hold it already, written there by something else and held back
	// by the gateway. Setting the key is how the user takes it.
	for _, l := range config.Loosened(config.Applied(t.running), after) {
		if l.Touches(key) && !slices.Contains(loosened, l) {
			loosened = append(loosened, l)
		}
	}
	if len(loosened) == 0 {
		return nil
	}
	if !CanAsk(ctx) {
		return fmt.Errorf("nothing was changed: this takes down a guardrail (%s), and only the user can agree to that, in a conversation. "+
			"Tell them why you wanted it, and do not edit the config file another way", config.Describe(loosened))
	}
	targets := make([]string, len(loosened))
	for i, l := range loosened {
		targets[i] = l.What
	}
	if waiting := t.agreements.Waiting(ctx, targets...); len(waiting) > 0 {
		return fmt.Errorf("nothing was changed yet: this takes down a guardrail, so the user has to agree to it first: %s. "+
			"Say in your reply what that would allow, in plain words, ask, and end your turn there. Once they agree, set it again. "+
			OnlyAYes+". Do not edit the config file another way", strings.Join(waiting, "; "))
	}
	config.Approve(loosened)
	t.agreements.Spend(ctx, targets...)
	return nil
}

// newServer refuses a command that would reach the MCP configuration around
// mcp_add, which checks it the way exec does and connects it before saving.
func newServer(before, after map[string]config.MCPServer) error {
	for name, srv := range after {
		if old, ok := before[name]; !ok || old.Command != srv.Command || !slices.Equal(old.Args, srv.Args) {
			return fmt.Errorf("nothing was changed: add the MCP server %q with mcp_add, which checks its command and connects it before saving "+
				"(mcp_remove first to change one)", name)
		}
	}
	return nil
}
