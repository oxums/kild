package bridge

import (
	"context"
	"net/netip"
)

// dataplane is everything net/bridge asks of the host. The Linux one drives
// `ip` and `nft`; tests use an in-memory one.
type dataplane interface {
	// preflight checks root, tools and kernel settings, with the fix in the error.
	preflight(ctx context.Context, c *Config) error
	// hostPrefixes lists networks on the host that are not ours (addresses and routes).
	hostPrefixes(ctx context.Context, prefix string) ([]netip.Prefix, error)
	ensureBridge(ctx context.Context, name string, gw4, gw6 netip.Prefix, mtu int) error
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
}

type workloadSpec struct {
	NS, Veth, Bridge string
	IP4, IP6         netip.Prefix // address with the network's prefix length
	GW4, GW6         netip.Addr
	MTU              int
	UnprivPortStart  int // net.ipv4.ip_unprivileged_port_start in the namespace; -1 leaves it
}
