//go:build !nowebrtc && js

package peer

import (
	"net"

	"github.com/pion/webrtc/v4"
)

// tune leaves a browser's WebRTC as it is: it has its own rules for what a page learns.
func tune(*webrtc.SettingEngine, func(net.IP) bool) {}
