//go:build !nowebrtc

package peer

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/swarm/wire"
)

// onNetwork skips a machine with no network at all: a direct path never uses loopback.
func onNetwork(t *testing.T) string {
	t.Helper()
	all, _ := net.InterfaceAddrs()
	for _, a := range all {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && reachable(p.Addr(), true) {
			return p.Addr().String()
		}
	}
	t.Skip("this machine is on no network")
	return ""
}

func TestDirectPath(t *testing.T) {
	onNetwork(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	offering, err := OfferPath(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	took := make(chan *Path, 1)
	answer, end, err := AnswerPath(ctx, offering.Offer, "", true, func(p *Path) { took <- p })
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	mine, err := offering.Open(ctx, answer)
	if err != nil {
		t.Fatal(err)
	}
	theirs := <-took

	sent := make([]byte, 1<<20)
	_, _ = rand.Read(sent)
	go func() {
		_, _ = io.Copy(theirs, theirs)
	}()
	go func() { _, _ = mine.Write(sent) }()
	got := make([]byte, len(sent))
	if _, err := io.ReadFull(mine, got); err != nil || !bytes.Equal(got, sent) {
		t.Fatalf("what came back is not what was sent: %v", err)
	}

	_ = mine.SetDeadline(time.Now().Add(-time.Second))
	if _, err := mine.Read(got); err == nil {
		t.Error("a read went on past its deadline")
	}
	_ = mine.SetDeadline(time.Time{})
	end()
	if _, err := mine.Read(got); err != io.EOF && (err == nil || err.Error() != wire.Left) {
		t.Errorf("with nobody at the other end: %v", err)
	}
	if mine.Alive() {
		t.Error("a path with nobody at its other end says it is alive")
	}
}

// Somebody who is not on this network learns none of its addresses, and nothing is sent
// to one because they said so.
func TestAnswerKeepsTheNetworkPrivate(t *testing.T) {
	mine := onNetwork(t)
	offering, err := OfferPath(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer offering.Close()
	for near, want := range map[bool]bool{true: true, false: false} {
		answer, end, err := AnswerPath(t.Context(), offering.Offer, "", near, func(*Path) {})
		if err != nil {
			t.Fatal(err)
		}
		end()
		if got := strings.Contains(answer, mine); got != want && !reachable(netip.MustParseAddr(mine), false) {
			t.Errorf("near %v, the answer names %s: %v\n%s", near, mine, got, answer)
		}
	}
	if _, _, err := AnswerPath(t.Context(), "v=0\r\nnonsense", "", true, func(*Path) {}); err == nil {
		t.Error("answered nonsense")
	}
}

func TestCandidates(t *testing.T) {
	line := func(proto, addr string) string {
		return "a=candidate:1 1 " + proto + " 2130706431 " + addr + " 50000 typ host\r\n"
	}
	head := "v=0\r\n"
	offer := head + line("udp", "192.168.0.4") + line("udp", "a1b2.local") + line("udp", "localhost") + line("tcp", "203.0.113.7") +
		line("UDP", "203.0.113.7") + "a=candidate:broken\r\n" + line("udp", "127.0.0.1") + "a=end-of-candidates\r\n"
	if got, want := theirs(offer, false), head+line("UDP", "203.0.113.7")+"a=end-of-candidates\r\n"; got != want {
		t.Errorf("from afar:\n%s", got)
	}
	if got, want := theirs(offer, true), head+line("udp", "192.168.0.4")+line("UDP", "203.0.113.7")+"a=end-of-candidates\r\n"; got != want {
		t.Errorf("from nearby:\n%s", got)
	}
	if got := strings.Count(theirs(strings.Repeat(line("udp", "203.0.113.7"), 100), false), "candidate"); got != maxAddrs {
		t.Errorf("%d addresses got in", got)
	}
	answer := "a=candidate:1 1 udp 1694498815 203.0.113.7 50000 typ srflx raddr 192.168.0.4 rport 50000\r\n"
	if got := ours(answer, false); strings.Contains(got, "192.168") || !strings.Contains(got, "203.0.113.7 50000 typ srflx raddr 0.0.0.0 rport 0") {
		t.Errorf("an answer from afar: %s", got)
	}
}

func TestReachable(t *testing.T) {
	for addr, want := range map[string][2]bool{ // from afar, from nearby
		"203.0.113.7":        {true, true},
		"2a01:4f8::1":        {true, true},
		"192.168.0.4":        {false, true},
		"10.1.2.3":           {false, true},
		"::ffff:10.1.2.3":    {false, true},
		"fd00::1":            {false, true},
		"100.64.1.1":         {false, true},
		"198.18.0.1":         {false, true},
		"127.0.0.1":          {},
		"::1":                {},
		"::ffff:127.0.0.1":   {},
		"0.0.0.0":            {},
		"0.1.2.3":            {},
		"::":                 {},
		"169.254.169.254":    {},
		"fe80::1":            {},
		"224.0.0.1":          {},
		"255.255.255.255":    {},
		"64:ff9b::c0a8:1":    {},
		"2002:c0a8:1::1":     {},
		"2001:0:c000:201::1": {},
		"::c0a8:1":           {},
	} {
		ip := netip.MustParseAddr(addr)
		if got := [2]bool{reachable(ip, false), reachable(ip, true)}; got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
}
