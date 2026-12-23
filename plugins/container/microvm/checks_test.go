package microvm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// goodHost is a machine that can run VMs, with files and paths of its own.
func goodHost(files map[string]string, kvm error, there ...string) host {
	base := map[string]string{"/proc/sys/kernel/osrelease": "6.8.0-90-generic"}
	for k, v := range files {
		base[k] = v
	}
	there = append(there, "/sys/fs/cgroup/cgroup.controllers", "/dev/net/tun")
	return host{os: "linux", arch: "amd64",
		read:    func(p string) string { return base[p] },
		exists:  func(p string) bool { return slices.Contains(there, p) },
		missing: func(require.Requirement) bool { return false },
		kvm:     func() error { return kvm }}
}

// TestKvmMissingReasons: each way a machine cannot run VMs gets its own reason
// and its own fix, and what runs instead.
func TestKvmMissingReasons(t *testing.T) {
	const intel, guest, none = "flags : fpu vmx sse", "flags : fpu hypervisor sse", "flags : fpu sse"
	gone := &kvmError{"open", &fs.PathError{Op: "open", Path: "/dev/kvm", Err: syscall.ENOENT}}
	cpu := func(flags string) map[string]string { return map[string]string{"/proc/cpuinfo": flags} }
	other := func(h host, change func(*host)) host { change(&h); return h }
	for name, c := range map[string]struct {
		h    host
		want []string
	}{
		"not Linux":           {other(goodHost(nil, nil), func(h *host) { h.os = "windows" }), []string{"windows", "c/container"}},
		"another processor":   {other(goodHost(nil, nil), func(h *host) { h.arch = "riscv64" }), []string{"riscv64", "c/container"}},
		"module not loaded":   {goodHost(cpu(intel), gone), []string{"sudo modprobe kvm_intel", "/etc/modules-load.d/kvm.conf"}},
		"the same on AMD":     {goodHost(cpu("flags : svm"), gone), []string{"sudo modprobe kvm_amd"}},
		"off in the firmware": {goodHost(cpu(none), gone), []string{"VT-x", "AMD-V", "c/gvisor"}},
		"not nested":          {goodHost(cpu(guest), gone), []string{"nested virtualization", "CPU type host", "c/gvisor"}},
		"an arm64 server":     {other(goodHost(nil, gone), func(h *host) { h.arch = "arm64" }), []string{"arm64", "dedicated machine", "c/gvisor"}},
		"WSL":                 {goodHost(map[string]string{"/proc/sys/kernel/osrelease": "6.6.87.2-microsoft-standard-WSL2"}, gone), []string{"nestedVirtualization=true", "wsl --shutdown"}},
		"in a container":      {goodHost(cpu(intel), gone, "/.dockerenv"), []string{"--device /dev/kvm"}},
		"no permission":       {goodHost(nil, &kvmError{"open", syscall.EACCES}), []string{"has to run as root", "DeviceAllow=/dev/kvm rw"}},
		"in use":              {goodHost(nil, &kvmError{"create", syscall.EBUSY}), []string{"VirtualBox", "modprobe -r"}},
		"fails halfway":       {goodHost(nil, &kvmError{"create", syscall.EIO}), []string{"making a VM with it failed", "dmesg", "c/gvisor"}},
		"an old kernel":       {goodHost(map[string]string{"/proc/sys/kernel/osrelease": "5.4.0-1"}, nil), []string{"5.10", "5.4.0-1", "Update"}},
		"cgroup v1":           {other(goodHost(nil, nil), func(h *host) { h.exists = func(p string) bool { return p == "/dev/net/tun" } }), []string{"systemd.unified_cgroup_hierarchy=1"}},
		"no tun":              {other(goodHost(nil, nil), func(h *host) { h.exists = func(p string) bool { return p != "/dev/net/tun" } }), []string{"sudo modprobe tun"}},
		"no nft": {other(goodHost(nil, nil), func(h *host) {
			h.missing = func(r require.Requirement) bool { return slices.Contains(r.Binaries, "nft") }
		}), []string{"every microVM needs it", "nftables"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := c.h.check()
			if err == nil {
				t.Fatal("this machine was accepted")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q is not in: %v", w, err)
				}
			}
		})
	}
	if err := goodHost(cpu(intel), nil).check(); err != nil {
		t.Fatal(err)
	}
	// The component says it instead of offering anything, and touches nothing.
	dir := t.TempDir()
	m := &vms{log: testLog(t), host: goodHost(cpu(none), gone)}
	if _, err := m.runtime(t.Context(), container.Config{}, nil, dir); err == nil || !strings.Contains(err.Error(), "VT-x") {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 || m.s.Load() != nil {
		t.Fatalf("it began anyway: %v", es)
	}
}

