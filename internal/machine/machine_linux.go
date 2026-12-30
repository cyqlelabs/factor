package machine

import (
	"os"
	"strconv"
	"strings"
)

// HasAVX2 reports whether the CPU has the instructions every int8 model Factor
// runs is fast on.
func HasAVX2() bool {
	flags, ok := field("/proc/cpuinfo", "flags")
	return !ok || strings.Contains(" "+flags+" ", " avx2 ")
}

// TotalMB is the memory the machine was built with, a number that does not
// move with what is open right now.
func TotalMB() (int, bool) { return megabytes("MemTotal") }

// AvailableMB is how much memory the machine could hand a new process without
// swapping. MemAvailable is the kernel's own estimate of that; MemFree on a
// healthy box is mostly page cache and reads as far too little.
func AvailableMB() (int, bool) { return megabytes("MemAvailable") }

func megabytes(name string) (int, bool) {
	value, _ := field("/proc/meminfo", name)
	kb, err := strconv.Atoi(strings.TrimSuffix(value, " kB"))
	return kb / 1024, err == nil
}

// field is the first line of that name in one of the kernel's tables.
func field(path, name string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for line := range strings.Lines(string(data)) {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == name {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}
