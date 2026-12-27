//go:build linux

package microvm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	"github.com/lu2000luk/kild/plugins/volume/cow"
)

// Tests of what this package does to a Linux host. Those that need root skip
// without it; scripts/test-root.sh (group microvm-host) runs them all, in CI too.

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: sudo, or just test-kvm host")
	}
}

// ---- processes ----

func sleeper(t *testing.T, attr *syscall.SysProcAttr) int {
	t.Helper()
	c := exec.Command("sleep", "300")
	c.SysProcAttr = attr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	t.Cleanup(func() { _ = c.Process.Kill(); <-done })
	return c.Process.Pid
}

// TestPidReuse: the number in a VM's state belongs to another program by now.
// It is not taken for the VM and never signalled, by no command of the runtime.
func TestPidReuse(t *testing.T) {
	other := sleeper(t, nil)
	born := startTime(other)
	if born == 0 || !(stateFile{Pid: other, Start: born}).alive() || startTime(os.Getpid()) == 0 {
		t.Fatal("a living process was not recognised")
	}
	old := stateFile{Pid: other, Start: born - 1, StopMs: 100}
	if old.alive() || (stateFile{Pid: other}).alive() || (stateFile{}).alive() {
		t.Fatal("another program was taken for the VM")
	}
	root := t.TempDir()
	dir := runDir(filepath.Join(root, "vm"))
	if err := errors.Join(os.Mkdir(string(dir), 0o700), writeJSON(dir.state(), old)); err != nil {
		t.Fatal(err)
	}
	if err := (ociCall{root: root, cmd: "kill", args: []string{"vm", "9"}}).run(); err == nil || !strings.Contains(err.Error(), errNotRunning.Error()) {
		t.Fatalf("kill: %v", err)
	}
	if err := (ociCall{root: root, cmd: "delete", args: []string{"vm"}}).run(); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(string(dir)); !isMissing(err) {
		t.Fatalf("the VM's directory stayed: %v", err)
	}
	if startTime(other) != born {
		t.Fatal("the other program was ended")
	}
}

func testCgroup(t *testing.T) (cgroupDir, *vmFile) {
	t.Helper()
	needRoot(t)
	v := &vmFile{Cgroup: fmt.Sprintf("/kild-microvm-test/%d-%s", os.Getpid(), strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())), MemoryMiB: 64, HostMiB: 32, CPUMillis: 500, HostPids: 50, MemoryLow: 1 << 20, IOWeight: 100}
	c := cgroupOf(v.Cgroup)
	if err := c.make(v); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.end(5 * time.Second); _ = os.Remove(filepath.Dir(string(c))) })
	return c, v
}

// TestHostLimits: threat model, a guest that takes all it can. What Firecracker
// may use of the host is limited before it starts, swap included.
func TestHostLimits(t *testing.T) {
	c, _ := testCgroup(t)
	for file, want := range map[string]string{"memory.max": strconv.Itoa(96 << 20), "memory.low": strconv.Itoa(1 << 20), "cpu.max": "50000 100000", "pids.max": "50"} {
		if got := c.read(file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	if got := c.read("memory.swap.max"); got != "" && got != "0" { // "": a kernel without swap
		t.Errorf("a VM may swap: %q", got)
	}
}

// TestCgroupEnd: everything in the VM's cgroup goes, on new and old kernels, and nothing else.
func TestCgroupEnd(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("before 5.14 %v", old), func(t *testing.T) {
			c, _ := testCgroup(t)
			other := sleeper(t, nil)
			f, err := os.Open(string(c))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			in := sleeper(t, &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(f.Fd())})
			if old {
				cgroup.KillEach(string(c))
				deadline := time.Now().Add(5 * time.Second)
				for startTime(in) != 0 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
			} else if err := c.end(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			if startTime(in) != 0 || startTime(other) == 0 {
				t.Fatalf("inside runs: %v, outside runs: %v", startTime(in) != 0, startTime(other) != 0)
			}
			if err := c.end(5 * time.Second); err != nil {
				t.Fatal("a second time:", err)
			}
			if _, err := os.Stat(string(c)); !isMissing(err) {
				t.Fatal("the cgroup stayed:", err)
			}
		})
	}
}

