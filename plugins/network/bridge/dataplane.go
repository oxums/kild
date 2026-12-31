package bridge

import (
	"context"
	"net/netip"
	"time"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// dataplane is everything net/bridge asks of the host. The Linux one drives
// `ip` and `nft`; tests use an in-memory one.
type dataplane interface {
	// preflight checks root, tools and kernel settings, with the fix in the error.
	preflight(ctx context.Context, c *Config) error
	// hostPrefixes lists networks on the host that are not ours (addresses and routes).
	hostPrefixes(ctx context.Context, prefix string) ([]netip.Prefix, error)
	// ensureBridge creates the bridge and gives it these gateways; it removes none (dropAddress does).
	ensureBridge(ctx context.Context, name string, gws []netip.Prefix, mtu int) error
	dropAddress(ctx context.Context, dev string, gw netip.Prefix) error
	deleteLink(ctx context.Context, name string) error
	// ensureWorkload creates the namespace and veth, idempotently, and returns the namespace path.
	ensureWorkload(ctx context.Context, w workloadSpec) (string, error)
	deleteWorkload(ctx context.Context, ns, veth string) error
	applyRules(ctx context.Context, table, script string) error
	readCounters(ctx context.Context, table string) (counters, error)
	forgetCounters(ctx context.Context, table string, addrs []netip.Addr) error
	// sweep removes links and namespaces named with prefix that are not kept.
	sweep(ctx context.Context, prefix string, keepLinks, keepNS map[string]bool) error
	// resolverAddr is where a network's resolver listens, given its gateway.
	resolverAddr(gw netip.Addr) string
	// countsBridgedTraffic reports whether traffic inside a bridge reaches nftables.
	countsBridgedTraffic() bool

	// Egress (D89, egress.go).
	// ensurePath brings up an l3 egress path idempotently: a WireGuard device,
	// its routing table and its ip rules (pathRules).
	ensurePath(ctx context.Context, p pathSpec) error
	deletePath(ctx context.Context, p pathSpec) error
	// allowLearned adds (workload, address) pairs to the DNS-learned allow set.
	allowLearned(ctx context.Context, table string, els []learned) error
	// forgetLearned removes these workloads' pairs from it, but for the addresses to keep.
	forgetLearned(ctx context.Context, table string, workloads []netip.Addr, keep map[netip.Addr]bool) error
	// probe fetches url from inside namespace ns, resolving through gw.
	probe(ctx context.Context, ns string, gw netip.Addr, url string, timeout time.Duration, max int) (status int, body string, err error)

	// kild connect's tunnel mode (connect.go).
	// ensureConnect brings up the WireGuard interface idempotently and syncs its peers exactly.
	ensureConnect(ctx context.Context, s connectSpec) error
	// connectStatus reads the peers' handshakes and transfer counters.
	connectStatus(ctx context.Context, dev string) ([]*networkv1.ConnectPeerStatus, error)

	// The private network between nodes (mesh.go).
	// ensureMesh brings the interface, its peers and its routes to s and answers the port in use.
	ensureMesh(ctx context.Context, s meshSpec) (uint32, error)
	// meshPeers reads the peers by public key.
	meshPeers(ctx context.Context, dev string) (map[string]wgPeer, error)
	meshEndpoint(ctx context.Context, dev, key, endpoint string) error
	// meshRestart makes the kernel forget what it had with a peer and start a handshake now.
	meshRestart(ctx context.Context, dev string, keepalive uint32, p *networkv1.MeshPeer, endpoint string) error
	setMTU(ctx context.Context, dev string, mtu int) error
	// linkMTU is the size of the interface packets for addr leave by; 0: not known.
	linkMTU(ctx context.Context, addr netip.Addr) int
	// meshArrivals lists where packets for the mesh's port came from lately.
	meshArrivals(ctx context.Context, table string) map[netip.Addr]bool
	// meshRefused counts packets from the mesh that nothing allows; false when the rules are not there.
	meshRefused(ctx context.Context, table string) (uint64, bool)
	// meshMute drops what comes from these ports of this machine's loopback to the mesh's port, for d; from all others it passes again.
	meshMute(ctx context.Context, table string, ports []uint16, d time.Duration) error
	// ping measures the round trip of each echo that is answered within timeout; 0: it was not.
	ping(ctx context.Context, from netip.Addr, to []echo, timeout time.Duration) []time.Duration
	hasIPv6() bool   // the machine has IPv6 at all
	forwards6() bool // and passes it on between interfaces
	hostFirewall() networkv1.HostFirewall
}

type workloadSpec struct {
	NS, Veth, Bridge string
	IP4, IP6         netip.Prefix // address with the network's prefix length
	GW4, GW6         netip.Addr
	Reach6           netip.Prefix // where IPv6 goes at all; invalid: everywhere
	MTU              int
	UnprivPortStart  int // net.ipv4.ip_unprivileged_port_start in the namespace; -1 leaves it
}
