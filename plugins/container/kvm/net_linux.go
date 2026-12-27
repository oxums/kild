package kvm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/plugins/container/vmnet"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

type linuxNet struct{}

func newHostNet() hostNet { return linuxNet{} }

const (
	guardTable = "kild_vm_guard" // in the server's own namespace
	wireTable  = "kild_vm"       // in a machine's
)

func (linuxNet) Check() error {
	for _, r := range []require.Requirement{hostreq.IPRoute, hostreq.NFTables} {
		if _, err := exec.LookPath(r.Binaries[0]); err != nil {
			return fmt.Errorf("%s is missing on this server, and virtual machines need it for their network. %s", r.Name, r.Fix())
		}
	}
	return nil
}

// Guard keeps machines apart from the server's own network from the moment
// that Incus makes their tap until it is in its namespace.
func (linuxNet) Guard(ctx context.Context) error {
	rule := func(hook string) string {
		dir := "iifname"
		if hook == "output" {
			dir = "oifname"
		}
		return fmt.Sprintf("	chain %s { type filter hook %s priority -350; policy accept; %s %q drop; }\n", hook, hook, dir, tapPrefix+"*")
	}
	both := "	chain forward { type filter hook forward priority -350; policy accept; iifname \"" + tapPrefix + "*\" drop; oifname \"" + tapPrefix + "*\" drop; }\n"
	text := fmt.Sprintf("table inet %[1]s\ndelete table inet %[1]s\ntable inet %[1]s {\n%[2]s}\ntable arp %[1]s\ndelete table arp %[1]s\ntable arp %[1]s {\n%[3]s}\n",
		guardTable, rule("prerouting")+rule("output")+both, rule("input")+rule("output"))
	_, err := vmnet.Tool(ctx, text, "nft", "-f", "-")
	return err
}

func (linuxNet) Look(ctx context.Context, netns string) (*link, error) {
	var l *link
	err := vmnet.In(netns, func() error {
		v, err := vmnet.Read("")
		if err != nil {
			return err
		}
		l = &link{Link: *v}
		out, err := vmnet.Tool(ctx, "", "ip", "-j", "-4", "route", "show", "default")
		if err != nil {
			return err
		}
		var rs []struct {
			Gateway string `json:"gateway"`
			Dev     string `json:"dev"`
		}
		if len(out) > 0 {
			if err := json.Unmarshal(out, &rs); err != nil {
				return fmt.Errorf("read `ip -j route show default`: %w", err)
			}
		}
		for _, r := range rs {
			if a, err := netip.ParseAddr(r.Gateway); err == nil && r.Dev == l.Dev {
				l.Gateway = a
			}
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the environment's network is not there (%w). Deploy the machine again, which attaches it", err)
	}
	return l, err
}

func has(dev string) bool {
	_, err := net.InterfaceByName(dev)
	return err == nil
}

func (linuxNet) Join(ctx context.Context, netns, from, tap string, l *link, d *dhcp) (wire, bool, error) {
	rules, err := l.Rules(wireTable, tap)
	if err != nil {
		return nil, false, fmt.Errorf("the environment's network cannot be given to a machine: %w. Deploy it again, which attaches its network again", err)
	}
	fresh := has(tap)
	if fresh {
		// One of the same name is left from before the machine's restart: the new one could not move there.
		_ = vmnet.In(netns, func() error {
			if has(tap) {
				_, _ = vmnet.Tool(ctx, "", "ip", "link", "del", tap)
			}
			return nil
		})
		if _, err := vmnet.Tool(ctx, "", "ip", "link", "set", "dev", tap, "netns", netns); err != nil {
			return nil, false, fmt.Errorf("move the machine's network card into its network: %w", err)
		}
	}
	there := func() (ok bool) {
		_ = vmnet.In(netns, func() error { ok = has(tap); return nil })
		return ok
	}
	if !there() {
		moved := false
		if from != "" && from != netns {
			_ = vmnet.In(from, func() error {
				if has(tap) {
					_, err := vmnet.Tool(ctx, "", "ip", "link", "set", "dev", tap, "netns", netns)
					moved = err == nil
				}
				return nil
			})
		}
		if !moved {
			return nil, false, errNoTap
		}
	}
	w := &linuxWire{tap: tap, done: make(chan struct{})}
	err = vmnet.In(netns, func() error {
		// This side of the tap is only a wire: the server's network stack has no business on it.
		_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+tap+"/disable_ipv6", []byte("1"), 0)
		if _, err := vmnet.Tool(ctx, "", "ip", "link", "set", "dev", l.Dev, "address", l.MAC); err != nil {
			return fmt.Errorf("give the network the machine's MAC address: %w", err)
		}
		if _, err := vmnet.Tool(ctx, rules, "nft", "-f", "-"); err != nil {
			return fmt.Errorf("connect the machine to its network: %w. It needs the kernel module nft_fwd_netdev: sudo modprobe nft_fwd_netdev", err)
		}
		if _, err := vmnet.Tool(ctx, "", "ip", "link", "set", "dev", tap, "mtu", strconv.Itoa(l.MTU), "arp", "off", "up"); err != nil {
			return fmt.Errorf("turn the machine's network card on: %w", err)
		}
		return w.open(tap)
	})
	if err != nil {
		return nil, false, err
	}
	go w.serve(d)
	return w, fresh, nil
}

// linuxWire hears what a tap's machine says and answers its DHCP requests.
type linuxWire struct {
	tap   string
	fd    int
	asked atomic.Bool
	done  chan struct{}
	once  sync.Once
}

func htons(v uint16) uint16 { return binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, v)) }

