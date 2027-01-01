package microvm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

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
