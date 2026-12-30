//go:build !linux

package machine

// Reading these on macOS and Windows needs cgo or a syscall table Factor has
// no other use for, and the machines they exist to protect — a few gigabytes,
// an old CPU — run Linux.

// HasAVX2 is unknown here, and unknown is not old.
func HasAVX2() bool { return true }

// TotalMB has no answer here.
func TotalMB() (int, bool) { return 0, false }

// AvailableMB has no answer here.
func AvailableMB() (int, bool) { return 0, false }
