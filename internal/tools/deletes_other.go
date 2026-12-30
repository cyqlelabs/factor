//go:build !linux

package tools

// usedBy is only answered on Linux, where any process's files can be read.
func usedBy(string) string { return "" }
