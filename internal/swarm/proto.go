package swarm

import (
	"crypto/ed25519"

	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// How agents reach each other is package peer's. These names are spelled here
// because half this package calls its parameters peer.
type (
	Identity = peer.Identity
	Link     = peer.Link
	Tunnel   = peer.Tunnel
)

// HostSuffix makes an agent id a host name; see peer.HostSuffix.
const HostSuffix = peer.HostSuffix

var errOffline = peer.ErrOffline

// IDOf is the agent id for a public key.
func IDOf(pub ed25519.PublicKey) string { return wire.IDOf(pub) }

// EncodeKey and DecodeKey write a public key the way the roster carries it.
func EncodeKey(pub ed25519.PublicKey) string { return wire.EncodeKey(pub) }

func DecodeKey(s string) (ed25519.PublicKey, error) { return wire.DecodeKey(s) }