// TestHostSetupWarnings: what makes VMs less well apart on this machine is told
// with its fix and stops nothing; what only costs speed is a remark.
func TestHostSetupWarnings(t *testing.T) {
	if v := goodHost(nil, nil).verdict("90ms", nil); v.Status != "ok" || v.Detail != "" || !strings.Contains(v.Value, "90ms") {
		t.Fatalf("%+v", v)
	}
	v := goodHost(map[string]string{"/sys/devices/system/cpu/smt/active": "1", "/proc/cpuinfo": "flags : hypervisor"}, nil).verdict("1s", nil)
	if v.Status != "ok" || !strings.Contains(v.Detail, "smt/control") || !strings.Contains(v.Detail, "slower") {
		t.Fatalf("%+v", v)
	}
	bad := goodHost(map[string]string{"/sys/kernel/mm/ksm/run": "1", "/sys/devices/system/cpu/vulnerabilities/mds": "Vulnerable: Clear CPU buffers attempted, no microcode",
		"/sys/devices/system/cpu/vulnerabilities/l1tf": "Mitigation: PTE Inversion"}, nil)
	v = bad.verdict("1s", nil)
	if v.Status != "warn" || !strings.Contains(v.Detail, "/sys/kernel/mm/ksm/run") || !strings.Contains(v.Detail, "flaw mds") || strings.Contains(v.Detail, "l1tf") || v.Fix == "" {
		t.Fatalf("%+v", v)
	}
	v = bad.verdict("", errors.New("no space"))
	if v.Status != "warn" || v.Detail != "no space" || v.Command != "sudo systemctl restart kild-agent" {
		t.Fatalf("%+v", v)
	}
}

func TestOlderThan(t *testing.T) {
	for v, want := range map[string]bool{"5.4.0-1": true, "4.18.0-553.el8": true, "5.10.0": false, "5.15.1": false, "6.8.0-90-generic": false, "10.1": false, "odd": false} {
		if olderThan(v, 5, 10) != want {
			t.Errorf("%s: %v", v, !want)
		}
	}
}

// ---- helpers ----

// fakeRelease is a manifest with small programs in the real one's form, and a mirror that has them.
func fakeRelease(t *testing.T) (m *helpers.Manifest, mirror string) {
	t.Helper()
	mirror = t.TempDir()
	const elf = "\x7fELF"
	pack := func(name, url string, files ...string) helpers.Helper {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		w := tar.NewWriter(z)
		for _, f := range files {
			body := elf + filepath.Base(f)
			if err := errors.Join(w.WriteHeader(&tar.Header{Name: f, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}), second(w.Write([]byte(body)))); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(w.Close(), z.Close()); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(mirror, "example.test", filepath.FromSlash(url))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, b.Bytes(), 0o600)); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b.Bytes())
		return helpers.Helper{Name: name, Version: "1.0.0", Platforms: map[string]helpers.Artifact{
			"linux/" + runtime.GOARCH: {URL: "https://example.test/" + url, SHA256: hex.EncodeToString(sum[:]), Size: int64(b.Len()), Archive: "tar.gz", Files: files}}}
	}
	return &helpers.Manifest{Schema: 1, Helpers: []helpers.Helper{
		pack(helperFirecracker, "fc.tgz", "release-v1.0.0/firecracker-v1.0.0", "release-v1.0.0/jailer-v1.0.0"),
		pack(helperKernel, "kernel.tgz", "kild-guest-kernel"), pack(helperInit, "init.tgz", "kild-init"),
	}}, mirror
}

func second(_ int, err error) error { return err }

