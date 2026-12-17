//go:build !linux

package desktop

import (
	"context"
	"image"
)

// platformGrab has no X server to read off Linux: Windows and macOS capture
// through their own helpers.
var platformGrab func(ctx context.Context, r image.Rectangle) (*image.RGBA, error)