// onlyDHCP lets ARP and UDP to port 67 through, so that a busy machine does not
// have every packet read here.
var onlyDHCP = []unix.SockFilter{
	{Code: 0x28, K: 12},                      // ldh [12]: the type
	{Code: 0x15, Jt: 7, K: 0x0806},           // ARP: take
	{Code: 0x15, Jf: 5, K: 0x0800},           // not IPv4: leave
	{Code: 0x30, K: 23},                      // ldb [23]: the protocol
	{Code: 0x15, Jf: 3, K: unix.IPPROTO_UDP}, // not UDP: leave
	{Code: 0xb1, K: 14},                      // ldxb 4*([14]&0xf): the IP header's length
	{Code: 0x48, K: 16},                      // ldh [x+16]: the port
	{Code: 0x15, Jt: 1, K: 67},               // 67: take
	{Code: 0x06, K: 0},                       // leave
	{Code: 0x06, K: maxFrame},                // take
}

func (w *linuxWire) open(tap string) error {
	i, err := net.InterfaceByName(tap)
	if err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0) // hears nothing until bound
	if err != nil {
		return fmt.Errorf("listen on the machine's network card: %w", err)
	}
	prog := unix.SockFprog{Len: uint16(len(onlyDHCP)), Filter: (*unix.SockFilter)(unsafe.Pointer(&onlyDHCP[0]))} //nolint:gosec // ten instructions
	tv := unix.NsecToTimeval(int64(time.Second))
	err = errors.Join(unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog), unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv),
		unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: i.Index}))
	if err != nil {
		_ = unix.Close(fd)
		return fmt.Errorf("listen on the machine's network card: %w", err)
	}
	w.fd = fd
	return nil
}

// serve ends when Close is called or the tap is deleted. A new QEMU alone does
// not end it: Incus makes taps that stay, and does not find this one here.
func (w *linuxWire) serve(d *dhcp) {
	defer func() { w.Close(); _ = unix.Close(w.fd) }()
	buf := make([]byte, maxFrame)
	for {
		select {
		case <-w.done:
			return
		default:
		}
		n, from, err := unix.Recvfrom(w.fd, buf, 0)
		switch {
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR), errors.Is(err, unix.ENOBUFS):
			continue
		case err != nil: // ENETDOWN, once the tap is deleted
			return
		}
		if l, ok := from.(*unix.SockaddrLinklayer); ok && l.Pkttype == unix.PACKET_OUTGOING {
			continue // the environment's side
		}
		reply, asked := d.answer(buf[:n])
		if asked {
			w.asked.Store(true)
		}
		if reply != nil {
			_, _ = unix.Write(w.fd, reply)
		}
	}
}

func (w *linuxWire) Alive() bool {
	select {
	case <-w.done:
		return false
	default:
		return !has(w.tap) // else its QEMU was replaced, as by a restart from inside, and has a new one
	}
}
func (w *linuxWire) Asked() bool { return w.asked.Load() }
func (w *linuxWire) Close()      { w.once.Do(func() { close(w.done) }) }

func (linuxNet) Counters(netns, tap string) (rx, tx uint64, ok bool) {
	_ = vmnet.In(netns, func() error {
		// Not /sys: that shows the network of whoever mounted it.
		b, err := os.ReadFile("/proc/thread-self/net/dev")
		if err != nil {
			return err
		}
		rx, tx, ok = netDev(string(b), tap)
		return nil
	})
	return rx, tx, ok
}

func (linuxNet) Usage(pid int64) (time.Duration, uint64, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	i := strings.LastIndexByte(string(b), ')') // its name may have spaces
	if err != nil || i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 22 {
		return 0, 0, false
	}
	user, _ := strconv.ParseUint(f[11], 10, 64)
	system, _ := strconv.ParseUint(f[12], 10, 64)
	pages, _ := strconv.ParseUint(f[21], 10, 64)
	// USER_HZ is 100 on every processor that Incus runs machines on.
	return time.Duration(user+system) * 10 * time.Millisecond, pages * uint64(os.Getpagesize()), true //nolint:gosec // they fit
}

// copyBlock is Incus' when it copies a disk in a plain directory (copyDevice in
// internal/server/storage/drivers/utils.go: dd bs=16M conv=sparse). A block that
// is empty is left out, and every other one is written in full, so a copy takes
// more than the data that is on the disk.
const copyBlock = 16 << 20

func (linuxNet) Space(path string) (copied, free uint64, ok bool) {
	var disk unix.Statfs_t
	f, err := os.Open(path) //nolint:gosec // Incus' own directory
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || unix.Statfs(path, &disk) != nil {
		return 0, 0, false
	}
	for at := int64(0); info.Mode().IsRegular(); {
		from, err := unix.Seek(int(f.Fd()), at, unix.SEEK_DATA)
		if err != nil { // ENXIO: no more of it
			break
		}
		to, err := unix.Seek(int(f.Fd()), from, unix.SEEK_HOLE)
		if err != nil {
			break
		}
		at = (to + copyBlock - 1) / copyBlock * copyBlock
		copied += uint64(at - from/copyBlock*copyBlock) //nolint:gosec // from is before to
	}
	return copied, disk.Bavail * uint64(disk.Bsize), true //nolint:gosec // it is not negative
}

func (linuxNet) Drop(ctx context.Context, netns, tap string) {
	del := func() error {
		if has(tap) {
			_, _ = vmnet.Tool(ctx, "", "ip", "link", "del", tap)
		}
		return nil
	}
	_ = del()
	if netns != "" {
		_ = vmnet.In(netns, func() error {
			_, _ = vmnet.Tool(ctx, "", "nft", "delete", "table", "netdev", wireTable)
			return del()
		})
	}
}
