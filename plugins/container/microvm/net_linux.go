//go:build linux

package microvm

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

var (
	inNetns = vmnet.In
	tool    = vmnet.Tool
)

// makeNet makes the tap in this process's network namespace and joins it to
// the namespace's interface. The tap belongs to the VM's user, the only one
// besides root that can open it.
func makeNet(ctx context.Context, uid uint32) (*guestNet, error) {
	n, err := readNet(ctx)
	if err != nil {
		return nil, err
	}
	rules, err := n.nftRules()
	if err != nil {
		return nil, fmt.Errorf("the workload's network interface %s cannot be given to a VM: %w. Redeploy the service, which attaches its network again", n.Dev, err)
	}
	dropTap(ctx)
	id := strconv.FormatUint(uint64(uid), 10)
	if _, err := tool(ctx, "", "ip", "tuntap", "add", "dev", tapName, "mode", "tap", "user", id, "group", id, "vnet_hdr"); err != nil {
		return nil, fmt.Errorf("make the VM's network device: %w. If it says the device is missing, load the kernel's module: sudo modprobe tun", err)
	}
	// This side of the tap is only a wire: the host's network stack has no business on it.
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+tapName+"/disable_ipv6", []byte("1"), 0)
	if _, err := tool(ctx, "", "ip", "link", "set", "dev", tapName, "mtu", strconv.Itoa(n.MTU), "arp", "off", "up"); err != nil {
		return nil, fmt.Errorf("turn the VM's network device on: %w", err)
	}
	if _, err := tool(ctx, rules, "nft", "-f", "-"); err != nil {
		return nil, fmt.Errorf("connect the VM to its network: %w. It needs the kernel module nft_fwd_netdev: sudo modprobe nft_fwd_netdev", err)
	}
	return n, nil
}

func dropTap(ctx context.Context) {
	_, _ = tool(ctx, "", "nft", "delete", "table", "netdev", nftTable)
	if _, err := net.InterfaceByName(tapName); err == nil {
		_, _ = tool(ctx, "", "ip", "link", "del", tapName)
	}
}

// readNet reads the namespace's interface, which the network component made.
func readNet(ctx context.Context) (*guestNet, error) {
	l, err := vmnet.Read(tapName)
	if err != nil {
		return nil, err
	}
	n := &guestNet{Dev: l.Dev, MAC: l.MAC, MTU: l.MTU, Addresses: l.Addresses}
	v4, err := tool(ctx, "", "ip", "-j", "-4", "route", "show")
	if err != nil {
		return nil, err
	}
	v6, err := tool(ctx, "", "ip", "-j", "-6", "route", "show")
	if err != nil { // a kernel without IPv6
		v6 = nil
	}
	if n.Routes, err = parseRoutes(n.Dev, v4, v6); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(portFile); err == nil {
		n.PortStart = strings.TrimSpace(string(b))
	}
	return n, nil
}
