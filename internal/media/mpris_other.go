//go:build !linux

package media

import "errors"

// newSpotify is nil off Linux: the app is driven over MPRIS, which only Linux
// desktops offer.
func newSpotify() app { return nil }

var errNoSpotify = errors.New("the Spotify app is driven over MPRIS, which only Linux offers; " +
	"on this machine say so, and offer the same music from YouTube")
