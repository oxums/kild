package microvm

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
)

func testLog(t *testing.T) *slog.Logger { return slog.New(slog.NewTextHandler(t.Output(), nil)) }

// ---- the runtime's command line ----

// TestRuntimeCall: what containerd's runc v2 shim calls (go-runc's command lines).
func TestRuntimeCall(t *testing.T) {
	parse := func(line string) ociCall {
		t.Helper()
		c, err := parseCall(strings.Fields(line))
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		return c
	}
	if c := parse("--root /run/containerd/runc/ns --log /b/log.json --log-format json create --bundle /b --pid-file /b/init.pid id"); c.root != "/run/containerd/runc/ns" ||
		c.log != "/b/log.json" || c.cmd != "create" || c.bundle != "/b" || c.pidFile != "/b/init.pid" || !slices.Equal(c.args, []string{"id"}) {
		t.Errorf("%+v", c)
	}
	if c := parse("--root=/r --systemd-cgroup kill --all id 9"); c.root != "/r" || c.cmd != "kill" || !c.all || !slices.Equal(c.args, []string{"id", "9"}) {
		t.Errorf("%+v", c)
	}
	if c := parse("delete --force id"); !c.force || c.root != "/run/kild-microvm" {
		t.Errorf("%+v", c)
	}
	if c := parse("create --console-socket /s id"); !c.consoleSocket {
		t.Errorf("%+v", c)
	}
	for _, bad := range []string{"--log", "create --unknown id"} {
		if _, err := parseCall(strings.Fields(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for s, want := range map[string]int{"9": 9, "15": 15, "64": 64, "0": 0, "65": 0, "KILL": 0, "-9": 0} {
		if n, err := signalNumber(s); n != want || (err == nil) != (want > 0) {
			t.Errorf("signal %q: %d %v", s, n, err)
		}
	}
	if lineErr([]byte(`{}`)) != nil || lineErr([]byte(`{"error":"no"}`)) == nil || lineErr([]byte(`x`)) == nil {
		t.Error("lineErr")
	}
	log := filepath.Join(t.TempDir(), "log")
	ociCall{log: log}.report(os.ErrPermission)
	var line struct{ Level, Msg string }
	if b, err := os.ReadFile(log); err != nil || json.Unmarshal(b, &line) != nil || line.Level != "error" || line.Msg != os.ErrPermission.Error() {
		t.Errorf("the shim would read %+v %v", line, err)
	}
}

// ---- what a VM is ----

func TestVCPUs(t *testing.T) {
	for _, c := range []struct {
		millis           uint32
		host, most, want int
	}{{0, 8, 32, 8}, {0, 1, 32, 1}, {250, 8, 32, 1}, {1000, 8, 32, 1}, {1500, 8, 32, 2}, {2500, 8, 32, 4}, {3000, 8, 3, 2}, {64000, 8, 32, 8}, {0, 128, 32, 32}, {3000, 3, 32, 4}} {
		if got := vcpus(c.millis, c.host, c.most); got != c.want {
			t.Errorf("%dm on %d processors, at most %d: %d, want %d", c.millis, c.host, c.most, got, c.want)
		}
	}
}

func testCalls(t *testing.T, v *vmFile, n *guestNet) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	calls := v.apiCalls("amd64", n)
	for _, c := range calls {
		if out[c.path] != nil {
			t.Errorf("%s twice", c.path)
		}
		out[c.path] = c.body
	}
	if last := calls[len(calls)-1]; last.path != "/actions" {
		t.Errorf("the VM starts before %s", last.path)
	}
	return out
}

// TestVsockApart is TestVsockIsolation's host side: two VMs have the same guest
// address and the same path, and still sockets, users and jails of their own.
func TestVsockApart(t *testing.T) {
	seen := map[string]string{}
	for _, handle := range []string{"kild-a", "kild-b", "kild-a.1", "kild-b.1"} {
		d := runDir(filepath.Join("/run/containerd/runc/kild-microvm", handle))
		for _, own := range []string{d.vsock(), d.api(), d.control(), d.state(), jailID(handle), strconv.Itoa(int(vmUser(handle)))} {
			if other := seen[own]; other != "" {
				t.Errorf("%s and %s share %q", handle, other, own)
			}
			seen[own] = handle
		}
		if u := vmUser(handle); u < 0x70000000 || u > 0x7fffffff {
			t.Errorf("%s: user %d", handle, u)
		}
		if id := jailID(handle); len(id) > 64 || strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			t.Errorf("the jailer refuses the id %q", id)
		}
	}
	calls := testCalls(t, &vmFile{VCPUs: 1, MemoryMiB: 128}, nil)
	if p := calls["/vsock"]["uds_path"]; p != "/run/v.sock" { // the jail's: /run in it is runDir.shared
		t.Errorf("the vsock is at %v", p)
	}
	if calls["/network-interfaces/eth0"] != nil {
		t.Error("a VM without a network got an interface")
	}
}

// TestFirecrackerCalls: every path is the jail's, a volume's flush reaches the disk, a
// read-only disk is read-only for the VM too, and the console is limited.
func TestFirecrackerCalls(t *testing.T) {
	v := &vmFile{VCPUs: 2, MemoryMiB: 304, Kernel: "/host/kernel", Initrd: "/host/initrd", Root: "/host/root", Disk: "/host/disk", SerialBps: 64 << 10, Balloon: true, CPUTemplate: "T2",
		Volumes: []vmDisk{{Path: "/host/v0"}, {Path: "/host/v1", ReadOnly: true}}}
	calls := testCalls(t, v, &guestNet{Dev: "eth0", MAC: "02:00:00:00:00:02"})
	b, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "/host/") {
		t.Errorf("a path of the host: %s", b)
	}
	for id, want := range map[string][2]any{"root": {true, "Unsafe"}, "disk": {false, "Unsafe"}, "vol0": {false, "Writeback"}, "vol1": {true, "Writeback"}} {
		d := calls["/drives/"+id]
		if d["is_read_only"] != want[0] || d["cache_type"] != want[1] || (d["discard"] == true) == want[0].(bool) {
			t.Errorf("%s: %v", id, d)
		}
	}
	if m := calls["/machine-config"]; m["smt"] != false || m["mem_size_mib"] != 304 || m["cpu_template"] != "T2" {
		t.Error(m)
	}
	if calls["/serial"] == nil || calls["/balloon"]["free_page_reporting"] != true || calls["/network-interfaces/eth0"]["host_dev_name"] != tapName {
		t.Errorf("%s", b)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, verbose := range []bool{false, true} {
			if a := strings.Fields(bootArgs(arch, verbose, 0)); !slices.Contains(a, "panic=1") || !slices.Contains(a, "rdinit=/init") || slices.Contains(a, "i8042.nomux") != (arch == "amd64") || slices.Contains(a, "quiet") == verbose {
				t.Errorf("%s, verbose %v: %v", arch, verbose, a)
			}
		}
	}
}

