// Package mesh checks SetMesh requests and makes WireGuard keys for every
// net/* component (D353).
package mesh

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/netip"
	"slices"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// NewKey makes a private key, base64.
func NewKey() (string, error) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(k.Bytes()), nil
}

// Clamped is a private key the way the kernel keeps it, with the same public half. Written in any other
// way, the kernel takes the key it has for a new one and drops every session of the interface.
func Clamped(private string) string {
	b, err := base64.StdEncoding.DecodeString(private)
	if err != nil || len(b) != 32 {
		return private // wg says what is wrong with it
	}
	b[0] &= 248
	b[31] = b[31]&127 | 64
	return base64.StdEncoding.EncodeToString(b)
}

// PublicKey is the public half of a base64 private key, "" for none.
func PublicKey(private string) string {
	b, err := base64.StdEncoding.DecodeString(private)
	if err != nil {
		return ""
	}
	k, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

// ValidKey reports whether s is a WireGuard key: base64 of 32 bytes that are not
// all zero, written the one way wg writes it, or one key could pass as two.
func ValidKey(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32 && base64.StdEncoding.EncodeToString(b) == s && slices.ContainsFunc(b, func(x byte) bool { return x != 0 })
}

// Check validates a wanted state for the node whose public key is own. WireGuard
// itself would take two peers with one key or one range and silently give it to
// the last, so that is refused here.
func Check(r *networkv1.SetMeshRequest, own string) error {
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	if !r.Enabled {
		return nil
	}
	addr, err := netip.ParsePrefix(r.Address)
	if err != nil || !addr.Addr().Is4() || addr.Bits() > 30 {
		return bad("/address: %q is not an IPv4 address with the nodes' range, like 10.89.255.2/24", r.Address)
	}
	if r.ListenPort < 1 || r.ListenPort > 65535 {
		return bad("/listenPort: %d is not a UDP port (1-65535): kild config set mesh.listen_port 51871", r.ListenPort)
	}
	if r.ServicePort > 65535 {
		return bad("/servicePort: %d is not a TCP port", r.ServicePort)
	}
	if r.RouterAddress != "" {
		if a, err := netip.ParseAddr(r.RouterAddress); err != nil || !addr.Contains(a) {
			return bad("/routerAddress: %q is not an address in %s", r.RouterAddress, addr.Masked())
		}
	}
	keys, nodes := map[string]bool{own: true}, map[string]bool{}
	var given []netip.Prefix
	for i, p := range r.Peers {
		if p.NodeId == "" || nodes[p.NodeId] {
			return bad("/peers/%d/nodeId: %q is empty or listed twice", i, p.NodeId)
		}
		nodes[p.NodeId] = true
		if !ValidKey(p.PublicKey) || keys[p.PublicKey] {
			return bad("/peers/%d/publicKey: %q is not a WireGuard key, or belongs to this node or another peer", i, p.PublicKey)
		}
		keys[p.PublicKey] = true
		if a, err := netip.ParseAddr(p.Address); err != nil || !addr.Contains(a) || a == addr.Addr() {
			return bad("/peers/%d/address: %q is not another node's address in %s", i, p.Address, addr.Masked())
		}
		for _, e := range p.Endpoints {
			if _, err := netip.ParseAddrPort(e); err != nil {
				return bad("/peers/%d/endpoints: %q is not ip:port", i, e)
			}
		}
		if p.Carrier != "" { // a socket here: anywhere else, somebody could have this node's packets sent to them
			if a, err := netip.ParseAddrPort(p.Carrier); err != nil || !a.Addr().IsLoopback() || a.Port() == 0 {
				return bad("/peers/%d/carrier: %q is not a port of this machine's own loopback", i, p.Carrier)
			}
		}
		for _, s := range p.Allowed {
			q, ok := Range(s)
			if !ok {
				return bad("/peers/%d/allowed: %q is not a range", i, s)
			}
			given = append(given, q)
		}
	}
	// Two ranges are apart or one holds the other, so in this order an overlap is always between neighbours.
	slices.SortFunc(given, netip.Prefix.Compare)
	for i := 1; i < len(given); i++ {
		if given[i-1].Overlaps(given[i]) {
			return bad("/peers: %s and %s overlap: a range belongs to one node", given[i-1], given[i])
		}
	}
	ids := map[string]bool{}
	for i, mn := range r.Networks {
		if mn.NetworkId == "" || ids[mn.NetworkId] {
			return bad("/networks/%d/networkId: %q is empty or listed twice", i, mn.NetworkId)
		}
		ids[mn.NetworkId] = true
		for _, s := range mn.Remote {
			if _, ok := Range(s); !ok {
				return bad("/networks/%d/remote: %q is not a range", i, s)
			}
		}
	}
	for i, rt := range r.Routers {
		if a, err := netip.ParseAddr(rt.Address); err != nil || !addr.Contains(a) || a == addr.Addr() {
			return bad("/routers/%d/address: %q is not another node's address in %s", i, rt.Address, addr.Masked())
		}
		for _, id := range rt.Networks {
			if !ids[id] {
				return bad("/routers/%d/networks: %q is not in /networks", i, id)
			}
		}
	}
	return nil
}

// Range reads one range: masked, and not everything.
func Range(s string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
	return p, err == nil && p == p.Masked() && p.Bits() > 0 && !p.Addr().Is4In6()
}

// NetworkRanges reads the ranges the core assigned to a network, a /24 and a
// /64; one that was not given is invalid.
func NetworkRanges(s *networkv1.NetworkSpec) (v4, v6 netip.Prefix, err error) {
	bad := func(path, v, want string) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: %q is not %s", path, v, want))
	}
	if s.Ipv4Cidr != "" {
		p, ok := Range(s.Ipv4Cidr)
		if !ok || !p.Addr().Is4() || p.Bits() != 24 {
			return v4, v6, bad("/ipv4Cidr", s.Ipv4Cidr, "an IPv4 /24, like 10.89.7.0/24")
		}
		v4 = p
	}
	if s.Ipv6Cidr != "" {
		p, ok := Range(s.Ipv6Cidr)
		if !ok || !p.Addr().Is6() || p.Bits() != 64 {
			return v4, v6, bad("/ipv6Cidr", s.Ipv6Cidr, "an IPv6 /64, like fd12:3456:789a:7::/64")
		}
		v6 = p
	}
	return v4, v6, nil
}
