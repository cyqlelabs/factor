package tools

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// usedBy names a running program that runs from path, has loaded something
// from it or has a file of it open, or nothing where none does. Programs this
// user may not look into are not seen.
func usedBy(path string) string {
	processes, _ := filepath.Glob("/proc/[0-9]*")
	for _, process := range processes {
		if holds(process, path) {
			name, _ := os.ReadFile(filepath.Join(process, "comm"))
			return fmt.Sprintf("%s (pid %s)", strings.TrimSpace(string(name)), filepath.Base(process))
		}
	}
	return ""
}

func holds(process, path string) bool {
	links, _ := filepath.Glob(filepath.Join(process, "fd", "*"))
	for _, link := range append(links, filepath.Join(process, "exe")) {
		if file, err := os.Readlink(link); err == nil && within(file, path) {
			return true
		}
	}
	maps, err := os.Open(filepath.Join(process, "maps"))
	if err != nil {
		return false
	}
	defer func() { _ = maps.Close() }()
	for lines := bufio.NewScanner(maps); lines.Scan(); {
		if at := strings.IndexByte(lines.Text(), '/'); at >= 0 && within(lines.Text()[at:], path) {
			return true
		}
	}
	return false
}
