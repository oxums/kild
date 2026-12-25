package kvm

import (
	"encoding/binary"
	"net"
	"net/netip"
	"time"
)

// dhcp answers one machine's requests for its address (RFC 2131, options RFC
// 2132): the few bytes of it that one client with one address needs. It is
// not a server that listens on a network: it sees the machine's own tap only.
type dhcp struct {
	MAC     string // the machine's; nobody else gets an answer
	Address netip.Prefix
	Gateway netip.Addr
	DNS     []netip.Addr
	MTU     int
	Host    string
	Lease   time.Duration
	Silent  bool // the address was written into the system
}

// The gateway's side of the wire: a MAC that only this answer uses.
var dhcpMAC = net.HardwareAddr{0x02, 'k', 'i', 'l', 'd', 0x01}

const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6
	dhcpInform   = 8

	bootpLen = 236 // before the magic cookie
	maxFrame = 65536
)

var cookie = []byte{99, 130, 83, 99}

// server is who answers: the gateway, which is there in every environment.
func (d *dhcp) server() [4]byte {
	if d.Gateway.Is4() {
		return d.Gateway.As4()
	}
	return d.Address.Masked().Addr().Next().As4()
}

// answer reads a frame from the machine. asked: it asked for its address, or
// uses it already. reply is the frame to send back, if any.
func (d *dhcp) answer(frame []byte) (reply []byte, asked bool) {
	mac, err := net.ParseMAC(d.MAC)
	if err != nil || len(frame) < 14 || string(frame[6:12]) != string(mac) {
		return nil, false
	}
	own := d.Address.Addr().As4()
	p := frame[14:]
	switch binary.BigEndian.Uint16(frame[12:]) {
	case 0x0806: // ARP from its own address
		return nil, len(p) >= 28 && string(p[14:18]) == string(own[:])
	case 0x0800:
	default:
		return nil, false
	}
	head := 0
	if len(p) >= 20 {
		head = int(p[0]&15) * 4
	}
	if head < 20 || p[0]>>4 != 4 || p[9] != 17 || binary.BigEndian.Uint16(p[6:])&0x3fff != 0 || len(p) < head+8 { // UDP, not in pieces
		return nil, false
	}
	u := p[head:]
	n := int(binary.BigEndian.Uint16(u[4:]))
	if binary.BigEndian.Uint16(u) != 68 || binary.BigEndian.Uint16(u[2:]) != 67 || n < 8+bootpLen+4 || n > len(u) {
		return nil, false
	}
	q := u[8:n]
	if q[0] != 1 || q[1] != 1 || q[2] != 6 || string(q[28:34]) != string(mac) || string(q[bootpLen:bootpLen+4]) != string(cookie) {
		return nil, false
	}
	opts := options(q[bootpLen+4:])
	if len(opts[53]) != 1 || d.Silent {
		return nil, false
	}
	server := d.server()
	if s := opts[54]; len(s) > 0 && string(s) != string(server[:]) {
		return nil, true // it took another server's offer
	}
	var kind byte
	ciaddr := [4]byte(q[12:16])
	switch opts[53][0] {
	case dhcpDiscover:
		kind = dhcpOffer
	case dhcpInform:
		kind = dhcpAck
	case dhcpRequest:
		kind = dhcpAck
		want := opts[50]
		if len(want) == 0 {
			want = ciaddr[:]
		}
		if string(want) != string(own[:]) {
			kind = dhcpNak
		}
	default: // release, decline: the address is its own all the same
		return nil, false
	}

	r := make([]byte, bootpLen, 400)
	r[0], r[1], r[2] = 2, 1, 6
	copy(r[4:8], q[4:8])     // its transaction
	copy(r[10:12], q[10:12]) // flags
	copy(r[28:44], q[28:44]) // its MAC
	r = append(r, cookie...)
	opt := func(code byte, v ...byte) { r = append(append(r, code, byte(len(v))), v...) }
	opt(53, kind)
	opt(54, server[:]...)
	to := [4]byte{255, 255, 255, 255}
	if kind != dhcpNak {
		copy(r[20:24], server[:]) // siaddr
		if ciaddr != ([4]byte{}) {
			copy(r[12:16], ciaddr[:])
			to = ciaddr
		}
		if opts[53][0] != dhcpInform {
			copy(r[16:20], own[:])                                                      // yiaddr
			opt(51, binary.BigEndian.AppendUint32(nil, uint32(d.Lease/time.Second))...) //nolint:gosec // a setting with an upper limit
		}
		opt(1, net.CIDRMask(d.Address.Bits(), 32)...)
		if d.Gateway.Is4() {
			opt(3, server[:]...)
		}
		var dns []byte
		for _, a := range d.DNS[:min(len(d.DNS), 16)] {
			dns = append(dns, a.AsSlice()...)
		}
		if len(dns) > 0 {
			opt(6, dns...)
		}
		if d.MTU >= 576 {
			opt(26, binary.BigEndian.AppendUint16(nil, uint16(min(d.MTU, 65535)))...) //nolint:gosec // capped
		}
		if d.Host != "" {
			opt(12, []byte(d.Host)...) // at most 63 bytes (hostPattern)
		}
	}
	r = append(r, 255)
	for len(r) < 300 { // the least that old clients take
		r = append(r, 0)
	}
	dst := net.HardwareAddr{255, 255, 255, 255, 255, 255}
	if to != ([4]byte{255, 255, 255, 255}) {
		dst = mac
	}
	return udpFrame(dst, server, to, r), true
}

// options reads DHCP's options; a cut one ends them.
func options(b []byte) map[byte][]byte {
	out := map[byte][]byte{}
	for len(b) > 0 && b[0] != 255 {
		if b[0] == 0 {
			b = b[1:]
			continue
		}
		if len(b) < 2 || len(b) < 2+int(b[1]) {
			break
		}
		out[b[0]] = b[2 : 2+int(b[1])]
		b = b[2+int(b[1]):]
	}
	return out
}

func udpFrame(dst net.HardwareAddr, from, to [4]byte, body []byte) []byte {
	f := make([]byte, 14+20+8, 14+20+8+len(body))
	copy(f, dst)
	copy(f[6:], dhcpMAC)
	f[12] = 8 // IPv4
	ip := f[14:34]
	ip[0], ip[8], ip[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(ip[2:], uint16(28+len(body))) //nolint:gosec // about 330 bytes
	copy(ip[12:], from[:])
	copy(ip[16:], to[:])
	binary.BigEndian.PutUint16(ip[10:], checksum(0, ip))
	udp := f[34:42]
	udp[1], udp[3] = 67, 68
	binary.BigEndian.PutUint16(udp[4:], uint16(8+len(body))) //nolint:gosec // as above
	f = append(f, body...)
	pseudo := append(append(append([]byte{}, from[:]...), to[:]...), 0, 17, f[38], f[39])
	sum := checksum(^checksum(0, pseudo), f[34:])
	if sum == 0 {
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(f[40:], sum)
	return f
}

// checksum is the Internet's (RFC 1071), going on from an earlier part's sum.
func checksum(start uint16, b []byte) uint16 {
	s := uint32(start)
	for i := 0; i+1 < len(b); i += 2 {
		s += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		s += uint32(b[len(b)-1]) << 8
	}
	for s>>16 != 0 {
		s = s&0xffff + s>>16
	}
	return ^uint16(s) //nolint:gosec // folded above
}
