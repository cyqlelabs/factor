package rendezvous

import (
	"encoding/binary"
	"net"
	"strconv"
	"time"
)

// Two agents that look for a direct path each need the address the internet sees them
// at, and asking is one STUN request (RFC 5389): a header with a transaction id, which
// the answer repeats beside the address the request came from.
const (
	stunHeader   = 20
	stunRequest  = 0x0001
	stunSuccess  = 0x0101
	stunCookie   = 0x2112A442
	stunMapped   = 0x0020 // XOR-MAPPED-ADDRESS
	stunBusiest  = 10_000 // addresses answered in a minute
	stunMaxBytes = 548
)

// stunAt is what the agents are told, or "" where nobody answers.
func (s *Server) stunAt() string {
	port := s.stun.Load()
	if port == 0 {
		return ""
	}
	return net.JoinHostPort(s.cfg.STUNHost, strconv.Itoa(int(port)))
}

// ServeSTUN answers on pc until it is closed. Each address is answered as often in a
// minute as it may connect: a request can name somebody else as its sender, who then
// gets the answer.
func (s *Server) ServeSTUN(pc *net.UDPConn) error {
	s.stun.Store(int32(pc.LocalAddr().(*net.UDPAddr).Port))
	defer s.stun.Store(0)
	asked, since := map[string]int{}, s.now()
	buf := make([]byte, stunMaxBytes)
	for {
		n, from, err := pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			return err
		}
		if now := s.now(); now.Sub(since) > time.Minute {
			clear(asked)
			since = now
		}
		ip := from.Addr().Unmap()
		key := ip.String()
		if ip.Is6() {
			if p, err := ip.Prefix(64); err == nil {
				key = p.String()
			}
		}
		if asked[key] >= s.cfg.PerIPMinute || asked[key] == 0 && len(asked) >= stunBusiest {
			continue
		}
		req := buf[:n]
		if n < stunHeader || binary.BigEndian.Uint16(req) != stunRequest || binary.BigEndian.Uint32(req[4:]) != stunCookie {
			continue
		}
		asked[key]++
		family, addr := byte(1), ip.AsSlice()
		if ip.Is6() {
			family = 2
		}
		out := binary.BigEndian.AppendUint16(nil, stunSuccess)
		out = binary.BigEndian.AppendUint16(out, uint16(8+len(addr)))
		out = append(out, req[4:stunHeader]...)
		out = binary.BigEndian.AppendUint16(out, stunMapped)
		out = binary.BigEndian.AppendUint16(out, uint16(4+len(addr)))
		out = append(out, 0, family)
		out = binary.BigEndian.AppendUint16(out, from.Port()^uint16(stunCookie>>16))
		for i, b := range addr {
			out = append(out, b^req[4+i])
		}
		_, _ = pc.WriteToUDPAddrPort(out, from)
	}
}
