//go:build !linux

package desktop

import (
	"context"
	"image"
)

// platformGrab has no X server to read off Linux: Windows and macOS capture
// through their own helpers.
var platformGrab func(ctx context.Context, r image.Rectangle) (*image.RGBA, error)

// platformPointer has no X server to ask off Linux either; the tools there do
// without noticing the user's hand on the mouse.
var platformPointer func(ctx context.Context) (Point, error)