// TestMaxMapCount: the setting reaches the guest's kernel, and never below what the kernel has by itself.
func TestMaxMapCount(t *testing.T) {
	const arg = "sysctl.vm.max_map_count="
	c, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	v := (&settings{c: c}).vmFile("w1", 0, 512)
	if a := testCalls(t, v, nil)["/boot-source"]["boot_args"].(string); !slices.Contains(strings.Fields(a), arg+"1048576") {
		t.Errorf("the default is not on the command line: %s", a)
	}
	v.MaxMapCount = 0 // a VM's file of an older release
	if a := testCalls(t, v, nil)["/boot-source"]["boot_args"].(string); strings.Contains(a, arg) {
		t.Errorf("a value nobody set: %s", a)
	}
	var sc struct {
		Properties map[string]struct{ Minimum float64 }
	}
	if err := json.Unmarshal(instanceSchema, &sc); err != nil {
		t.Fatal(err)
	}
	if m := sc.Properties["maxMapCount"].Minimum; m != 65530 { // the kernel's DEFAULT_MAX_MAP_COUNT
		t.Errorf("the smallest value is %v", m)
	}
}

func TestValidate(t *testing.T) {
	other := containerv1.Architecture_ARCHITECTURE_ARM64
	if runtime.GOARCH == "arm64" {
		other = containerv1.Architecture_ARCHITECTURE_AMD64
	}
	d := &componentv1.Diagnostics{Errors: []*componentv1.FieldError{{Path: "/architecture", Message: "emulate it"}, {Path: "/image"}}}
	validate(&containerv1.WorkloadSpec{Architecture: other, Files: []*containerv1.FileMount{{Content: make([]byte, maxFiles+1)}}}, d)
	var got []string
	for _, e := range d.Errors {
		got = append(got, e.Path)
		if strings.Contains(e.Message, "emulate it") {
			t.Error("emulation is offered")
		}
	}
	if !slices.Equal(got, []string{"/image", "/architecture", "/files"}) {
		t.Fatal(got)
	}
	d = &componentv1.Diagnostics{}
	if validate(&containerv1.WorkloadSpec{}, d); len(d.Errors) != 0 {
		t.Fatal(d.Errors)
	}
}