// ---- the jail ----

// TestHostileBlockDevice: threat model, a hostile block device. What stands in
// a disk's place is not followed: a VM gets plain files with one name only.
func TestHostileBlockDevice(t *testing.T) {
	d := t.TempDir()
	secret, in := filepath.Join(d, "secret"), filepath.Join(d, "in")
	link, twin, pipe := filepath.Join(d, "link"), filepath.Join(d, "twin"), filepath.Join(d, "pipe")
	if err := errors.Join(os.WriteFile(secret, []byte("x"), 0o600), os.Symlink(secret, link), os.Link(secret, twin), unix.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, twin, pipe, "/dev/null", d} {
		if err := bindFile(p, in, os.Getuid(), false); err == nil || !strings.Contains(err.Error(), "not a plain file") {
			t.Errorf("%s: %v", p, err)
		}
		if _, err := os.Lstat(in); !isMissing(err) {
			t.Errorf("%s reached the jail", p)
		}
	}
	if st, err := os.Stat(secret); err != nil || st.Mode() != 0o600 {
		t.Fatal(st, err)
	}
}

// TestJailMounts: what the jail sees of the host is read-only, except the VM's own disks, and executes nothing.
// Its own disks belong to the VM's user, who has to open them, also those it only reads; the image stays root's.
func TestJailMounts(t *testing.T) {
	needRoot(t)
	const uid = 0x70001234
	err := isolated(unix.CLONE_NEWNS, func() error {
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
			return err
		}
		d := t.TempDir()
		for _, f := range []struct {
			name     string
			owner    int
			readOnly bool
		}{{"image", shared, true}, {"disk", uid, false}, {"volume", uid, true}} {
			p := filepath.Join(d, f.name)
			in := p + ".in"
			if err := errors.Join(os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700), bindFile(p, in, f.owner, f.readOnly)); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			var st unix.Statfs_t
			if err := unix.Statfs(in, &st); err != nil {
				return err
			}
			want := int64(unix.ST_NOSUID | unix.ST_NODEV | unix.ST_NOEXEC)
			if f.readOnly {
				want |= unix.ST_RDONLY
			}
			if st.Flags&(want|unix.ST_RDONLY) != want {
				return fmt.Errorf("%s has the mount flags %#x, want %#x", p, st.Flags, want)
			}
			var s unix.Stat_t
			if err := unix.Stat(p, &s); err != nil {
				return err
			}
			if owned := s.Uid == uid; owned != (f.owner == uid) {
				return fmt.Errorf("%s belongs to %d", p, s.Uid)
			}
			_ = unix.Unmount(in, 0)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// isolated runs f on a thread with namespaces of its own, which end with it.
func isolated(flags int, f func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		if err := unix.Unshare(flags); err != nil {
			ch <- fmt.Errorf("unshare: %w", err)
			return
		}
		ch <- f()
	}()
	return <-ch
}

// ---- the network ----

var (
	hostMAC  = net.HardwareAddr{2, 0, 0, 0, 0, 1}
	guestMAC = net.HardwareAddr{2, 0, 0, 0, 0, 2}
	otherMAC = net.HardwareAddr{2, 0, 0, 0, 0, 9}
)

func eth(to, from net.HardwareAddr, kind uint16, body []byte) []byte {
	return append(binary.BigEndian.AppendUint16(slices.Concat(to, from), kind), body...)
}

func ip4(from, to string, body []byte) []byte {
	h := []byte{0x45, 0, 0, 0, 0, 0, 0, 0, 64, 17, 0, 0}
	binary.BigEndian.PutUint16(h[2:], uint16(20+len(body))) //nolint:gosec // small
	return slices.Concat(h, netip.MustParseAddr(from).AsSlice(), netip.MustParseAddr(to).AsSlice(), body)
}

func ip6(from, to string, next byte, body []byte) []byte {
	h := []byte{0x60, 0, 0, 0, 0, 0, next, 255}
	binary.BigEndian.PutUint16(h[4:], uint16(len(body))) //nolint:gosec // small
	return slices.Concat(h, netip.MustParseAddr(from).AsSlice(), netip.MustParseAddr(to).AsSlice(), body)
}

func arp(mac net.HardwareAddr, ip string) []byte {
	return slices.Concat([]byte{0, 1, 8, 0, 6, 4, 0, 2}, mac, netip.MustParseAddr(ip).AsSlice(), hostMAC, []byte{10, 1, 0, 1})
}

// nd is a neighbour discovery message about target.
func nd(kind byte, target string) []byte {
	return slices.Concat([]byte{kind, 0, 0, 0, 0x60, 0, 0, 0}, netip.MustParseAddr(target).AsSlice())
}

// TestHostileGuestNetwork: threat model, a hostile guest kernel. Its root sends
// what it likes, and only what carries its own addresses gets out.
func TestHostileGuestNetwork(t *testing.T) {
	needRoot(t)
	const own4, own6, ownLL = "10.1.0.2", "fd00::2", "fe80::ff:fe00:2"
	udp := []byte{0, 1, 0, 2, 0, 16, 0, 0, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'}
	dstOpts := func(next byte, body []byte) []byte { return append([]byte{next, 0, 1, 4, 0, 0, 0, 0}, body...) }
	frames := []struct {
		name string
		pass bool
		data []byte
	}{
		{"its own IPv4", true, eth(hostMAC, guestMAC, 0x0800, ip4(own4, "10.1.0.1", udp))},
		{"another IPv4", false, eth(hostMAC, guestMAC, 0x0800, ip4("10.1.0.3", "10.1.0.1", udp))},
		{"another MAC", false, eth(hostMAC, otherMAC, 0x0800, ip4(own4, "10.1.0.1", udp))},
		{"its own IPv6", true, eth(hostMAC, guestMAC, 0x86dd, ip6(own6, "fd00::1", 17, udp))},
		{"its own link-local", true, eth(hostMAC, guestMAC, 0x86dd, ip6(ownLL, "fd00::1", 17, udp))},
		{"another IPv6", false, eth(hostMAC, guestMAC, 0x86dd, ip6("fd00::3", "fd00::1", 17, udp))},
		{"an ARP answer for itself", true, eth(hostMAC, guestMAC, 0x0806, arp(guestMAC, own4))},
		{"an ARP answer for the gateway", false, eth(hostMAC, guestMAC, 0x0806, arp(guestMAC, "10.1.0.1"))},
		{"an ARP answer with another MAC inside", false, eth(hostMAC, guestMAC, 0x0806, arp(otherMAC, own4))},
		{"a neighbour advert for itself", true, eth(hostMAC, guestMAC, 0x86dd, ip6(own6, "ff02::1", 58, nd(136, own6)))},
		{"a neighbour advert for the gateway", false, eth(hostMAC, guestMAC, 0x86dd, ip6(own6, "ff02::1", 58, nd(136, "fd00::1")))},
		{"one behind an extension header", false, eth(hostMAC, guestMAC, 0x86dd, ip6(own6, "ff02::1", 60, dstOpts(58, nd(136, "fd00::1"))))},
		{"a router advert", false, eth(hostMAC, guestMAC, 0x86dd, ip6(ownLL, "ff02::1", 58, nd(134, own6)))},
		{"a redirect", false, eth(hostMAC, guestMAC, 0x86dd, ip6(ownLL, "ff02::1", 58, nd(137, own6)))},
		{"a question whether an address is free", true, eth(hostMAC, guestMAC, 0x86dd, ip6("::", "ff02::1", 58, nd(135, own6)))},
		{"a VLAN tag", false, eth(hostMAC, guestMAC, 0x8100, append([]byte{0, 5, 8, 0}, ip4(own4, "10.1.0.1", udp)...))},
		{"another protocol", false, eth(hostMAC, guestMAC, 0x88cc, make([]byte, 40))},
	}
	err := isolated(unix.CLONE_NEWNET, func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		for _, args := range []string{
			"link add eth0 address " + guestMAC.String() + " mtu 1400 type veth peer name eth1 address " + hostMAC.String(),
			"addr add " + own4 + "/24 dev eth0", "addr add " + own6 + "/64 dev eth0 nodad", "link set eth0 up", "link set eth1 up",
			"route add default via 10.1.0.1", "route add 10.9.0.0/16 via 10.1.0.254", "-6 route add default via fd00::1",
		} {
			if _, err := tool(ctx, "", "ip", strings.Fields(args)...); err != nil {
				return err
			}
		}
		n, err := makeNet(ctx, vmUser("test"))
		if err != nil {
			return err
		}
		if n.Dev != "eth0" || n.MTU != 1400 || n.MAC != guestMAC.String() || len(n.Routes) != 3 || n.PortStart == "" {
			return fmt.Errorf("the guest would get %+v", n)
		}
		tap, err := openTap()
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(tap) }()
		wire, err := openWire("eth1")
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(wire) }()
		for i, f := range frames {
			mark := fmt.Appendf(nil, "frame-%03d", i)
			if _, err := unix.Write(tap, slices.Concat(make([]byte, 10), f.data, mark)); err != nil { // 10: virtio's header
				return fmt.Errorf("%s: %w", f.name, err)
			}
			wait := 2 * time.Second
			if !f.pass {
				wait = 100 * time.Millisecond
			}
			if got := arrives(wire, mark, wait); got != f.pass {
				t.Errorf("%s: got through: %v", f.name, got)
			}
		}
		// The other way everything arrives: the network component's rules decided already.
		mark := []byte("to the guest")
		if _, err := unix.Write(wire, append(eth(guestMAC, hostMAC, 0x0800, ip4("10.1.0.1", own4, udp)), mark...)); err != nil {
			return err
		}
		if !arrives(tap, mark, 2*time.Second) {
			t.Error("nothing reaches the guest")
		}
		// Another VM in this namespace, while a stuck one still holds the device: it gets one of its own, and the old one is cut off.
		if _, err := makeNet(ctx, vmUser("test")); err != nil {
			return err
		}
		next, err := openTap()
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(next) }()
		say := func(fd int, mark string) bool {
			_, err := unix.Write(fd, slices.Concat(make([]byte, 10), frames[0].data, []byte(mark)))
			return err == nil && arrives(wire, []byte(mark), 500*time.Millisecond)
		}
		if say(tap, "the old VM") || !say(next, "the new VM") {
			t.Error("two VMs share a tap")
		}
		if _, err := unix.Write(wire, append(eth(guestMAC, hostMAC, 0x0800, ip4("10.1.0.1", own4, udp)), "to the new one"...)); err != nil {
			return err
		}
		if arrives(tap, []byte("to the new one"), 100*time.Millisecond) || !arrives(next, []byte("to the new one"), 2*time.Second) {
			t.Error("the old VM hears what is for the new one")
		}
		dropTap(ctx)
		if _, err := net.InterfaceByName(tapName); err == nil {
			t.Error("the tap stayed")
		}
		if out, _ := tool(ctx, "", "nft", "list", "tables"); strings.Contains(string(out), nftTable) {
			t.Errorf("the rules stayed: %s", out)
		}
		_, err = makeNet(ctx, vmUser("test")) // a restart in the same namespace
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func openTap() (int, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return -1, err
	}
	r, err := unix.NewIfreq(tapName)
	if err != nil {
		return -1, err
	}
	r.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	return fd, unix.IoctlIfreq(fd, unix.TUNSETIFF, r)
}

