//go:build linux

package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
)

// meshPortTries is how many ports after the wanted one are tried when it is taken.
const meshPortTries = 20

const (
	forward4 = "/proc/sys/net/ipv4/ip_forward"
	forward6 = "/proc/sys/net/ipv6/conf/all/forwarding"
)

func sysctlOn(path string) bool {
	v, _ := os.ReadFile(path)
	return strings.TrimSpace(string(v)) == "1"
}

func (l *linux) hasIPv6() bool {
	v, err := os.ReadFile("/proc/sys/net/ipv6/conf/all/disable_ipv6")
	return err == nil && strings.TrimSpace(string(v)) != "1"
}

func (l *linux) forwards6() bool { return l.hasIPv6() && sysctlOn(forward6) }

func (l *linux) dropAddress(ctx context.Context, dev string, gw netip.Prefix) error {
	if _, err := l.run(ctx, "", "ip", "addr", "del", gw.String(), "dev", dev); err != nil && !notFound(err) && !strings.Contains(err.Error(), "Cannot assign requested address") {
		return err
	}
	return nil
}

// ensureMesh brings the interface to s without a break for the peers that stay:
// what is right already is not touched, and nothing is taken down first.
func (l *linux) ensureMesh(ctx context.Context, s meshSpec) (uint32, error) {
	if _, err := exec.LookPath("wg"); err != nil {
		return 0, errNoWG
	}
	if !sysctlOn(forward4) {
		if !s.Forward {
			return 0, errors.New("IPv4 forwarding is off, so nothing passes between this machine's containers and the other nodes: run `sysctl -w net.ipv4.ip_forward=1` (and add it to /etc/sysctl.d/), or turn on \"Turn on IP forwarding\" in the net/bridge settings")
		}
		if err := os.WriteFile(forward4, []byte("1"), 0o644); err != nil {
			return 0, fmt.Errorf("turn on IPv4 forwarding: %w. Run `sysctl -w net.ipv4.ip_forward=1` by hand", err)
		}
	}
	if !l.linkExists(ctx, s.Dev) {
		if _, err := l.run(ctx, "", "ip", "link", "add", "dev", s.Dev, "type", "wireguard"); err != nil {
			if m := err.Error(); strings.Contains(m, "Unknown device type") || strings.Contains(m, "not supported") {
				return 0, fmt.Errorf("%w. The kernel has no WireGuard: run `modprobe wireguard` (Linux 5.6 and later have it built in; on older ones install the package wireguard-dkms)", err)
			}
			return 0, err
		}
	}
	// The key goes through stdin so it never shows in the process list.
	if _, err := l.run(ctx, mesh.Clamped(s.PrivateKey)+"\n", "wg", "set", s.Dev, "private-key", "/dev/stdin"); err != nil {
		return 0, err
	}
	if err := l.meshSetPeers(ctx, s); err != nil {
		return 0, err
	}
	if err := l.meshAddress(ctx, s); err != nil {
		return 0, err
	}
	port, err := l.meshPort(ctx, s)
	if err != nil {
		return 0, err
	}
	return port, l.meshRoutes(ctx, s)
}

