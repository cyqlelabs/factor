package machine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFieldFindsTheFirstLineOfThatName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpuinfo")
	table := "vmx flags\t: ept\nflags\t\t: sse2 avx2\nflags\t\t: second core\n"
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := field(path, "flags"); !ok || got != "sse2 avx2" {
		t.Errorf("flags = %q, %v", got, ok)
	}
	if got, ok := field(path, "MemTotal"); ok {
		t.Errorf("a missing line read as %q", got)
	}
	if got, ok := field(path+".gone", "flags"); ok {
		t.Errorf("a missing table read as %q", got)
	}
}
