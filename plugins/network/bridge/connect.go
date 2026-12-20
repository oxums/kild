package bridge

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

// kild connect's tunnel mode (D211, D264): one WireGuard interface per
// environment network that laptops join as peers. The desired state (key,
// address, port, peers) is saved with the network, so reconcile brings it
// back after an agent restart before the core calls again. The firewall
// (nft.go, chains cn_out and cn_in) confines a peer to its own network's
// bridge and the network's resolver.
//
// The interface is set up the way wg(8) and wg-quick(8) do it: `ip link add
// type wireguard`, `wg set` with the private key read from a file (stdin
// here, never argv), `ip address`, `ip link set mtu up`. wg-quick's default
// MTU is the route's 1500 minus WireGuard's 80 bytes of overhead, 1420.

// connectSpec is one network's tunnel interface as the host sees it.
type connectSpec struct {
	Dev        string
	PrivateKey string
	Address    netip.Prefix // the interface's own address with the pool's prefix
	ListenPort uint32
	MTU        int
	Peers      []*networkv1.ConnectPeer
}

// errNoWG is returned by the data plane when the `wg` command is missing.
var errNoWG = errors.New("the `wg` command is not installed")

func (n *network) connectDev(index int) string {
	return n.prefix + "c" + strconv.FormatInt(int64(index), 36)
}

// connectErr turns a host failure into what happened, why and the fix.
func connectErr(err error, port uint32) error {
	msg := err.Error()
	var why string
	switch {
	case errors.Is(err, errNoWG):
		why = "kild connect's tunnel mode needs the `wg` command (wireguard-tools) on this node, which is not installed. " + hostreq.WireGuard.Fix()
	case strings.Contains(msg, "Unknown device type") || strings.Contains(msg, "not supported"):
		why = msg + ". The kernel has no WireGuard module: run `modprobe wireguard` (Linux 5.6+ has it built in; on older kernels install wireguard-dkms)"
	case strings.Contains(msg, "Address already in use"):
		why = fmt.Sprintf("UDP port %d is already in use on this node: another WireGuard interface or program holds it (check with: ss -lunp | grep ':%d '). Pick another base port with the setting connect.wireguard.port", port, port)
	default:
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(why))
}