// sparseTar is an archive with one file that is a hole of size bytes: a PAX header
// of GNU tar's sparse format 1.0, which Go's writer does not write.
func sparseTar(t *testing.T, name string, size int64) []byte {
	t.Helper()
	var records string
	for _, kv := range [][2]string{{"GNU.sparse.major", "1"}, {"GNU.sparse.minor", "0"}, {"GNU.sparse.name", name}, {"GNU.sparse.realsize", strconv.FormatInt(size, 10)}} {
		line := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(line) + 2 // the length counts itself, two digits here
		records += strconv.Itoa(n) + line
	}
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	body := make([]byte, 512)
	copy(body, "0\n") // no data anywhere
	err := errors.Join(w.WriteHeader(&tar.Header{Name: "pax", Typeflag: tar.TypeReg, Size: int64(len(records)), Mode: 0o644}), second(w.Write([]byte(records))),
		w.WriteHeader(&tar.Header{Name: "GNUSparseFile.0/" + name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o644, Uid: max(0, os.Getuid()), Gid: max(0, os.Getgid())}), second(w.Write(body)), w.Close())
	if err != nil {
		t.Fatal(err)
	}
	h := b.Bytes()[:512]
	h[156] = 'x' // the first entry is the second one's extended header
	copy(h[148:156], "        ")
	sum := 0
	for _, c := range h {
		sum += int(c)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b.Bytes()
}

// TestImageBudget: threat model, a hostile image. What an entry makes is counted
// and not what it takes in the archive: holes, and folders nobody named.
func TestImageBudget(t *testing.T) {
	r := tar.NewReader(bytes.NewReader(sparseTar(t, "hole", 1<<40)))
	h, err := r.Next()
	if err != nil || h.Name != "hole" || h.Size != 1<<40 {
		t.Fatalf("%+v %v", h, err)
	}
	if err := (&budget{bytes: 1 << 39, files: 10}).charge(h); !errors.Is(err, errTooBig) {
		t.Fatalf("a hole of a terabyte: %v", err)
	}
	count := func(hs ...tar.Header) int64 {
		b := &budget{bytes: 1 << 30, files: 1000}
		for _, h := range hs {
			if err := b.charge(&h); err != nil {
				t.Fatal(err)
			}
		}
		return 1000 - b.files
	}
	entry := func(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg} }
	for name, c := range map[string]struct {
		got, want int64
	}{
		"in order":            {count(entry("a/"), entry("a/b/"), entry("a/b/c"), entry("a/b/d"), entry("a/e")), 5},
		"folders in between":  {count(entry("a/b/c/d/e"), entry("a/b/x/y"), entry("z/y/x")), 5 + 2 + 3},
		"a folder of a file":  {count(entry("a/b/c"), entry("a/b/c/d/e")), 3 + 2},
		"behind a link":       {count(tar.Header{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "p/q/r/s"}, entry("l/f")), 4 + 1},
		"the same path twice": {count(entry("a/b"), entry("a/b")), 3},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", name, c.got, c.want)
		}
	}
	if err := (&budget{bytes: 1 << 30, files: 3}).charge(&tar.Header{Name: "a/b/c/d"}); !errors.Is(err, errTooMany) {
		t.Fatal(err)
	}
}

