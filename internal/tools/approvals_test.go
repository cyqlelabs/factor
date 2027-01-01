package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/config"
)

// What the user agreed to is written by their yes. A tool that wrote it would be
// agreeing for them, whatever else the configuration lets it do.
func TestNoToolAgreesForTheUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FACTOR_HOME", home)
	open, err := NewCommandGuard(t.TempDir(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	guard := NewPathGuard(t.TempDir(), false, true, nil)
	for _, name := range []string{"approved-settings.json", "applied-config.json", "mcp-tools.json"} {
		path := filepath.Join(home, name)
		if err := open.Check(context.Background(), "echo '{}' > "+path, ""); err == nil || !strings.Contains(err.Error(), "config_set") {
			t.Errorf("a command wrote %s: %v", name, err)
		}
		if _, err := guard.CheckWrite(context.Background(), path); err == nil || !strings.Contains(err.Error(), "config_set") {
			t.Errorf("a file tool wrote %s: %v", name, err)
		}
	}
	for _, other := range []string{filepath.Join(home, "notes.json"), filepath.Join(t.TempDir(), config.ApprovalsFile)} {
		if _, err := guard.CheckWrite(context.Background(), other); err != nil {
			t.Errorf("%s: %v", other, err)
		}
	}
}
