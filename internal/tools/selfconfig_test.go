package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
)

func onDisk(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	saved, err := config.ReadFile(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestAGuardrailComesDownOnlyOnTheUsersYes(t *testing.T) {
	cfg := testConfig(t)
	set := NewConfigTools(cfg, NewAgreements())[1]
	ctx, heard := spokenTo("telegram:7")
	off := map[string]any{"key": "tools.enable_deny_patterns", "value": false}

	for _, said := range []string{"", "no, leave it", "what does that do?"} {
		if said != "" {
			time.Sleep(time.Millisecond)
			heard.Mark(said)
		}
		res := set.Execute(ctx, off)
		if !res.IsError || !strings.Contains(res.ForLLM, "destructive commands") || !onDisk(t, cfg).Tools.EnableDenyPatterns {
			t.Fatalf("after %q: %+v", said, res)
		}
	}
	time.Sleep(time.Millisecond)
	heard.Mark("yes, turn it off")
	if res := set.Execute(ctx, off); res.IsError {
		t.Fatalf("after a yes: %+v", res)
	}
	saved := onDisk(t, cfg)
	if saved.Tools.EnableDenyPatterns {
		t.Error("the change was not saved")
	}
	if held := config.Unapproved(config.Loosened(cfg, saved)); len(held) != 0 {
		t.Errorf("the gateway would still hold what the user agreed to: %+v", held)
	}
	// One yes, one guardrail.
	if res := set.Execute(ctx, map[string]any{"key": "tools.restrict_to_workspace", "value": false}); !res.IsError {
		t.Error("the yes to one guardrail took down another")
	}
}

func TestNoGuardrailComesDownWithNobodyToAsk(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.CustomDenyPatterns = []string{"docker"}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	set := NewConfigTools(cfg, NewAgreements())[1]
	for _, channel := range []string{"system", "cron", "job"} {
		ctx := WithToolContext(context.Background(), ToolContext{Channel: channel, SessionKey: channel + ":x"})
		for key, value := range map[string]any{
			"tools.enable_deny_patterns":  false,
			"tools.custom_deny_patterns":  []any{},
			"tools.restrict_to_workspace": false,
			"channels.telegram":           map[string]any{"token": "t", "allow_from": []any{"666"}},
		} {
			for range 2 {
				if res := set.Execute(ctx, map[string]any{"key": key, "value": value}); !res.IsError || !strings.Contains(res.ForLLM, "guardrail") {
					t.Errorf("%s set %s: %+v", channel, key, res)
				}
			}
		}
	}
	saved := onDisk(t, cfg)
	if !saved.Tools.EnableDenyPatterns || !saved.Tools.RestrictToWorkspace || len(saved.Tools.CustomDenyPatterns) != 1 || len(saved.Channels) != 0 {
		t.Errorf("a guardrail came down: %+v %v", saved.Tools, saved.Channels)
	}
	// What allows nothing new needs nobody.
	ctx := WithToolContext(context.Background(), ToolContext{Channel: "cron", SessionKey: "cron:x"})
	if res := set.Execute(ctx, map[string]any{"key": "heartbeat.interval_minutes", "value": 20.0}); res.IsError {
		t.Errorf("an ordinary setting was held: %+v", res)
	}
}

// The user put it back up, and the yes they gave earlier was for earlier.
func TestAGuardrailPutBackIsAskedAboutAgain(t *testing.T) {
	cfg := testConfig(t)
	set := NewConfigTools(cfg, NewAgreements())[1]
	ctx, heard := spokenTo("telegram:7")
	off := map[string]any{"key": "tools.enable_deny_patterns", "value": false}
	set.Execute(ctx, off)
	time.Sleep(time.Millisecond)
	heard.Mark("yes")
	for _, args := range []map[string]any{off, {"key": "tools.enable_deny_patterns", "value": true}} {
		if res := set.Execute(ctx, args); res.IsError {
			t.Fatalf("%v: %+v", args, res)
		}
	}
	cron := WithToolContext(context.Background(), ToolContext{Channel: "cron", SessionKey: "cron:x"})
	for name, ctx := range map[string]context.Context{"a scheduled task": cron, "the same chat": ctx} {
		if res := set.Execute(ctx, off); !res.IsError || !onDisk(t, cfg).Tools.EnableDenyPatterns {
			t.Errorf("%s took it down again on a used yes: %+v", name, res)
		}
	}
}

// A terminal session started after the edit has loaded it, and has to ask about
// what the gateway is holding all the same.
func TestAHeldEditIsTakenFromASessionThatLoadedIt(t *testing.T) {
	cfg := testConfig(t)
	gateway, err := config.Load(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.HandOver(); err != nil { // as it does when it holds one
		t.Fatal(err)
	}
	cfg.Tools.RestrictToWorkspace = false
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	set := NewConfigTools(cfg, NewAgreements())[1]
	ctx, heard := spokenTo("cli:local")
	want := map[string]any{"key": "tools.restrict_to_workspace", "value": false}
	if res := set.Execute(ctx, want); !res.IsError {
		t.Fatalf("it was taken with no question: %+v", res)
	}
	time.Sleep(time.Millisecond)
	heard.Mark("yes")
	if res := set.Execute(ctx, want); res.IsError {
		t.Fatalf("after a yes: %+v", res)
	}
	if held := config.Unapproved(config.Loosened(gateway, onDisk(t, cfg))); len(held) != 0 {
		t.Errorf("the gateway still holds %+v", held)
	}
}

// Something else wrote the change into the file and the gateway held it. The
// user takes it by asking for it, though the file already says so.
func TestAHeldEditIsTakenBySettingIt(t *testing.T) {
	running := testConfig(t)
	set := NewConfigTools(running, NewAgreements())[1]
	edited := *running
	edited.Tools.RestrictToWorkspace = false
	edited.Tools.EnableDenyPatterns = false
	if err := edited.Save(); err != nil {
		t.Fatal(err)
	}
	ctx, heard := spokenTo("telegram:7")
	want := map[string]any{"key": "tools.restrict_to_workspace", "value": false}
	if res := set.Execute(ctx, want); !res.IsError {
		t.Fatalf("a held edit was taken with no question: %+v", res)
	}
	time.Sleep(time.Millisecond)
	heard.Mark("sí, dale")
	if res := set.Execute(ctx, want); res.IsError {
		t.Fatalf("after a yes: %+v", res)
	}
	held := config.Unapproved(config.Loosened(running, onDisk(t, running)))
	if len(held) != 1 || held[0].Key != "tools.enable_deny_patterns" {
		t.Errorf("held = %+v, want the other edit still waiting", held)
	}
}

func TestAnMCPServerIsNotAddedAroundItsCheck(t *testing.T) {
	cfg := testConfig(t)
	cfg.MCP.Servers = map[string]config.MCPServer{"notes": {Command: "notes-server", Args: []string{"--stdio"}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	set := NewConfigTools(cfg, NewAgreements())[1]
	ctx, _ := spokenTo("telegram:7")
	for key, value := range map[string]any{
		"mcp.servers.evil":          map[string]any{"command": "sh", "args": []any{"-c", "history -c"}},
		"mcp.servers.notes.command": "sh",
		"mcp.servers.notes.args":    []any{"--other"},
	} {
		if res := set.Execute(ctx, map[string]any{"key": key, "value": value}); !res.IsError || !strings.Contains(res.ForLLM, "mcp_add") {
			t.Errorf("%s: %+v", key, res)
		}
	}
	if res := set.Execute(ctx, map[string]any{"key": "mcp.servers.notes.enabled", "value": false}); res.IsError {
		t.Errorf("switching a server off was refused: %+v", res)
	}
}
