package tools

import (
	"context"
	"os"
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
	path := filepath.Join(home, config.ApprovalsFile)
	open, err := NewCommandGuard(t.TempDir(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := open.Check(context.Background(), "echo '{}' > "+path, ""); err == nil || !strings.Contains(err.Error(), "config_set") {
		t.Errorf("a command wrote it: %v", err)
	}
	guard := NewPathGuard(t.TempDir(), false, true, nil)
	if _, err := guard.CheckWrite(path); err == nil || !strings.Contains(err.Error(), "config_set") {
		t.Errorf("a file tool wrote it: %v", err)
	}
	for _, other := range []string{filepath.Join(home, "notes.json"), filepath.Join(t.TempDir(), config.ApprovalsFile)} {
		if _, err := guard.CheckWrite(other); err != nil {
			t.Errorf("%s: %v", other, err)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("checking wrote the file")
	}
}