// meshPort takes the wanted port, or the next free one, and brings the
// interface up on it: the socket is only opened then.
func (l *linux) meshPort(ctx context.Context, s meshSpec) (uint32, error) {
	taken := func(err error) bool { return strings.Contains(err.Error(), "in use") }
	for port := s.Port; port <= min(65535, s.Port+meshPortTries); port++ {
		_, err := l.run(ctx, "", "wg", "set", s.Dev, "listen-port", strconv.Itoa(int(port)))
		if err == nil {
			_, err = l.run(ctx, "", "ip", "link", "set", "dev", s.Dev, "mtu", strconv.Itoa(s.MTU), "up")
		}
		if err == nil {
			return port, nil
		}
		if !taken(err) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("%w from %d to %d: another program on this machine holds them (see which: ss -lunp). Choose another start: kild config set mesh.listen_port <port>", errMeshPort, s.Port, min(65535, s.Port+meshPortTries))
}

// meshSetPeers leaves exactly the wanted peers, in one command. The kernel moves a
// range that changes hands from one peer to the other, so it never has two owners.
func (l *linux) meshSetPeers(ctx context.Context, s meshSpec) error {
	have, err := l.meshPeers(ctx, s.Dev)
	if err != nil {
		return err
	}
	args, want := []string{"set", s.Dev}, map[string]bool{}
	for _, p := range s.Peers {
		want[p.PublicKey] = true
		h, known := have[p.PublicKey]
		allowed := slices.Clone(p.Allowed)
		slices.Sort(allowed)
		keep := keepaliveArg(s.Keepalive)
		first := p.Carrier
		if len(p.Endpoints) > 0 {
			first = p.Endpoints[0]
		}
		endpoint := h.Endpoint == "" && first != ""
		if known && !endpoint && h.Keepalive == keep && slices.Equal(h.Allowed, allowed) {
			continue
		}
		args = append(args, "peer", p.PublicKey, "persistent-keepalive", keep, "allowed-ips", strings.Join(allowed, ","))
		if endpoint { // a known one is the kernel's own business: it follows a peer that moves
			args = append(args, "endpoint", first)
		}
	}
	for k := range have {
		if !want[k] {
			args = append(args, "peer", k, "remove")
		}
	}
	if len(args) == 2 {
		return nil
	}
	_, err = l.run(ctx, "", "wg", args...)
	return err
}

func (l *linux) meshAddress(ctx context.Context, s meshSpec) error {
	out, err := l.run(ctx, "", "ip", "-j", "-4", "addr", "show", "dev", s.Dev)
	if err != nil {
		return err
	}
	var ifs []struct {
		Addr []struct {
			Local     string `json:"local"`
			PrefixLen int    `json:"prefixlen"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal([]byte(out), &ifs); err != nil {
		return fmt.Errorf("read `ip -j addr show dev %s`: %w", s.Dev, err)
	}
	var old []string
	for _, i := range ifs {
		for _, a := range i.Addr {
			if got := fmt.Sprintf("%s/%d", a.Local, a.PrefixLen); got != s.Address.String() && a.Local != "" {
				old = append(old, got)
			}
		}
	}
	for _, a := range old {
		if _, err := l.run(ctx, "", "ip", "addr", "del", a, "dev", s.Dev); err != nil {
			return err
		}
	}
	_, err = l.run(ctx, "", "ip", "addr", "replace", s.Address.String(), "dev", s.Dev)
	return err
}

// meshRoutes leaves one route per range of a peer: WireGuard itself routes
// nothing. The nodes' own addresses are covered by the interface's.
func (l *linux) meshRoutes(ctx context.Context, s meshSpec) error {
	want := map[string]bool{}
	for _, p := range s.Peers {
		for _, a := range p.Allowed {
			if q, err := netip.ParsePrefix(a); err == nil && !s.Address.Contains(q.Addr()) && (q.Addr().Is4() || l.hasIPv6()) {
				want[q.String()] = true
			}
		}
	}
	var batch []string
	for _, fam := range []string{"-4", "-6"} {
		if fam == "-6" && !l.hasIPv6() {
			continue
		}
		out, err := l.run(ctx, "", "ip", "-j", fam, "route", "show", "dev", s.Dev)
		if err != nil {
			return err
		}
		var rs []struct {
			Dst      string `json:"dst"`
			Protocol string `json:"protocol"`
		}
		if strings.TrimSpace(out) != "" {
			if err := json.Unmarshal([]byte(out), &rs); err != nil {
				return fmt.Errorf("read `ip -j route show dev %s`: %w", s.Dev, err)
			}
		}
		for _, r := range rs {
			if r.Protocol == "kernel" {
				continue
			}
			if want[r.Dst] {
				delete(want, r.Dst)
			} else {
				batch = append(batch, "route del "+r.Dst+" dev "+s.Dev)
			}
		}
	}
	for r := range want {
		batch = append(batch, "route replace "+r+" dev "+s.Dev)
	}
	if len(batch) == 0 {
		return nil
	}
	slices.Sort(batch) // "del" before "replace"
	_, err := l.run(ctx, strings.Join(batch, "\n")+"\n", "ip", "-batch", "-")
	return err
}

func (l *linux) meshPeers(ctx context.Context, dev string) (map[string]wgPeer, error) {
	out, err := l.run(ctx, "", "wg", "show", dev, "dump")
	if err != nil {
		return nil, err
	}
	return parseMeshDump(out), nil
}

func keepaliveArg(seconds uint32) string {
	if seconds == 0 {
		return "off"
	}
	return strconv.Itoa(int(seconds))
}

// meshRestart is one command, so the peer's ranges are never without it for longer than the kernel needs.
func (l *linux) meshRestart(ctx context.Context, dev string, keepalive uint32, p *networkv1.MeshPeer, endpoint string) error {
	_, err := l.run(ctx, "", "wg", "set", dev, "peer", p.PublicKey, "remove",
		"peer", p.PublicKey, "endpoint", endpoint, "persistent-keepalive", keepaliveArg(keepalive), "allowed-ips", strings.Join(p.Allowed, ","))
	return err
}

func (l *linux) meshEndpoint(ctx context.Context, dev, key, endpoint string) error {
	_, err := l.run(ctx, "", "wg", "set", dev, "peer", key, "endpoint", endpoint)
	return err
}

func (l *linux) setMTU(ctx context.Context, dev string, mtu int) error {
	_, err := l.run(ctx, "", "ip", "link", "set", "dev", dev, "mtu", strconv.Itoa(mtu))
	return err
}

// linkMTU is the size of the interface packets for addr leave by. Nothing is
// sent: connecting a UDP socket only looks the route up.
func (l *linux) linkMTU(_ context.Context, addr netip.Addr) int {
	c, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 9)))
	if err != nil {
		return 0
	}
	local := c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	_ = c.Close()
	has := func(i *net.Interface) bool {
		addrs, _ := i.Addrs()
		return i.Flags&net.FlagLoopback == 0 && slices.ContainsFunc(addrs, func(a net.Addr) bool {
			p, err := netip.ParsePrefix(a.String())
			return err == nil && p.Addr().Unmap() == local
		})
	}
	// Asked for every peer at every look, and a server has an interface per container: the last answer first.
	if index, ok := l.linkOf.Load(local); ok {
		if i, err := net.InterfaceByIndex(index.(int)); err == nil && has(i) {
			return i.MTU
		}
		l.linkOf.Delete(local)
	}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if has(&i) {
			l.linkOf.Store(local, i.Index)
			return i.MTU
		}
	}
	return 0
}

func (l *linux) meshArrivals(ctx context.Context, table string) map[netip.Addr]bool {
	got := map[netip.Addr]bool{}
	for _, f := range families {
		if out, err := l.run(ctx, "", "nft", "-j", "list", "set", "inet", table, meshArrivedSet+f.suffix); err == nil {
			for _, a := range parseArrivals([]byte(out)) {
				got[a] = true
			}
		}
	}
	return got
}

func (l *linux) meshMute(ctx context.Context, table string, ports []uint16, d time.Duration) error {
	script := fmt.Sprintf("flush set inet %s %s\n", table, meshMutedSet)
	for _, p := range ports {
		script += fmt.Sprintf("add element inet %s %s { %d timeout %dms }\n", table, meshMutedSet, p, d.Milliseconds())
	}
	_, err := l.run(ctx, script, "nft", "-f", "-")
	return err
}

func (l *linux) meshRefused(ctx context.Context, table string) (uint64, bool) {
	out, err := l.run(ctx, "", "nft", "-j", "list", "counter", "inet", table, meshRefusedCounter)
	if err != nil {
		return 0, !notFound(err)
	}
	return parseRefused([]byte(out)), true
}

// hostFirewall names the tool that manages this machine's own firewall, for the command that opens a port.
func (l *linux) hostFirewall() networkv1.HostFirewall {
	if b, err := os.ReadFile("/etc/ufw/ufw.conf"); err == nil && strings.Contains(strings.ToLower(string(b)), "\nenabled=yes") {
		return networkv1.HostFirewall_HOST_FIREWALL_UFW
	}
	for _, p := range []string{"/run/firewalld.pid", "/run/firewalld"} {
		if _, err := os.Stat(p); err == nil {
			return networkv1.HostFirewall_HOST_FIREWALL_FIREWALLD
		}
	}
	return networkv1.HostFirewall_HOST_FIREWALL_UNSPECIFIED
}

// ping sends every echo at once.
func (l *linux) ping(ctx context.Context, from netip.Addr, to []echo, timeout time.Duration) []time.Duration {
	out := make([]time.Duration, len(to))
	if len(to) == 0 {
		return out
	}
	c, err := icmp.ListenPacket("ip4:icmp", from.String())
	if err != nil {
		return out
	}
	defer func() { _ = c.Close() }()
	if d, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(d))
	}
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	id := int(time.Now().UnixNano()) & 0xffff
	sent := make([]time.Time, len(to))
	waiting := 0
	for i, e := range to {
		msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Seq: i, Data: make([]byte, e.size)}}
		b, err := msg.Marshal(nil)
		if err != nil {
			continue
		}
		sent[i] = time.Now()
		if _, err := c.WriteTo(b, &net.IPAddr{IP: e.to.AsSlice()}); err == nil {
			waiting++
		}
	}
	buf := make([]byte, 1<<16)
	for waiting > 0 {
		n, src, err := c.ReadFrom(buf)
		if err != nil {
			return out
		}
		msg, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		e, ok := msg.Body.(*icmp.Echo)
		if !ok || e.ID != id || e.Seq < 0 || e.Seq >= len(to) || src.String() != to[e.Seq].to.String() {
			continue
		}
		if out[e.Seq] == 0 {
			out[e.Seq] = max(time.Since(sent[e.Seq]), 1)
			waiting--
		}
	}
	return out
}
