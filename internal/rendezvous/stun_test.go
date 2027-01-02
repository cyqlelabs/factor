package rendezvous

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

// A real STUN client learns its own address, as often as it may ask.
func TestSTUN(t *testing.T) {
	srv, err := New(Config{Data: filepath.Join(t.TempDir(), "store"), Create: true, PerIPMinute: 3, STUNHost: "stun.example"})
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- srv.ServeSTUN(pc) }()
	me, err := net.DialUDP("udp", nil, pc.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = me.Close() }()
	ask := func(req []byte) ([]byte, error) {
		_, _ = me.Write(req)
		_ = me.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		buf := make([]byte, 200)
		n, err := me.Read(buf)
		return buf[:n], err
	}
	for _, junk := range [][]byte{{}, {0, 1}, make([]byte, 20), append([]byte{0, 1, 0, 0}, make([]byte, 16)...)} {
		if out, err := ask(junk); err == nil {
			t.Errorf("answered %x with %x", junk, out)
		}
	}
	for range 3 {
		req := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
		out, err := ask(req.Raw)
		if err != nil {
			t.Fatal(err)
		}
		var (
			m    stun.Message
			addr stun.XORMappedAddress
		)
		if err := stun.Decode(out, &m); err != nil {
			t.Fatal(err)
		}
		if err := addr.GetFrom(&m); err != nil || m.TransactionID != req.TransactionID || addr.String() != me.LocalAddr().String() {
			t.Errorf("told %s for %s: %v", addr, me.LocalAddr(), err)
		}
	}
	if _, err := ask(stun.MustBuild(stun.TransactionID, stun.BindingRequest).Raw); err == nil {
		t.Error("answered a fourth time in a minute")
	}
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	if got := srv.stunAt(); got != "stun.example:"+port {
		t.Errorf("the agents are told to ask at %q", got)
	}
	_ = pc.Close()
	if err := <-ended; err == nil {
		t.Error("it ended without saying why")
	}
	if srv.stunAt() != "" {
		t.Error("the agents are still told of it")
	}
}

func TestOneNetwork(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"203.0.113.9", "203.0.113.9", true},
		{"203.0.113.9", "203.0.113.10", false},
		{"203.0.113.9", "::ffff:203.0.113.9", true},
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"2001:db8:1:2::1", "203.0.113.9", false},
		{"192.168.1.4", "10.0.0.7", true},
		{"fd00::1", "fd00:1::1", true},
		{"192.168.1.4", "203.0.113.9", false},
		{"", "", false},
	} {
		if got := oneNetwork(c.a, c.b); got != c.want {
			t.Errorf("%s and %s on one network: %v", c.a, c.b, got)
		}
	}
}
