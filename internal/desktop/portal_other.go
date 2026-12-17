//go:build !linux

package desktop

import (
	"context"
	"image"
)

// platformPortal is Linux only: no other desktop routes its screenshots
// through xdg-desktop-portal.
var platformPortal func(ctx context.Context) (*image.RGBA, error)
