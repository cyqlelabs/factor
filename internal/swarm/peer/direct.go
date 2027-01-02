//go:build !nowebrtc

package peer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// A direct path is a WebRTC data channel, the one thing a web page can open to another
// machine. Its two ends trade their addresses inside the tunnel they already have, and
// it carries the same pinned TLS as the relay, so nobody on the way is trusted more.

const (
	// gatherFor is how long an end looks for its own addresses, and openFor how long
	// the two then try to reach each other.
	gatherFor = 2 * time.Second
	openFor   = 15 * time.Second
	// maxMessage is as much as every browser takes in one message.
	maxMessage = 16000
)

// Path is an open direct path, as the connection it is.
type Path struct {
	pc   *webrtc.PeerConnection
	dc   io.ReadWriteCloser
	rest []byte
	gone chan struct{}
	once sync.Once
}

// Alive reports whether the two ends still hear each other.
func (p *Path) Alive() bool {
	select {
	case <-p.gone:
		return false
	default:
		return true
	}
}

// Read hands out the bytes of whole messages, which is how a data channel reads.
func (p *Path) Read(b []byte) (int, error) {
	if len(p.rest) == 0 {
		buf := make([]byte, 64<<10)
		n, err := p.dc.Read(buf)
		if err != nil {
			return 0, p.ended(err)
		}
		p.rest = buf[:n]
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

func (p *Path) Write(b []byte) (int, error) {
	sent := 0
	for len(b) > 0 {
		n := min(len(b), maxMessage)
		if _, err := p.dc.Write(b[:n]); err != nil {
			return sent, p.ended(err)
		}
		sent, b = sent+n, b[n:]
	}
	return sent, nil
}

// ended closes a path that broke, and says so as the rendezvous does of its own.
func (p *Path) ended(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}
	_ = p.Close()
	if err == io.EOF {
		return err
	}
	return errors.New(wire.Left)
}

func (p *Path) Close() error {
	p.once.Do(func() {
		close(p.gone)
		_ = p.dc.Close()
		_ = p.pc.Close()
	})
	return nil
}

func (p *Path) LocalAddr() net.Addr  { return swarmAddr("direct") }
func (p *Path) RemoteAddr() net.Addr { return swarmAddr("direct") }

func (p *Path) SetDeadline(t time.Time) error {
	return errors.Join(p.SetReadDeadline(t), p.SetWriteDeadline(t))
}

// A browser's data channel has no deadlines; there, closing is what ends a wait.
func (p *Path) SetReadDeadline(t time.Time) error {
	if d, ok := p.dc.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (p *Path) SetWriteDeadline(t time.Time) error {
	if d, ok := p.dc.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}

// Offering is one end's half of a direct path, waiting for the other's.
type Offering struct {
	// Offer is what the other end has to be given.
	Offer string

	pc     *webrtc.PeerConnection
	opened chan *Path
}

// OfferPath starts a direct path. stun is where this end asks what address it has on the
// internet, if anywhere.
func OfferPath(ctx context.Context, stun string) (*Offering, error) {
	pc, err := newConnection(stun, nil)
	if err != nil {
		return nil, err
	}
	o := &Offering{pc: pc, opened: make(chan *Path, 1)}
	dc, err := pc.CreateDataChannel("a2a", nil)
	if err == nil {
		whenOpen(pc, dc, func(p *Path) { o.opened <- p })
		var offer webrtc.SessionDescription
		if offer, err = pc.CreateOffer(nil); err == nil {
			o.Offer, err = describe(ctx, pc, offer)
		}
	}
	if err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

// Open takes the other end's answer and waits for the path.
func (o *Offering) Open(ctx context.Context, answer string) (*Path, error) {
	err := o.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer})
	if err == nil {
		t := time.NewTimer(openFor)
		defer t.Stop()
		select {
		case p := <-o.opened:
			return p, nil
		case <-t.C:
			err = ErrNoPath
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	o.Close()
	return nil, err
}

// Close gives the attempt up.
func (o *Offering) Close() { _ = o.pc.Close() }

func newConnection(stun string, reachable func(net.IP) bool) (*webrtc.PeerConnection, error) {
	var se webrtc.SettingEngine
	se.DetachDataChannels()
	tune(&se, reachable)
	var cfg webrtc.Configuration
	if stun != "" {
		cfg.ICEServers = []webrtc.ICEServer{{URLs: []string{"stun:" + stun}}}
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(cfg)
}

// describe makes desc this end's, and returns it with the addresses found in time.
func describe(ctx context.Context, pc *webrtc.PeerConnection, desc webrtc.SessionDescription) (string, error) {
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(desc); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-time.After(gatherFor):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if desc := pc.LocalDescription(); desc != nil {
		return desc.SDP, nil
	}
	return "", ErrNoPath
}

// whenOpen hands over the path once dc is open. It ends as soon as the two ends stop
// hearing each other: the relay is there, so nothing waits to see them recover.
func whenOpen(pc *webrtc.PeerConnection, dc *webrtc.DataChannel, take func(*Path)) {
	dc.OnOpen(func() {
		raw, err := dc.Detach()
		if err != nil {
			_ = pc.Close()
			return
		}
		p := &Path{pc: pc, dc: raw, gone: make(chan struct{})}
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			switch st {
			case webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
				go func() { _ = p.Close() }()
			}
		})
		take(p)
	})
}
