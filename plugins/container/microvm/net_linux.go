//go:build linux

package microvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/plugins/hostreq"
)

// inNetns runs f on a thread that joined the network namespace at path. What f
// starts inherits it. The thread is never used again, so nothing else ever
// runs in that namespace.
func inNetns(path string, f func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- &os.PathError{Op: "open", Path: path, Err: err}
			return
		}
		err = unix.Setns(fd, unix.CLONE_NEWNET)
		_ = unix.Close(fd)
		if err != nil {
			ch <- fmt.Errorf("join the network namespace %s: %w", path, err)
			return
		}
		ch <- f()
	}()
	return <-ch
}

func tool(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		fix := hostreq.IPRoute.Fix()
		if name == "nft" {
			fix = hostreq.NFTables.Fix()
		}
		return nil, fmt.Errorf("%s is missing on this machine. %s", name, fix)
	case err != nil:
		return nil, fmt.Errorf("`%s %s` failed (%w): %s", name, strings.Join(args, " "), err, printable(stderr.String(), 600))
	}
	return out, nil
}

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
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list the workload's network interfaces: %w", err)
	}
	var n *guestNet
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 || i.Name == tapName || len(i.HardwareAddr) != 6 {
			continue
		}
		this := &guestNet{Dev: i.Name, MAC: i.HardwareAddr.String(), MTU: i.MTU}
		own := false
		as, err := i.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read the addresses of %s: %w", i.Name, err)
		}
		for _, a := range as {
			p, err := netip.ParsePrefix(a.String())
			if err == nil {
				this.Addresses = append(this.Addresses, netip.PrefixFrom(p.Addr().Unmap(), p.Bits()))
				own = own || !p.Addr().IsLinkLocalUnicast()
			}
		}
		if n == nil || own {
			n = this
		}
		if own { // not the cable's other end, which probeNet has in the same namespace
			break
		}
	}
	if n == nil {
		return nil, errors.New("the workload's network namespace has no interface: its network was detached. Redeploy the service, which attaches it again")
	}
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