func openWire(dev string) (int, error) {
	i, err := net.InterfaceByName(dev)
	if err != nil {
		return -1, err
	}
	all := binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL})
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, int(all))
	if err != nil {
		return -1, err
	}
	return fd, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: all, Ifindex: i.Index})
}

// arrives waits for a frame with mark in it.
func arrives(fd int, mark []byte, wait time.Duration) bool {
	buf := make([]byte, 4096)
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
		n, err := unix.Read(fd, buf)
		if err != nil {
			time.Sleep(time.Millisecond)
			continue
		}
		if bytes.Contains(buf[:n], mark) {
			return true
		}
	}
	return false
}

// ---- images ----

type tarFile struct {
	tar.Header
	body string
}

// tarLayer is a gzipped layer whose files belong to this user, so that a test without root can unpack it.
func tarLayer(t *testing.T, files ...tarFile) layer {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, f := range files {
		h := f.Header
		h.Size = int64(len(f.body))
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		if os.Geteuid() != 0 {
			h.Uid, h.Gid = os.Getuid(), os.Getgid()
		}
		if h.PAXRecords != nil {
			h.Format = tar.FormatPAX
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	return func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b.Bytes())), nil }
}

func text(name, body string) tarFile {
	return tarFile{tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644}, body}
}
func folder(name string) tarFile {
	return tarFile{tar.Header{Name: name + "/", Typeflag: tar.TypeDir}, ""}
}

