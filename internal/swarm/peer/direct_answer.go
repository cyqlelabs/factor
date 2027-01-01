//go:build !nowebrtc && !js

package peer

import (
	"context"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

// AnswerPath answers another agent's offer, and hands the path to take if it opens. near
// says that the two are on one network: only then is an address of that network offered,
// or sent to. end gives the attempt up, and closes the path it became.
func AnswerPath(ctx context.Context, offer, stun string, near bool, take func(*Path)) (answer string, end func(), err error) {
	pc, err := newConnection(stun, func(ip net.IP) bool {
		addr, ok := netip.AddrFromSlice(ip)
		return ok && reachable(addr, near)
	})
	if err != nil {
		return "", nil, err
	}
	end = func() { _ = pc.Close() }
	late := time.AfterFunc(gatherFor+openFor, end)
	var first sync.Once
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		first.Do(func() {
			whenOpen(pc, dc, func(p *Path) {
				if late.Stop() {
					take(p)
				}
			})
		})
	})
	err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: theirs(offer, near)})
	if err == nil {
		var desc webrtc.SessionDescription
		if desc, err = pc.CreateAnswer(nil); err == nil {
			answer, err = describe(ctx, pc, desc)
		}
	}
	if err != nil {
		late.Stop()
		end()
		return "", nil, err
	}
	return ours(answer, near), end, nil
}

// tune makes the library quiet, which writes to the terminal, and holds it to reachable
// addresses. Names of the local network are left alone: a browser gives one in place of
// its address, and reaches this end all the same.
func tune(se *webrtc.SettingEngine, reachable func(net.IP) bool) {
	quiet := logging.NewDefaultLoggerFactory()
	quiet.Writer = io.Discard
	se.LoggerFactory = quiet
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICETimeouts(5*time.Second, 10*time.Second, 2*time.Second)
	se.SetSTUNGatherTimeout(gatherFor)
	if reachable != nil {
		se.SetRemoteIPFilter(reachable)
	}
}

// maxAddrs is how many addresses an offer may name. Each is sent a few packets.
const maxAddrs = 16

// theirs is an offer with only the addresses this end may send to.
func theirs(offer string, near bool) string {
	left := maxAddrs
	return candidates(offer, func(addr netip.Addr) bool {
		if left == 0 || !reachable(addr, near) {
			return false
		}
		left--
		return true
	})
}

var behind = regexp.MustCompile(` raddr \S+ rport \d+`)

// ours is an answer with only the addresses the other end may have: not this machine's
// on its own network, which an address on the internet is otherwise listed with.
func ours(answer string, near bool) string {
	answer = candidates(answer, func(addr netip.Addr) bool { return reachable(addr, near) })
	return behind.ReplaceAllString(answer, " raddr 0.0.0.0 rport 0")
}

// candidates is a session description with only the UDP addresses keep lets through.
func candidates(sdp string, keep func(netip.Addr) bool) string {
	var out strings.Builder
	for line := range strings.Lines(sdp) {
		if c, ok := strings.CutPrefix(line, "a=candidate:"); ok {
			// foundation component transport priority address port …
			f := strings.Fields(c)
			if len(f) < 6 || !strings.EqualFold(f[2], "udp") {
				continue
			}
			if addr, err := netip.ParseAddr(f[4]); err != nil || !keep(addr) {
				continue
			}
		}
		out.WriteString(line)
	}
	return out.String()
}

func prefixes(all ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range all {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

var (
	// shared are the networks that are somebody's own without being called private:
	// behind a carrier, a VPN or a test bench.
	shared = prefixes("100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15")
	// inside are addresses that hold another one, which a gateway would send on to.
	inside = prefixes("64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2002::/16", "::/96")
	nobody = prefixes("0.0.0.0/8", "240.0.0.0/4")
)

// reachable reports whether an address may be offered to another agent or sent to on its
// word. Anything of a local network takes being near, and this machine itself never is.
func reachable(ip netip.Addr, near bool) bool {
	ip = ip.Unmap()
	within := func(nets []netip.Prefix) bool {
		for _, n := range nets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}
	if !ip.IsGlobalUnicast() || within(inside) || within(nobody) {
		return false
	}
	return near || !ip.IsPrivate() && !within(shared)
}