// TestSweep: the files of a VM that is gone go, those of others stay; and an
// image's disk that was just picked stays, however soon unused ones are to go.
func TestSweep(t *testing.T) {
	d := t.TempDir()
	s := &settings{stateDir: d, c: Config{MkfsTimeoutMs: 60_000}, images: &rootfs{dir: filepath.Join(d, "images")}}
	put := func(name string, age time.Duration) string {
		p := filepath.Join(d, filepath.FromSlash(name))
		at := time.Now().Add(-age)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte("{}"), 0o600), os.Chtimes(p, at, at)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	keep := []string{put("vms/kild-a.1.json", 0), put("vms/kild-a.1.disk", 0), put("vms/notes", 0), put("images/new-v1.ext4", 0)}
	gone := []string{put("vms/kild-b.json", 0), put("vms/kild-b.disk", 0), put("vms/kild-c.2.disk", 0), put("images/old-v1.ext4", time.Hour)}
	m := &vms{log: testLog(t)}
	m.Sweep(func(string) bool { t.Error("asked before there are settings"); return true })
	m.s.Store(s)
	m.Sweep(func(handle string) bool { return handle == "kild-a.1" })
	if n := s.sweep(false, s.keep()); n != 2 { // the old image's "{}"
		t.Errorf("freed %d", n)
	}
	picked := put("images/picked-v1.ext4", time.Hour)
	s.images.lock("picked") <- struct{}{} // a start is picking it
	if n := s.sweep(false, s.keep()); n != 0 {
		t.Errorf("freed %d", n)
	}
	for _, p := range append(keep, picked) {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	for _, p := range gone {
		if _, err := os.Stat(p); !isMissing(err) {
			t.Errorf("%s stayed: %v", p, err)
		}
	}
}

// TestSweepConsoles: every deployment and job leaves a console file. The oldest
// go; those of running VMs and the user's own files stay.
func TestSweepConsoles(t *testing.T) {
	d := t.TempDir()
	dir := filepath.Join(d, "consoles")
	s := &settings{stateDir: d, c: Config{ConsoleDir: dir, ConsoleFiles: 2}, images: &rootfs{dir: filepath.Join(d, "images")}}
	put := func(name string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(p, []byte("x"), 0o600), os.Chtimes(p, time.Now(), time.Now().Add(-age))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		put(fmt.Sprintf("kild-%d%s", i, consoleEnd), time.Duration(i)*time.Hour)
	}
	put("runs"+consoleEnd, 100*time.Hour)
	put("mine.log", 100*time.Hour)
	if err := errors.Join(os.MkdirAll(s.vmDir(), 0o700), writeJSON(s.config("runs"), s.vmFile("runs", 0, 64))); err != nil {
		t.Fatal(err)
	}
	s.sweep(false, s.keep())
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range es {
		got = append(got, e.Name())
	}
	if want := []string{"kild-0" + consoleEnd, "kild-1" + consoleEnd, "mine.log", "runs" + consoleEnd}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}

// TestMemory: a VM's kernel and the machine's tables for it grow with the VM, so
// a large service gets what it is set to and is not killed for the rest.
func TestMemory(t *testing.T) {
	c := Config{OverheadMemoryMiB: 48, HostMemoryMiB: 128}
	for limit, want := range map[int][2]int{64: {64 + 48 + 1, 129}, 512: {512 + 48 + 9, 131}, 4096: {4096 + 48 + 73, 145}, 65536: {65536 + 48 + 1170, 389}} {
		guest, host := c.memory(limit)
		if guest != want[0] || host != want[1] {
			t.Errorf("%d MiB: %d and %d, want %v", limit, guest, host, want)
		}
		if left := guest - guest/64 - limit; left < 40 {
			t.Errorf("%d MiB: the kernel's own %d MiB are too few", limit, left)
		}
		if tables := guest * 2 / 512; host-128 < tables {
			t.Errorf("%d MiB: the tables take %d MiB of the machine, and %d are allowed", limit, tables, host-128)
		}
	}
}

// TestDiskFull: the disks of images nothing uses make room, and only then it is tried again.
func TestDiskFull(t *testing.T) {
	d := t.TempDir()
	s := &settings{stateDir: d, c: Config{MkfsTimeoutMs: 60_000, ImageKeepHours: 168}, images: &rootfs{dir: filepath.Join(d, "images")}}
	old := filepath.Join(d, "images", "old-v1.ext4")
	at := time.Now().Add(-time.Hour)
	if err := errors.Join(os.MkdirAll(filepath.Dir(old), 0o700), os.WriteFile(old, []byte("image"), 0o600), os.Chtimes(old, at, at)); err != nil {
		t.Fatal(err)
	}
	tries := 0
	try := func() (string, error) {
		if tries++; tries == 1 {
			return "", fmt.Errorf("the disk is full: %w", syscall.ENOSPC)
		}
		return "made", nil
	}
	var said []string
	log := func(l string) { said = append(said, l) }
	if p, err := s.withSpace(log, try); err != nil || p != "made" || tries != 2 || len(said) != 1 || !strings.Contains(said[0], "5 B") {
		t.Fatalf("%q %v, %d tries, %q", p, err, tries, said)
	}
	if _, err := os.Stat(old); !isMissing(err) {
		t.Fatal("the unused disk stayed:", err)
	}
	tries = 0
	if _, err := s.withSpace(log, try); !errors.Is(err, syscall.ENOSPC) || tries != 1 {
		t.Fatal("nothing was freed, and it was tried again:", err, tries)
	}
	// Another start makes room while this one runs into the full disk.
	tries = 0
	if p, err := s.withSpace(log, func() (string, error) { s.images.cleared.Add(1); return try() }); err != nil || p != "made" || tries != 2 {
		t.Fatalf("not tried again after another start made room: %q %v, %d tries", p, err, tries)
	}
	if _, err := s.withSpace(log, func() (string, error) { tries++; return "", errTooBig }); !errors.Is(err, errTooBig) || tries != 3 {
		t.Fatal(err, tries)
	}
}

func TestDiskACL(t *testing.T) {
	in := "\x02\x00\x00\x00\x01\x00\x06\x00\xff\xff\xff\xff\x02\x00\x04\x00\xe8\x03\x00\x00\x20\x00\x00\x00\xff\xff\xff\xff"
	got, err := diskACL([]byte(in))
	if want := "\x01\x00\x00\x00\x01\x00\x06\x00\x02\x00\x04\x00\xe8\x03\x00\x00\x20\x00\x00\x00"; err != nil || string(got) != want {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []string{"", "\x02\x00\x00", "\x01\x00\x00\x00", in[:len(in)-1]} {
		if _, err := diskACL([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// ---- the network ----

func TestRoutes(t *testing.T) {
	v4 := `[{"dst":"default","gateway":"10.1.0.1","dev":"eth0"},{"dst":"10.1.0.0/24","dev":"eth0","protocol":"kernel","scope":"link"},{"dst":"10.9.0.0/16","dev":"eth0","protocol":"static"},{"dst":"10.8.0.0/16","dev":"eth1"}]`
	v6 := `[{"dst":"default","gateway":"fd00::1","dev":"eth0","protocol":"static"},{"dst":"fe80::/64","dev":"eth0","protocol":"kernel"}]`
	got, err := parseRoutes("eth0", []byte(v4), []byte(v6))
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, r := range got {
		s = append(s, strings.Join([]string{r.To, r.Via, map[bool]string{true: "6", false: "4"}[r.V6]}, " "))
	}
	if !slices.Equal(s, []string{"default 10.1.0.1 4", "10.9.0.0/16  4", "default fd00::1 6"}) {
		t.Fatalf("%q", s)
	}
	if got, err := parseRoutes("eth0", nil, nil); err != nil || got != nil {
		t.Fatal(got, err)
	}
	if _, err := parseRoutes("eth0", []byte("no"), nil); err == nil {
		t.Fatal("not JSON")
	}
}

// TestNetRules: the rules name the guest's own addresses only; without a usable
// one there are none, and then the VM does not start. What they do is TestHostileGuestNetwork.
func TestNetRules(t *testing.T) {
	mac, _ := net.ParseMAC("02:42:0a:01:00:02")
	if a := linkLocal(mac); a != netip.MustParseAddr("fe80::42:aff:fe01:2") {
		t.Fatal(a)
	}
	n := &guestNet{Dev: "eth0", MAC: mac.String(), MTU: 1420, PortStart: "0", Addresses: []netip.Prefix{netip.MustParsePrefix("10.1.0.2/24"), netip.MustParsePrefix("fd00::2/64"), netip.MustParsePrefix("fe80::42:aff:fe01:2/64")}}
	rules, err := n.nftRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"policy drop", "ether saddr != 02:42:0a:01:00:02 drop", "ip saddr { 10.1.0.2 }", "ip6 saddr fd00::2", "ip6 saddr fe80::42:aff:fe01:2", "nd-router-advert, nd-redirect } drop", "delete table netdev " + nftTable} {
		if !strings.Contains(rules, w) {
			t.Errorf("%q is not in the rules:\n%s", w, rules)
		}
	}
	for _, bad := range []*guestNet{{Dev: "eth0"}, {Dev: "eth0", MAC: "x"}, {Dev: "eth0", MAC: mac.String()}, {Dev: "e\" h0", MAC: mac.String(), Addresses: n.Addresses}, {MAC: mac.String(), Addresses: n.Addresses}} {
		if r, err := bad.nftRules(); err == nil {
			t.Errorf("%+v: %s", bad, r)
		}
	}

	c := &guestv1.Configure{Network: &guestv1.Network{Hosts: []byte("h")}}
	n.addTo(c)
	if !slices.Equal(c.Network.Addresses, []string{"10.1.0.2/24", "fd00::2/64"}) || c.Network.Mtu != 1420 || string(c.Network.Hosts) != "h" || c.Sysctls["net.ipv4.ip_unprivileged_port_start"] != "0" {
		t.Fatal(c)
	}
	(*guestNet)(nil).addTo(c)
	if c.Network != nil {
		t.Fatal("a VM without a network was told about one")
	}
}
