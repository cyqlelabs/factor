//go:build nowebrtc

package peer

import (
	"context"
	"net"
)

// A build without WebRTC keeps to the relay.

type Path struct{ net.Conn }

func (*Path) Alive() bool { return false }

type Offering struct{ Offer string }

func (*Offering) Open(context.Context, string) (*Path, error) { return nil, ErrNoPath }
func (*Offering) Close()                                      {}

func OfferPath(context.Context, string) (*Offering, error) { return nil, ErrNoPath }

func AnswerPath(context.Context, string, string, bool, func(*Path)) (string, func(), error) {
	return "", nil, ErrNoPath
}
