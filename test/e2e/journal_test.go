//go:build e2e && linux

package e2e

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// journal is what somebody heard or read, in order. next follows it the way
// they did: each line is waited for after the one before it.
type journal struct {
	mu    sync.Mutex
	lines []string
	read  int
}

func (j *journal) add(line string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lines = append(j.lines, line)
}

func (j *journal) all() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.lines...)
}

func (j *journal) count(part string) int {
	n := 0
	for _, line := range j.all() {
		if strings.Contains(line, part) {
			n++
		}
	}
	return n
}

// next waits for the next line and requires it to hold part: anything else
// said in between is the failure, and is what the message shows.
func (j *journal) next(t *testing.T, who, part string) string {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		j.mu.Lock()
		if j.read < len(j.lines) {
			line := j.lines[j.read]
			j.read++
			j.mu.Unlock()
			if !strings.Contains(line, part) {
				t.Fatalf("%s got %q, want %q\nall of it: %q", who, line, part, j.all())
			}
			return line
		}
		j.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("%s never got %q\nall of it: %q", who, part, j.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// nothingMore requires that every line has been waited for.
func (j *journal) nothingMore(t *testing.T, who string) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if rest := j.lines[j.read:]; len(rest) != 0 {
		t.Errorf("%s also got %q", who, rest)
	}
}