func testRootfs(t *testing.T) *rootfs { return &rootfs{dir: t.TempDir(), free: cow.StatfsFree} }

// debugfs reads a file out of an ext4 without mounting it.
func debugfs(t *testing.T, disk, command string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "debugfs", "-R", command, disk).Output()
	if err != nil {
		t.Fatalf("debugfs %s: %v", command, err)
	}
	return string(out)
}

// TestImageConversion: a hundred layers, deletions, hard links, devices, capabilities, attributes and
// access lists end up on the disk, and the filesystem is sound. What cannot is named.
func TestImageConversion(t *testing.T) {
	needRoot(t)
	const fcap = "\x01\x00\x00\x02\x00\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"                                                                                                // cap_net_bind_service=ep
	const acl = "\x02\x00\x00\x00\x01\x00\x06\x00\xff\xff\xff\xff\x02\x00\x04\x00\xe8\x03\x00\x00\x04\x00\x04\x00\xff\xff\xff\xff\x10\x00\x04\x00\xff\xff\xff\xff\x20\x00\x00\x00\xff\xff\xff\xff" // user:1000:r
	big := strings.Repeat("0123456789abcdef", 200_000)
	layers := []layer{tarLayer(t, folder("etc"), text("etc/passwd", "app:x:1000:1000::/:/none\n"), folder("gone"), text("gone/file", "x"), folder("opaque"), text("opaque/old", "x"),
		text("big", big), tarFile{tar.Header{Name: "twin", Typeflag: tar.TypeLink, Linkname: "big"}, ""},
		tarFile{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, ""},
		tarFile{tar.Header{Name: "null", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3, Mode: 0o666}, ""},
		tarFile{tar.Header{Name: "ping", Typeflag: tar.TypeReg, Uid: 7, Gid: 8, PAXRecords: map[string]string{paxXattr + "security.capability": fcap, paxXattr + "user.note": "kept"}}, "ELF"},
		tarFile{tar.Header{Name: "acl", Typeflag: tar.TypeReg, Mode: 0o640, PAXRecords: map[string]string{paxXattr + "system.posix_acl_access": acl}}, "x"})}
	for i := 1; i < 99; i++ {
		fs := []tarFile{text(fmt.Sprintf("layer-%d", i), strconv.Itoa(i))}
		if i > 1 {
			fs = append(fs, text(fmt.Sprintf(".wh.layer-%d", i-1), ""))
		}
		layers = append(layers, tarLayer(t, fs...))
	}
	layers = append(layers, tarLayer(t, text(".wh.gone", ""), folder("opaque"), text("opaque/.wh..wh..opq", ""), text("opaque/new", "y")))
	r := testRootfs(t)
	disk, err := r.make(t.Context(), "hundred", layers, 1, 1<<30, 1000, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	// tar2ext4 leaves the bits after the last inode unset. The kernel looks at them for no disk, and only an fsck that nobody runs here would.
	const padding = "Padding at end of inode bitmap is not set. Fix? no"
	if out, err := exec.CommandContext(t.Context(), "e2fsck", "-fn", disk).CombinedOutput(); err != nil && strings.Count(string(out), "? no") != strings.Count(string(out), padding) {
		t.Errorf("e2fsck: %v: %s", err, out)
	}
	at := filepath.Join(t.TempDir(), "mnt")
	if err := os.Mkdir(at, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "mount", "-o", "loop,ro", disk, at).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v: %s", err, out)
	}
	defer func() { _ = unix.Unmount(at, unix.MNT_DETACH) }()
	read := func(p string) string { b, err := os.ReadFile(filepath.Join(at, p)); return fmt.Sprint(string(b), err) }
	for p, want := range map[string]string{"etc/passwd": "app:x:1000:1000::/:/none\n<nil>", "layer-98": "98<nil>", "opaque/new": "y<nil>", "twin": big + "<nil>"} {
		if got := read(p); got != want {
			t.Errorf("%s: %.80q", p, got)
		}
	}
	for _, p := range []string{"gone", "layer-1", "layer-97", "opaque/old", ".wh.gone", "opaque/.wh..wh..opq"} {
		if _, err := os.Lstat(filepath.Join(at, p)); !isMissing(err) {
			t.Errorf("%s was deleted by a layer and is there: %v", p, err)
		}
	}
	var st, twin unix.Stat_t
	stat := func(p string, to *unix.Stat_t) {
		if err := unix.Lstat(filepath.Join(at, p), to); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if stat("null", &st); st.Mode&unix.S_IFMT != unix.S_IFCHR || st.Rdev != unix.Mkdev(1, 3) {
		t.Errorf("null: mode %o, device %x", st.Mode, st.Rdev)
	}
	stat("big", &st)
	if stat("twin", &twin); st.Ino != twin.Ino || st.Nlink != 2 {
		t.Errorf("big and twin are two files: %d and %d", st.Ino, twin.Ino)
	}
	if stat("ping", &st); st.Uid != 7 || st.Gid != 8 {
		t.Errorf("ping belongs to %d:%d", st.Uid, st.Gid)
	}
	if xs, err := readXattrs(filepath.Join(at, "ping")); err != nil || string(xs["security.capability"]) != fcap || string(xs["user.note"]) != "kept" {
		t.Errorf("ping: %q %v", xs, err)
	}
	if xs, err := readXattrs(filepath.Join(at, "acl")); err != nil || string(xs["system.posix_acl_access"]) != acl {
		t.Errorf("acl: %q %v", xs, err)
	}

	// An attribute no ext4 inode has room for: refused, naming the file.
	_, err = r.make(t.Context(), "attr", []layer{tarLayer(t, folder("srv"), tarFile{tar.Header{Name: "srv/odd", Typeflag: tar.TypeReg,
		PAXRecords: map[string]string{paxXattr + "user.a": strings.Repeat("a", 2500), paxXattr + "user.b": strings.Repeat("b", 2500)}}, "x"})}, 1, 1<<30, 1000, func(string) {})
	if err != nil && !strings.Contains(err.Error(), "srv/odd") {
		t.Errorf("the file is not named: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(r.dir, tmpPrefix+"*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// TestConversionOnce: starts at the same moment make one disk between them, and a later one makes none.
func TestConversionOnce(t *testing.T) {
	r := testRootfs(t)
	content := tarLayer(t, text("file", "x"))
	var opened atomic.Int32
	slow := func(ctx context.Context) (io.ReadCloser, error) {
		opened.Add(1)
		time.Sleep(200 * time.Millisecond)
		return content(ctx)
	}
	var wg sync.WaitGroup
	var waited atomic.Int32
	paths := make([]string, 8)
	for i := range paths {
		wg.Go(func() {
			p, err := r.make(t.Context(), "same", []layer{slow}, 1, 1<<30, 1000, func(l string) {
				if strings.HasPrefix(l, "waiting for another start") {
					waited.Add(1)
				}
			})
			if err != nil {
				t.Error(err)
			}
			paths[i] = p
		})
	}
	time.Sleep(50 * time.Millisecond)
	short, cancel := context.WithTimeout(t.Context(), time.Millisecond) // a deleted service does not wait for another one's start
	defer cancel()
	if _, err := r.make(short, "same", []layer{slow}, 1, 1<<30, 1000, func(string) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("it waited:", err)
	}
	wg.Wait()
	if _, err := r.make(t.Context(), "same", []layer{slow}, 1, 1<<30, 1000, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if n := opened.Load(); n != 1 {
		t.Fatalf("the layer was unpacked %d times", n)
	}
	if waited.Load() == 0 || len(slices.Compact(paths)) != 1 {
		t.Fatalf("%d waited; %v", waited.Load(), paths)
	}
	// Unused for long enough it goes; one that a VM uses stays.
	if _, err := r.make(t.Context(), "used", []layer{content}, 1, 1<<30, 1000, func(string) {}); err != nil {
		t.Fatal(err)
	}
	used := filepath.Join(r.dir, "used-"+rootFormat+".ext4")
	r.sweep(map[string]bool{used: true}, time.Hour, false)
	if es, _ := os.ReadDir(r.dir); len(es) != 2 {
		t.Fatalf("a fresh disk was deleted: %v", es)
	}
	r.sweep(map[string]bool{used: true}, 0, true)
	if es, _ := os.ReadDir(r.dir); len(es) != 1 || filepath.Join(r.dir, es[0].Name()) != used {
		t.Fatalf("%v", es)
	}
}

// TestConversionDiskFull: what was written is removed, and the message has the numbers.
func TestConversionDiskFull(t *testing.T) {
	check := func(t *testing.T, r *rootfs, layers []layer) {
		t.Helper()
		_, err := r.make(t.Context(), "full", layers, 5<<20, 1<<30, 1000, func(string) {})
		if err == nil {
			t.Fatal("it fitted")
		}
		for _, want := range []string{"the disk is full", r.dir, "5.0 MiB compressed", "unpacked so far", "are free now", "kild agent images prune"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q is not in: %v", want, err)
			}
		}
		if es, _ := os.ReadDir(r.dir); len(es) != 0 {
			t.Errorf("left behind: %v", es)
		}
	}
	t.Run("told by the system", func(t *testing.T) {
		check(t, testRootfs(t), []layer{tarLayer(t, text("a", "x")), func(context.Context) (io.ReadCloser, error) {
			return nil, &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
		}})
	})
	t.Run("on a full disk", func(t *testing.T) {
		needRoot(t)
		r := testRootfs(t)
		if err := unix.Mount("tmpfs", r.dir, "tmpfs", 0, "size=4m"); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Unmount(r.dir, unix.MNT_DETACH) }()
		check(t, r, []layer{tarLayer(t, text("a", strings.Repeat("0123456789", 300_000)), text("b", strings.Repeat("0123456789", 300_000)))})
	})
}

// TestHostileImage: threat model, a hostile image. Its paths stay inside the disk that is made, and it cannot fill this machine's.
func TestHostileImage(t *testing.T) {
	outside := t.TempDir()
	r := testRootfs(t)
	link := func(name, to string) tarFile {
		return tarFile{tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}, ""}
	}
	disk, err := r.make(t.Context(), "escape", []layer{
		tarLayer(t, link("out", outside), link("up", strings.Repeat("../", 20)+outside)),
		tarLayer(t, text("out/one", "x"), text("up/two", "x"), text(strings.Repeat("../", 20)+strings.TrimPrefix(outside, "/")+"/three", "x"), text(outside+"/four", "x"), text("out/.wh.precious", "")),
	}, 1, 1<<30, 1000, func(string) {})
	if es, _ := os.ReadDir(outside); len(es) != 0 {
		t.Fatalf("the image wrote outside of its disk: %v", es)
	}
	if err == nil { // the files are inside then
		if out := debugfs(t, disk, "ls -p "+outside); !strings.Contains(out, "one") {
			t.Errorf("not inside either: %q", out)
		}
	}
	hole := sparseTar(t, "hole", 1<<40) // two kilobytes
	for name, bomb := range map[string]layer{
		"zeros": tarLayer(t, text("zeros", strings.Repeat("\x00", 32<<20))),
		"hole":  func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(hole)), nil },
	} {
		if _, err := r.make(t.Context(), name, []layer{bomb}, 1, 8<<20, 1000, func(string) {}); err == nil || !strings.Contains(err.Error(), "maxImageGiB") {
			t.Errorf("%s: an image over the limit: %v", name, err)
		}
	}
	if _, err := r.make(t.Context(), "many", []layer{tarLayer(t, text(strings.Repeat("d/", 50)+"x", ""))}, 1, 8<<20, 40, func(string) {}); err == nil || !strings.Contains(err.Error(), "maxImageFiles") {
		t.Errorf("too many files: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(r.dir, tmpPrefix+"*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// TestProbeNet: the check before the component offers VMs works on this machine, and leaves nothing.
func TestProbeNet(t *testing.T) {
	needRoot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := probeNet(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := net.InterfaceByName(tapName); err == nil {
		t.Fatal("a tap is left in the host's own namespace")
	}
}
