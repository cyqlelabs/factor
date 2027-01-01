//go:build race && (linux || windows)

package tray

func init() { raceDetector = true }
