//go:build !linux

package bridge

import (
	"context"
	"errors"
	"net/netip"
	"runtime"
	"time"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// errNotLinux explains why the component cannot run here.
var errNotLinux = errors.New("net/bridge needs Linux (bridges, network namespaces and nftables), and this is " + runtime.GOOS +
	": run Kild on a Linux host or in WSL2, or use net/fake for development on this machine")

type unsupported struct{}

func newDataplane() dataplane { return unsupported{} }

func (unsupported) preflight(context.Context, *Config) error { return errNotLinux }
func (unsupported) hostPrefixes(context.Context, string) ([]netip.Prefix, error) {
	return nil, errNotLinux
}
func (unsupported) ensureBridge(context.Context, string, []netip.Prefix, int) error {
	return errNotLinux
}
func (unsupported) dropAddress(context.Context, string, netip.Prefix) error { return errNotLinux }
func (unsupported) deleteLink(context.Context, string) error                { return errNotLinux }
func (unsupported) ensureWorkload(context.Context, workloadSpec) (string, error) {
	return "", errNotLinux
}
func (unsupported) deleteWorkload(context.Context, string, string) error { return errNotLinux }
func (unsupported) applyRules(context.Context, string, string) error     { return errNotLinux }
func (unsupported) readCounters(context.Context, string) (counters, error) {
	return counters{}, errNotLinux
}
func (unsupported) forgetCounters(context.Context, string, []netip.Addr) error { return errNotLinux }
func (unsupported) sweep(context.Context, string, map[string]bool, map[string]bool) error {
	return errNotLinux
}
func (unsupported) resolverAddr(netip.Addr) string { return "" }
func (unsupported) countsBridgedTraffic() bool     { return false }

func (unsupported) ensurePath(context.Context, pathSpec) error            { return errNotLinux }
func (unsupported) deletePath(context.Context, pathSpec) error            { return errNotLinux }
func (unsupported) allowLearned(context.Context, string, []learned) error { return errNotLinux }
func (unsupported) forgetLearned(context.Context, string, []netip.Addr, map[netip.Addr]bool) error {
	return errNotLinux
}
func (unsupported) probe(context.Context, string, netip.Addr, string, time.Duration, int) (int, string, error) {
	return 0, "", errNotLinux
}

func (unsupported) ensureConnect(context.Context, connectSpec) error { return errNotLinux }
func (unsupported) connectStatus(context.Context, string) ([]*networkv1.ConnectPeerStatus, error) {
	return nil, errNotLinux
}

func (unsupported) ensureMesh(context.Context, meshSpec) (uint32, error) { return 0, errNotLinux }
func (unsupported) meshPeers(context.Context, string) (map[string]wgPeer, error) {
	return nil, errNotLinux
}
func (unsupported) meshEndpoint(context.Context, string, string, string) error { return errNotLinux }
func (unsupported) meshRestart(context.Context, string, uint32, *networkv1.MeshPeer, string) error {
	return errNotLinux
}
func (unsupported) setMTU(context.Context, string, int) error                { return errNotLinux }
func (unsupported) linkMTU(context.Context, netip.Addr) int                  { return 0 }
func (unsupported) meshArrivals(context.Context, string) map[netip.Addr]bool { return nil }
func (unsupported) meshRefused(context.Context, string) (uint64, bool)       { return 0, true }
func (unsupported) meshMute(context.Context, string, []uint16, time.Duration) error {
	return errNotLinux
}
func (unsupported) ping(_ context.Context, _ netip.Addr, to []echo, _ time.Duration) []time.Duration {
	return make([]time.Duration, len(to))
}
func (unsupported) hasIPv6() bool   { return false }
func (unsupported) forwards6() bool { return false }
func (unsupported) hostFirewall() networkv1.HostFirewall {
	return networkv1.HostFirewall_HOST_FIREWALL_UNSPECIFIED
}
