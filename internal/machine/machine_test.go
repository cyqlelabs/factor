package machine

import (
	"runtime"
	"testing"
)

func TestReadsThisMachine(t *testing.T) {
	total, known := TotalMB()
	available, ok := AvailableMB()
	if runtime.GOOS != "linux" {
		if known || ok || !HasAVX2() {
			t.Fatal("a machine that cannot be read must not look old or small")
		}
		return
	}
	if !known || !ok || available <= 0 || available > total {
		t.Fatalf("total %d MB (%v), available %d MB (%v)", total, known, available, ok)
	}
	HasAVX2()
}