// TestHelpersOffline: a machine without internet says where the files go and how
// to get them, runs with files that were carried to it, and refuses changed ones.
func TestHelpersOffline(t *testing.T) {
	manifest, mirror := fakeRelease(t)
	manager := func(dir string) *helpers.Manager {
		return helpers.New(helpers.Options{DataDir: dir, Manifest: manifest, OS: "linux"})
	}
	c, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILD_HELPERS_RETRIES", "0")

	t.Setenv("KILD_HELPERS_MIRROR", t.TempDir()) // stands for no internet: nothing is there
	here := t.TempDir()
	_, err = findAssets(t.Context(), manager(here), c)
	if err == nil {
		t.Fatal("found without a network")
	}
	for _, w := range []string{"kild helpers fetch firecracker --os linux --arch " + runtime.GOARCH, "usb/helpers/firecracker", filepath.Join(here, "helpers")} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%q is not in: %v", w, err)
		}
	}

	t.Setenv("KILD_HELPERS_MIRROR", mirror) // another machine, with internet
	usb := t.TempDir()
	want, err := findAssets(t.Context(), manager(usb), c)
	if err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{want.firecracker: "firecracker-v1.0.0", want.jailer: "jailer-v1.0.0", want.kernel: "kild-guest-kernel", want.init: "kild-init"} {
		if b, err := os.ReadFile(p); err != nil || string(b) != "\x7fELF"+body {
			t.Fatalf("%s: %q %v", p, b, err)
		}
	}

	t.Setenv("KILD_HELPERS_MIRROR", t.TempDir())
	to := filepath.Join(here, "helpers")
	if err := errors.Join(os.RemoveAll(to), os.CopyFS(to, os.DirFS(filepath.Join(usb, "helpers")))); err != nil { // CopyFS replaces nothing
		t.Fatal(err)
	}
	got, err := findAssets(t.Context(), manager(here), c)
	if err != nil || !strings.HasPrefix(got.jailer, here) {
		t.Fatalf("%+v %v", got, err)
	}
	if err := errors.Join(os.Chmod(got.firecracker, 0o755), os.WriteFile(got.firecracker, []byte("\x7fELFsomething else"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if a, err := findAssets(t.Context(), manager(here), c); err == nil {
		t.Fatalf("a changed Firecracker was accepted: %+v", a)
	}
}

// TestGuestFiles: without a pinned kernel, a setting or a file next to the helpers names one.
func TestGuestFiles(t *testing.T) {
	dir := t.TempDir()
	m := helpers.New(helpers.Options{DataDir: dir, Manifest: &helpers.Manifest{Schema: 1}})
	_, err := findGuest(t.Context(), m, helperKernel, "kernel", "")
	_, both := findAssets(t.Context(), m, Config{}) // names what is missing at once, before it downloads anything
	_, one := findAssets(t.Context(), m, Config{Kernel: filepath.Join(dir, "vmlinux")})
	kernel, kildInit := filepath.Join(m.Dir(), helperKernel+"-"+runtime.GOARCH), filepath.Join(m.Dir(), helperInit+"-"+runtime.GOARCH)
	for _, c := range []struct {
		err  error
		want []string
		not  string
	}{{err, []string{kernel, guestHelp, "sudo systemctl restart kild-agent"}, kildInit}, {both, []string{kernel, kildInit, guestHelp}, "Firecracker"}, {one, []string{kildInit}, kernel}} {
		for _, w := range c.want {
			if c.err == nil || !strings.Contains(c.err.Error(), w) {
				t.Errorf("%q is not in: %v", w, c.err)
			}
		}
		if c.err != nil && strings.Contains(c.err.Error(), c.not) {
			t.Errorf("%q is in: %v", c.not, c.err)
		}
	}
	p := filepath.Join(m.Dir(), helperKernel+"-"+runtime.GOARCH)
	if err := errors.Join(os.MkdirAll(m.Dir(), 0o755), os.WriteFile(p, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if got, err := findGuest(t.Context(), m, helperKernel, "kernel", ""); err != nil || got != p {
		t.Fatal(got, err)
	}
	if got, err := findGuest(t.Context(), m, helperInit, "init", p); err != nil || got != p {
		t.Fatal(got, err)
	}
	if _, err := findGuest(t.Context(), m, helperInit, "init", dir); err == nil || !strings.Contains(err.Error(), "the setting init") {
		t.Fatal(err)
	}
}

// TestKernelReadable: each VM opens the kernel as its own user, so a private file is found out before a VM is.
func TestKernelReadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such modes")
	}
	manifest, mirror := fakeRelease(t)
	t.Setenv("KILD_HELPERS_MIRROR", mirror)
	p := filepath.Join(t.TempDir(), "vmlinux")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := helpers.New(helpers.Options{DataDir: t.TempDir(), Manifest: manifest, OS: "linux"})
	if _, err := findAssets(t.Context(), m, Config{Kernel: p}); err == nil || !strings.Contains(err.Error(), "sudo chmod 644 "+p) {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if a, err := findAssets(t.Context(), m, Config{Kernel: p}); err != nil || a.kernel != p {
		t.Fatal(a, err)
	}
}

// TestAssetsOnce: whoever comes while the parts are fetched waits for them, and gives up when it is out of time.
func TestAssetsOnce(t *testing.T) {
	manifest, mirror := fakeRelease(t)
	t.Setenv("KILD_HELPERS_MIRROR", mirror)
	s := &settings{stateDir: t.TempDir(), fetch: make(chan struct{}, 1)}
	s.fetch <- struct{}{} // another one is at it
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.ready(ctx, nil); err == nil || !strings.Contains(err.Error(), "still getting them") {
		t.Fatal(err)
	}
	<-s.fetch
	a, err := findAssets(t.Context(), helpers.New(helpers.Options{DataDir: s.stateDir, Manifest: manifest, OS: "linux"}), Config{})
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(s.stateDir, "initrd")
	if err := writeInitrd(a.init, to); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(to)
	if err != nil {
		t.Fatal(err)
	}
	checkInitrd(t, b, "\x7fELFkild-init")
	if err := writeInitrd(filepath.Join(mirror, "example.test", "fc.tgz"), to); err == nil || !strings.Contains(err.Error(), "not a Linux program") {
		t.Fatal(err)
	}
}

// checkInitrd reads the cpio as a kernel does.
func checkInitrd(t *testing.T, b []byte, program string) {
	t.Helper()
	var names []string
	for off := 0; off < len(b); {
		h := b[off:]
		if string(h[:6]) != "070701" {
			t.Fatalf("no header at %d", off)
		}
		field := func(i int) int {
			v, err := hex.DecodeString(string(h[6+8*i : 14+8*i]))
			if err != nil {
				t.Fatal(err)
			}
			return int(v[0])<<24 | int(v[1])<<16 | int(v[2])<<8 | int(v[3])
		}
		size, nameLen := field(6), field(11)
		name := string(h[110 : 110+nameLen-1])
		data := off + (110+nameLen+3)&^3
		names = append(names, name)
		switch name {
		case "init":
			if field(1) != 0o100755 || string(b[data:data+size]) != program {
				t.Errorf("init: mode %o, %d bytes", field(1), size)
			}
		case "dev/console":
			if field(1) != 0o020600 || field(9) != 5 || field(10) != 1 {
				t.Errorf("the console is %o %d:%d", field(1), field(9), field(10))
			}
		}
		off = (data + size + 3) &^ 3
	}
	if !slices.Equal(names, []string{"dev", "dev/console", "init", "TRAILER!!!"}) {
		t.Fatal(names)
	}
}

// ---- settings ----

func TestSchema(t *testing.T) {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(instanceSchema, &sc); err != nil {
		t.Fatal(err)
	}
	for _, k := range dropped {
		if _, ok := sc.Properties[k]; ok {
			t.Errorf("%s means nothing here", k)
		}
	}
	// Every field of Config has a setting, and every setting of props a field.
	var c map[string]any
	b, err := json.Marshal(Config{})
	if err = errors.Join(err, json.Unmarshal(b, &c)); err != nil {
		t.Fatal(err)
	}
	var own map[string]any
	if err := json.Unmarshal([]byte(props), &own); err != nil {
		t.Fatal(err)
	}
	for k := range c {
		if own[k] == nil {
			t.Errorf("the field %s has no setting", k)
		}
	}
	for k := range own {
		if _, ok := c[k]; !ok {
			t.Errorf("the setting %s has no field", k)
		}
		if p := sc.Properties[k]; p["title"] == nil || p["default"] == nil {
			t.Errorf("%s has no title or no default", k)
		}
	}
	if most := sc.Properties["maxMounts"]["maximum"]; most != float64(maxVolumes) { // c/container's is what a VM has no interrupts for
		t.Errorf("%v volumes can be allowed", most)
	}
	got, err := readConfig([]byte(`{"maxVcpus": 4, "namespace": "x"}`))
	if err != nil || got.MaxVCPUs != 4 || got.OverheadMemoryMiB != 48 || !got.Balloon || got.WritableDiskGiB != 10 {
		t.Fatalf("%+v %v", got, err)
	}
	m := &vms{log: testLog(t), host: goodHost(nil, nil)}
	for config, want := range map[string]string{`{"guestTimeoutMs": 2000, "guestPingMs": 1500}`: "at least twice guestPingMs", `{"consoleDir": "vms"}`: "Set the full path"} {
		if _, err := m.runtime(t.Context(), container.Config{}, []byte(config), t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(config, err)
		}
	}
}