func wgKey(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

// checkConnect validates a request that sets up an interface.
func checkConnect(r *networkv1.SetConnectRequest) error {
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	if !wgKey(r.PrivateKey) {
		return bad("/privateKey: not a WireGuard key (base64 of 32 bytes): generate one with `wg genkey`")
	}
	addr, err := netip.ParsePrefix(r.Address)
	if err != nil || !addr.Addr().Is4() || addr.Bits() > 30 {
		return bad("/address: %q is not an IPv4 address with a prefix of /30 or wider, like 10.249.3.1/24", r.Address)
	}
	if r.ListenPort < 1 || r.ListenPort > 65535 {
		return bad("/listenPort: %d is not a UDP port (1-65535): set connect.wireguard.port to a free port", r.ListenPort)
	}
	pool := addr.Masked()
	keys, addrs := map[string]bool{}, map[netip.Addr]bool{addr.Addr(): true}
	for i, p := range r.Peers {
		if !wgKey(p.PublicKey) {
			return bad("/peers/%d/publicKey: %q is not a WireGuard key (base64 of 32 bytes): the laptop prints it with `wg pubkey`", i, p.PublicKey)
		}
		if keys[p.PublicKey] {
			return bad("/peers/%d/publicKey: %s is listed twice: each laptop joins once", i, p.PublicKey)
		}
		keys[p.PublicKey] = true
		a, err := netip.ParsePrefix(p.Address)
		if err != nil || !a.Addr().Is4() || a.Bits() != 32 || !pool.Contains(a.Addr()) {
			return bad("/peers/%d/address: %q is not a /32 inside %s, like %s", i, p.Address, pool, netip.PrefixFrom(v4add(pool.Addr(), 7), 32))
		}
		if addrs[a.Addr()] {
			return bad("/peers/%d/address: %s is already the interface's or another peer's: give each peer its own address", i, a.Addr())
		}
		addrs[a.Addr()] = true
	}
	return nil
}

func (n *network) connectSpec(ns *netState) connectSpec {
	c := ns.connect
	mtu := n.cfg.Get().ConnectMTU
	if mtu <= 0 {
		mtu = 1420
	}
	return connectSpec{Dev: n.connectDev(ns.index), PrivateKey: c.PrivateKey, Address: netip.MustParsePrefix(c.Address),
		ListenPort: c.ListenPort, MTU: mtu, Peers: c.Peers}
}

// ensureConnect brings a network's tunnel up. Callers hold n.mu.
func (n *network) ensureConnect(ctx context.Context, ns *netState) error {
	s := n.connectSpec(ns)
	if err := checkIfname(s.Dev); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err := n.dp.ensureConnect(ctx, s); err != nil {
		ns.connectUp = false
		return connectErr(err, s.ListenPort)
	}
	ns.connectUp = true
	return nil
}

// SetConnect makes a network's tunnel interface match the request.
func (n *network) SetConnect(ctx context.Context, req *connect.Request[networkv1.SetConnectRequest]) (*connect.Response[networkv1.SetConnectResponse], error) {
	r := req.Msg
	if r.NetworkId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/networkId: network id is required"))
	}
	if r.PrivateKey != "" {
		if err := checkConnect(r); err != nil {
			return nil, err
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.broken != nil {
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	ns, ok := n.nets[r.NetworkId]
	if !ok {
		if r.PrivateKey == "" {
			return connect.NewResponse(&networkv1.SetConnectResponse{}), nil // nothing to remove
		}
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q on this node: deploy a service in that environment first, which creates it, then connect again", r.NetworkId))
	}
	dev := n.connectDev(ns.index)
	old := ns.connect
	if r.PrivateKey == "" {
		if old == nil {
			return connect.NewResponse(&networkv1.SetConnectResponse{}), nil
		}
		if err := n.dp.deleteLink(ctx, dev); err != nil {
			return nil, internal(err)
		}
		ns.connect, ns.connectUp = nil, false
		if err := n.applyRules(ctx); err != nil {
			return nil, internal(err)
		}
		if err := n.save(); err != nil {
			return nil, internal(err)
		}
		n.env.Logger.Info("connect interface removed", "network", r.NetworkId, "device", dev)
		return connect.NewResponse(&networkv1.SetConnectResponse{}), nil
	}
	want := clone(r)
	if !ns.connectUp || !proto.Equal(old, want) {
		if old != nil && old.Address != want.Address {
			_ = n.dp.deleteLink(ctx, dev) // `ip address replace` would keep the old address beside the new one
		}
		ns.connect = want
		fail := func(err error) error {
			ns.connect, ns.connectUp = old, false
			return internal(err)
		}
		if err := n.ensureConnect(ctx, ns); err != nil {
			return nil, fail(err)
		}
		if err := n.applyRules(ctx); err != nil {
			return nil, fail(err)
		}
		if err := n.save(); err != nil {
			return nil, internal(err)
		}
		n.env.Logger.Info("connect interface set", "network", r.NetworkId, "device", dev, "peers", len(want.Peers))
	}
	return connect.NewResponse(&networkv1.SetConnectResponse{Device: dev, Peers: n.connectPeers(ctx, ns)}), nil
}

// connectPeers reads the peers' handshakes and bytes; when the host cannot
// say, every wanted peer is listed as never seen. Callers hold n.mu.
func (n *network) connectPeers(ctx context.Context, ns *netState) []*networkv1.ConnectPeerStatus {
	dev := n.connectDev(ns.index)
	got, err := n.dp.connectStatus(ctx, dev)
	if err == nil {
		return got
	}
	n.env.Logger.Warn("could not read the connect interface's peers", "device", dev, "err", err)
	out := make([]*networkv1.ConnectPeerStatus, 0, len(ns.connect.Peers))
	for _, p := range ns.connect.Peers {
		out = append(out, &networkv1.ConnectPeerStatus{PublicKey: p.PublicKey})
	}
	return out
}

// parseWGDump reads `wg show <dev> dump`: an interface line, then per peer
// public-key, preshared-key, endpoint, allowed-ips, latest-handshake,
// transfer-rx, transfer-tx, persistent-keepalive, tab separated (wg(8)).
func parseWGDump(out string) []*networkv1.ConnectPeerStatus {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	res := []*networkv1.ConnectPeerStatus{}
	for _, line := range lines[1:] {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) < 8 {
			continue
		}
		hs, _ := strconv.ParseInt(f[4], 10, 64)
		rx, _ := strconv.ParseUint(f[5], 10, 64)
		tx, _ := strconv.ParseUint(f[6], 10, 64)
		res = append(res, &networkv1.ConnectPeerStatus{PublicKey: f[0], LastHandshakeUnix: hs, RxBytes: rx, TxBytes: tx})
	}
	return res
}
