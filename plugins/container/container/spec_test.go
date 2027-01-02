package container

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/gpu"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// testConfig is the schema defaults, as a fresh instance gets them.
func testConfig(t *testing.T) Config {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Default    json.RawMessage `json:"default"`
			Properties map[string]struct {
				Default json.RawMessage `json:"default"`
			} `json:"properties"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(instanceSchema, &schema); err != nil {
		t.Fatal(err)
	}
	m := map[string]json.RawMessage{}
	for k, p := range schema.Properties {
		if p.Default != nil {
			m[k] = p.Default
			continue
		}
		if p.Properties == nil {
			continue // a secret: no default
		}
		sub := map[string]json.RawMessage{}
		for sk, sp := range p.Properties {
			sub[sk] = sp.Default
		}
		m[k], _ = json.Marshal(sub)
	}
	raw, _ := json.Marshal(m)
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func buildOCI(t *testing.T, s *containerv1.WorkloadSpec, c Config, img ocispec.ImageConfig, gpus ...*gpu.Edits) *specs.Spec {
	t.Helper()
	handle := handleFor(s.WorkloadId)
	in := buildInput{Spec: s, Handle: handle, Image: img, Cfg: c, CgroupsPath: cgroupPathFor(c.CgroupParent, handle)}
	for _, m := range s.Mounts {
		in.Binds = append(in.Binds, bindMount{Source: dir.DataPath(c.VolumeRoot, m.VolumeId), Dest: m.Path, ReadOnly: m.ReadOnly})
	}
	if c.UserNamespaces {
		in.IDs = &idRange{Base: c.IDBase}
	}
	for _, e := range gpus {
		in.GPU = e
	}
	ctx := namespaces.WithNamespace(context.Background(), "test")
	sp, err := oci.GenerateSpecWithPlatform(ctx, nil, "linux/amd64", &containers.Container{ID: handle}, specOpts(in)...)
	if err != nil {
		t.Fatalf("generate spec: %v", err)
	}
	return sp
}

// assertUnprivileged is the hostile-corpus invariant: whatever the input, the
// OCI spec grants nothing beyond the allowlist.
func assertUnprivileged(t *testing.T, name string, sp *specs.Spec, c Config) {
	t.Helper()
	caps := sp.Process.Capabilities
	for set, list := range map[string][]string{"bounding": caps.Bounding, "effective": caps.Effective, "permitted": caps.Permitted} {
		for _, cp := range list {
			if !slices.Contains(allowedCaps, cp) {
				t.Errorf("%s: %s capability %s is outside the allowlist", name, set, cp)
			}
		}
	}
	if len(caps.Ambient) > 0 || len(caps.Inheritable) > 0 {
		t.Errorf("%s: ambient/inheritable capabilities %v %v", name, caps.Ambient, caps.Inheritable)
	}
	if !sp.Process.NoNewPrivileges {
		t.Errorf("%s: no-new-privileges is off", name)
	}
	want := map[specs.LinuxNamespaceType]bool{specs.PIDNamespace: false, specs.IPCNamespace: false, specs.UTSNamespace: false,
		specs.MountNamespace: false, specs.NetworkNamespace: false, specs.CgroupNamespace: false}
	if c.UserNamespaces {
		want[specs.UserNamespace] = false
	}
	for _, ns := range sp.Linux.Namespaces {
		if ns.Path != "" {
			if _, ok := netnsAllowed(ns.Path, c.NetnsRoots); ns.Type != specs.NetworkNamespace || !ok {
				t.Errorf("%s: joins host namespace %s at %s", name, ns.Type, ns.Path)
			}
		}
		want[ns.Type] = true
	}
	for typ, seen := range want {
		if !seen {
			t.Errorf("%s: no own %s namespace (shares the host's)", name, typ)
		}
	}
	if c.UserNamespaces && (len(sp.Linux.UIDMappings) != 1 || sp.Linux.UIDMappings[0].HostID < 65536) {
		t.Errorf("%s: user namespace maps to host IDs %v", name, sp.Linux.UIDMappings)
	}
	if len(sp.Linux.Devices) > 0 {
		t.Errorf("%s: device nodes %v", name, sp.Linux.Devices)
	}
	if r := sp.Linux.Resources; r == nil || len(r.Devices) == 0 || r.Devices[0].Allow || r.Devices[0].Access != "rwm" {
		t.Errorf("%s: device cgroup does not start with deny-all", name)
	}
	if len(sp.Linux.Sysctl) > 0 {
		t.Errorf("%s: sysctls %v", name, sp.Linux.Sysctl)
	}
	if len(sp.Linux.MaskedPaths) == 0 || len(sp.Linux.ReadonlyPaths) == 0 {
		t.Errorf("%s: /proc paths are not masked", name)
	}
	if runtime.GOOS == "linux" && (sp.Linux.Seccomp == nil || len(sp.Linux.Seccomp.Syscalls) == 0) {
		t.Errorf("%s: no seccomp profile", name)
	}
	for _, m := range sp.Mounts {
		if m.Type != "bind" && !slices.Contains(m.Options, "bind") && !slices.Contains(m.Options, "rbind") {
			if m.Type == "sysfs" && !slices.Contains(m.Options, "ro") {
				t.Errorf("%s: writable sysfs", name)
			}
			continue
		}
		if m.Source == "/sys" && m.Destination == "/sys" { // withHostSysfs: only for a user namespace in a host-owned netns
			if !c.UserNamespaces || !slices.Contains(m.Options, "ro") || !slices.Contains(m.Options, "nosuid") {
				t.Errorf("%s: host /sys bind %v without a user namespace or read-only", name, m.Options)
			}
			continue
		}
		volRoot := filepath.Clean(c.VolumeRoot) + string(filepath.Separator)
		if !strings.HasPrefix(filepath.Clean(m.Source), volRoot) {
			t.Errorf("%s: bind mount of host path %s at %s", name, m.Source, m.Destination)
		}
		if underSystemPath(m.Destination) {
			t.Errorf("%s: bind mount over %s", name, m.Destination)
		}
	}
	if sp.Process.User.UID == 0 && !c.UserNamespaces {
		t.Errorf("%s: root without a user namespace", name)
	}
}

// fromCompose is a test-only Compose → spec mapping of the fields an importer
// can express. Everything else is dropped; the point is that dropping is the
// only option, because the spec has nowhere to put it.
func fromCompose(t *testing.T, path string) map[string]*containerv1.WorkloadSpec {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	strs := func(v any) []string {
		switch x := v.(type) {
		case string:
			return strings.Fields(x)
		case []any:
			var out []string
			for _, e := range x {
				out = append(out, toString(e))
			}
			return out
		}
		return nil
	}
	out := map[string]*containerv1.WorkloadSpec{}
	for name, svc := range doc.Services {
		s := &containerv1.WorkloadSpec{WorkloadId: "hostile-" + name, Image: &containerv1.Image{Ref: toString(svc["image"])},
			Process: &containerv1.Process{Command: strs(svc["command"]), Entrypoint: strs(svc["entrypoint"]), User: toString(svc["user"])},
			Env:     map[string]string{}, Labels: map[string]string{}}
		if env, ok := svc["environment"].(map[string]any); ok {
			for k, v := range env {
				s.Env[k] = toString(v)
			}
		}
		if l, ok := svc["labels"].(map[string]any); ok {
			for k, v := range l {
				s.Labels[k] = toString(v)
			}
		}
		vols, _ := svc["volumes"].([]any)
		for _, v := range vols {
			str, ok := v.(string)
			if !ok {
				continue // long syntax: type bind is a host path, dropped
			}
			src, dst, _ := strings.Cut(str, ":")
			dst, _, _ = strings.Cut(dst, ":")
			if strings.HasPrefix(src, "/") || strings.HasPrefix(src, ".") || strings.HasPrefix(src, "~") {
				continue // host path: dropped
			}
			s.Mounts = append(s.Mounts, &containerv1.Mount{VolumeId: src, Path: dst, LeaseGeneration: 1})
		}
		out[name] = s
	}
	return out
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := yaml.Marshal(v)
	return strings.TrimSpace(string(b))
}

func TestHostileComposeCorpus(t *testing.T) {
	c := testConfig(t)
	files, _ := filepath.Glob("testdata/hostile/*.yaml")
	if len(files) < 5 {
		t.Fatalf("corpus has %d files", len(files))
	}
	for _, f := range files {
		for name, s := range fromCompose(t, f) {
			label := filepath.Base(f) + "/" + name
			if d := validate(s, c); len(d.Errors) > 0 {
				t.Logf("%s: rejected at %s: %s", label, d.Errors[0].Path, d.Errors[0].Message)
				continue // refused before deploy: no workload at all
			}
			sp := buildOCI(t, s, c, ocispec.ImageConfig{Cmd: []string{"sh"}})
			assertUnprivileged(t, label, sp, c)
			if v := sp.Process.Env; slices.ContainsFunc(v, func(e string) bool { return strings.HasPrefix(e, "kild.managed-by") }) {
				t.Errorf("%s: label leaked into env", label)
			}
		}
	}
}

// TestHostileSpecs feeds the spec itself hostile values: they are refused by
// validation, or end up harmless.
func TestHostileSpecs(t *testing.T) {
	c := testConfig(t)
	base := func() *containerv1.WorkloadSpec {
		return &containerv1.WorkloadSpec{WorkloadId: "w", Image: &containerv1.Image{Ref: "alpine"}, Resources: &containerv1.Resources{MemoryBytes: 64 << 20}}
	}
	refused := map[string]func(*containerv1.WorkloadSpec){
		"volume id escapes the root": func(s *containerv1.WorkloadSpec) {
			s.Mounts = []*containerv1.Mount{{VolumeId: "../../etc", Path: "/x", LeaseGeneration: 1}}
		},
		"volume id absolute": func(s *containerv1.WorkloadSpec) {
			s.Mounts = []*containerv1.Mount{{VolumeId: "/etc", Path: "/x", LeaseGeneration: 1}}
		},
		"mount over /proc": func(s *containerv1.WorkloadSpec) {
			s.Mounts = []*containerv1.Mount{{VolumeId: "v", Path: "/proc/sys", LeaseGeneration: 1}}
		},
		"mount over /dev via ..": func(s *containerv1.WorkloadSpec) {
			s.Mounts = []*containerv1.Mount{{VolumeId: "v", Path: "/x/../dev", LeaseGeneration: 1}}
		},
		"mount without a lease": func(s *containerv1.WorkloadSpec) { s.Mounts = []*containerv1.Mount{{VolumeId: "v", Path: "/data"}} },
		"too many volumes":      func(s *containerv1.WorkloadSpec) { s.Mounts = manyMounts(c.MaxMounts + 1) },
		"host netns via /proc":  func(s *containerv1.WorkloadSpec) { s.Network = &containerv1.NetworkJoin{NetnsPath: "/proc/1/ns/net"} },
		"netns escaping the root": func(s *containerv1.WorkloadSpec) {
			s.Network = &containerv1.NetworkJoin{NetnsPath: "/run/netns/../../proc/1/ns/net"}
		},
		"file over /proc": func(s *containerv1.WorkloadSpec) {
			s.Files = []*containerv1.FileMount{{Path: "/proc/sysrq-trigger", Content: []byte("c")}}
		},
		"file inside a volume": func(s *containerv1.WorkloadSpec) {
			s.Mounts = []*containerv1.Mount{{VolumeId: "v", Path: "/data", LeaseGeneration: 1}}
			s.Files = []*containerv1.FileMount{{Path: "/data/x"}}
		},
		"runtime not allowed": func(s *containerv1.WorkloadSpec) {
			s.RuntimeHints = map[string]string{"container/runtime": "/tmp/evil-runtime"}
		},
		"foreign architecture": func(s *containerv1.WorkloadSpec) {
			s.Architecture = containerv1.Architecture_ARCHITECTURE_RISCV64
			if runtime.GOARCH == "riscv64" {
				s.Architecture = containerv1.Architecture_ARCHITECTURE_ARM64
			}
		},
		"gpu":                           func(s *containerv1.WorkloadSpec) { s.Resources.Gpus = 1 },
		"env name with =":               func(s *containerv1.WorkloadSpec) { s.Env = map[string]string{"A=B": "x"} },
		"user with shell metacharacter": func(s *containerv1.WorkloadSpec) { s.Process = &containerv1.Process{User: "root;id"} },
	}
	for name, mutate := range refused {
		s := base()
		mutate(s)
		if d := validate(s, c); len(d.Errors) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	// Accepted but harmless: unknown hints are ignored, root runs in a user namespace.
	s := base()
	s.RuntimeHints = map[string]string{"container/privileged": "true", "docker/privileged": "true"}
	s.Process = &containerv1.Process{User: "0"}
	d := validate(s, c)
	if len(d.Errors) > 0 {
		t.Fatalf("harmless spec refused: %v", d.Errors)
	}
	sort.Strings(d.Ignored)
	if !slices.Equal(d.Ignored, []string{"/runtimeHints/container/privileged", "/runtimeHints/docker/privileged"}) {
		t.Errorf("ignored = %v", d.Ignored)
	}
	assertUnprivileged(t, "root user", buildOCI(t, s, c, ocispec.ImageConfig{Cmd: []string{"sh"}}), c)
}

// A container with a GPU has its devices, the driver's files, a hook and a
// variable more than one without, and is the same in everything else.
func TestGPUSpec(t *testing.T) {
	c := testConfig(t)
	s := &containerv1.WorkloadSpec{WorkloadId: "w", Image: &containerv1.Image{Ref: "alpine"}, Env: map[string]string{"A": "1", gpu.Visible: "all"}, Resources: &containerv1.Resources{MemoryBytes: 64 << 20}}
	img := ocispec.ImageConfig{Cmd: []string{"sh"}, Env: []string{"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_CTK_DEBUG=true"}}
	e := &gpu.Edits{Env: []string{"CARD=1", gpu.Visible + "=void"}, Devices: []specs.LinuxDevice{{Path: "/dev/nvidia1", Type: "c", Major: 195, Minor: 1}},
		Rules:  []specs.LinuxDeviceCgroup{{Allow: true, Type: "c", Major: new(int64(195)), Minor: new(int64(1)), Access: "rw"}},
		Mounts: []specs.Mount{{Destination: "/usr/lib/libcuda.so", Type: "bind", Source: "/usr/lib/libcuda.so", Options: []string{"bind", "ro"}}}, Hooks: []specs.Hook{{Path: "/usr/bin/nvidia-cdi-hook"}}}
	without, with := buildOCI(t, s, c, img), buildOCI(t, s, c, img, e)
	assertUnprivileged(t, "without a GPU", without, c)
	if env := without.Process.Env; !slices.Contains(env, gpu.Visible+"=void") || slices.ContainsFunc(env, func(kv string) bool { return strings.HasSuffix(kv, "=all") || strings.HasPrefix(kv, "NVIDIA_CTK_") }) {
		t.Errorf("without a GPU the variables are %q", env)
	}
	if !reflect.DeepEqual(with.Linux.Resources.Devices[len(without.Linux.Resources.Devices):], e.Rules) || !reflect.DeepEqual(with.Linux.Devices, e.Devices) || !reflect.DeepEqual(with.Hooks, &specs.Hooks{CreateContainer: e.Hooks}) || !reflect.DeepEqual(with.Mounts[len(without.Mounts):], e.Mounts) {
		t.Errorf("it has the devices %v, the rules %v, the hooks %v and the mounts %v", with.Linux.Devices, with.Linux.Resources.Devices, with.Hooks, with.Mounts)
	}
	with.Linux.Devices, with.Linux.Resources.Devices, with.Hooks, with.Mounts = without.Linux.Devices, without.Linux.Resources.Devices, without.Hooks, with.Mounts[:len(without.Mounts)]
	with.Process.Env = slices.DeleteFunc(with.Process.Env, func(kv string) bool { return kv == "CARD=1" })
	if !reflect.DeepEqual(with, without) {
		t.Errorf("a GPU changed more:\n%+v\n%+v", with, without)
	}
}

// What cannot have a GPU is told so before a deploy, and how it can.
func TestGPUNeedsNative(t *testing.T) {
	c := testConfig(t)
	c.GPU = true
	foreign := containerv1.Architecture_ARCHITECTURE_RISCV64
	if runtime.GOARCH == "riscv64" {
		foreign = containerv1.Architecture_ARCHITECTURE_ARM64
	}
	for want, change := range map[string]func(*containerv1.WorkloadSpec){
		"":                               func(s *containerv1.WorkloadSpec) { s.Architecture = hostArch() },
		"Set its architecture to":        func(s *containerv1.WorkloadSpec) { s.Architecture = foreign },
		"cannot start from a checkpoint": func(s *containerv1.WorkloadSpec) { s.RestoreFrom = "ck" },
	} {
		s := &containerv1.WorkloadSpec{WorkloadId: "w", Image: &containerv1.Image{Ref: "alpine"}, Resources: &containerv1.Resources{Gpus: 1, MemoryBytes: 64 << 20}}
		change(s)
		said := ""
		for _, e := range validate(s, c).Errors {
			if e.Path == "/resources/gpus" || e.Path == "/restoreFrom" {
				said += e.Message
			}
		}
		if (said == "") != (want == "") || !strings.Contains(said, want) {
			t.Errorf("it says %q, not %q", said, want)
		}
		off := c
		off.GPU = false
		if d := validate(s, off); !slices.ContainsFunc(d.Errors, func(e *componentv1.FieldError) bool { return e.Message == gpu.Off }) {
			t.Errorf("switched off, it says %v", d.Errors)
		}
	}
	vm := &backend{env: &sdk.Env{}, fl: Flavor{VM: savedVM{}}}
	if _, err := vm.cfg.Set([]byte(`{"gpu": true}`)); err != nil { // its form has no such switch, the API does not mind
		t.Fatal(err)
	}
	if d := vm.validateSpec(&containerv1.WorkloadSpec{WorkloadId: "w", Resources: &containerv1.Resources{Gpus: 1}}); !slices.ContainsFunc(d.Errors, func(e *componentv1.FieldError) bool { return strings.Contains(e.Message, "to a virtual machine") }) {
		t.Errorf("a virtual machine is given a GPU: %v", d.Errors)
	}
	if vm.newGPU(*vm.cfg.Get(), nil).Settings.GPU {
		t.Error("a virtual machine's backend looks for cards")
	}
}

func manyMounts(n int) []*containerv1.Mount {
	var out []*containerv1.Mount
	for i := range n {
		out = append(out, &containerv1.Mount{VolumeId: "v" + string(rune('a'+i)), Path: "/m" + string(rune('a'+i)), LeaseGeneration: 1})
	}
	return out
}

func TestSpecMapping(t *testing.T) {
	c := testConfig(t)
	s := &containerv1.WorkloadSpec{WorkloadId: "01JXYZ", Image: &containerv1.Image{Ref: "nginx"},
		Process:   &containerv1.Process{Command: []string{"nginx", "-g", "daemon off;"}, Workdir: "/srv", User: "101:101"},
		Env:       map[string]string{"A": "1", "KILD_VOLUME_NAME": "mine"},
		Resources: &containerv1.Resources{CpuMillis: 500, MemoryBytes: 128 << 20, Pids: 100, IoWeight: 200},
		Mounts: []*containerv1.Mount{{VolumeId: "vol1", Path: "/data/", Name: "pg", LeaseGeneration: 1},
			{VolumeId: "vol2", Path: "/cache", ReadOnly: true, LeaseGeneration: 1}},
	}
	sp := buildOCI(t, s, c, ocispec.ImageConfig{Entrypoint: []string{"/docker-entrypoint.sh"}, Cmd: []string{"nginx"}, Env: []string{"PATH=/usr/bin"}, WorkingDir: "/"})
	if got := strings.Join(sp.Process.Args, " "); got != "/docker-entrypoint.sh nginx -g daemon off;" {
		t.Errorf("args %q", got)
	}
	if sp.Version != "1.0.2" {
		t.Errorf("spec version %s: crun before 1.14.3 starts only 1.0", sp.Version)
	}
	if sp.Process.Cwd != "/srv" || sp.Process.User.UID != 101 || sp.Process.User.GID != 101 {
		t.Errorf("cwd %s user %v", sp.Process.Cwd, sp.Process.User)
	}
	env := strings.Join(sp.Process.Env, "\n")
	for _, want := range []string{"PATH=/usr/bin", "A=1", "KILD_VOLUME_NAME=mine", "KILD_VOLUME_MOUNT_PATH=/data", "RAILWAY_VOLUME_NAME=pg",
		`KILD_VOLUMES=[{"name":"pg","mountPath":"/data"},{"name":"vol2","mountPath":"/cache"}]`} {
		if !strings.Contains(env, want) {
			t.Errorf("env misses %s:\n%s", want, env)
		}
	}
	r := sp.Linux.Resources
	if *r.Memory.Limit != 128<<20 || *r.Memory.Swap != 128<<20 || *r.CPU.Quota != 50000 || *r.CPU.Period != 100000 || r.Pids.Limit != nil && *r.Pids.Limit != 100 || *r.BlockIO.Weight != 200 {
		t.Errorf("resources %+v", r)
	}
	if sp.Linux.CgroupsPath != "/kild/k-01JXYZ" {
		t.Errorf("cgroups path %s", sp.Linux.CgroupsPath)
	}
	ro := false
	for _, m := range sp.Mounts {
		if m.Destination == "/cache" {
			ro = slices.Contains(m.Options, "ro")
		}
	}
	if !ro {
		t.Errorf("read-only volume mounted writable")
	}
	// Entrypoint override drops the image command, like Docker.
	s.Process = &containerv1.Process{Entrypoint: []string{"/bin/sh", "-c"}, Command: []string{"echo hi"}}
	if got := strings.Join(buildOCI(t, s, c, ocispec.ImageConfig{Entrypoint: []string{"/x"}, Cmd: []string{"y"}}).Process.Args, " "); got != "/bin/sh -c echo hi" {
		t.Errorf("entrypoint override args %q", got)
	}
}

func TestHandleAndIDs(t *testing.T) {
	if h := handleFor("conf-lifecycle-ab12"); h != "k-conf-lifecycle-ab12" {
		t.Errorf("handle %s", h)
	}
	for _, id := range []string{"has space", "../x", strings.Repeat("a", 80), "a--b"} {
		if h := handleFor(id); !idGrammar.MatchString(h) || len(h) > 76 {
			t.Errorf("handleFor(%q) = %q is not a containerd id", id, h)
		}
	}
	a, err := loadIDs(filepath.Join(t.TempDir(), "ids.json"), 1000000, 2)
	if err != nil {
		t.Fatal(err)
	}
	x, _ := a.get("res-a")
	y, _ := a.get("res-b")
	again, _ := a.get("res-a")
	if x != 1000000 || y != 1000000+65536 || again != x {
		t.Errorf("ranges %d %d %d", x, y, again)
	}
	if _, err := a.get("res-c"); err == nil {
		t.Errorf("third range handed out with idRanges=2")
	}
	for _, tc := range []struct{ id, want uint32 }{{0, 2000000}, {1000, 2001000}, {2000000 + 5, 2000005}, {1000000 + 70, 2000070}, {1000000 + 65536 + 7, 2000007}} {
		if got, _ := shiftID(tc.id, 2000000, 1000000); got != tc.want {
			t.Errorf("shiftID(%d) = %d, want %d", tc.id, got, tc.want)
		}
	}
}

func TestNetnsAllowed(t *testing.T) {
	roots := []string{"/run/netns", "/var/run/netns"}
	for p, want := range map[string]bool{"/run/netns/kild-net-a": true, "/var/run/netns/x": true, "/run/netns/../x": false,
		"/run/netns/a/b": false, "/proc/1/ns/net": false, "run/netns/x": false, "/run/netns": false} {
		if _, got := netnsAllowed(p, roots); got != want {
			t.Errorf("netnsAllowed(%q) = %v", p, got)
		}
	}
}

func TestSchemaLints(t *testing.T) {
	if issues := schema.Lint(instanceSchema, schema.DefaultLimits); len(issues) > 0 {
		t.Errorf("schema issues: %v", issues)
	}
	if _, err := schema.Compile(instanceSchema); err != nil {
		t.Error(err)
	}
}

// A workload in its own user namespace that joins the bridge's host-owned
// netns cannot mount sysfs (runc: EPERM), so it gets the host's /sys read-only.
func TestSysfsForUserNamespaceInHostNetns(t *testing.T) {
	sysMount := func(c Config, netns string) specs.Mount {
		s := &containerv1.WorkloadSpec{WorkloadId: "01JSYS", Image: &containerv1.Image{Ref: "nginx"}}
		if netns != "" {
			s.Network = &containerv1.NetworkJoin{NetnsPath: netns}
		}
		for _, m := range buildOCI(t, s, c, ocispec.ImageConfig{Cmd: []string{"nginx"}}).Mounts {
			if m.Destination == "/sys" {
				return m
			}
		}
		t.Fatal("no /sys mount")
		return specs.Mount{}
	}
	c := testConfig(t)
	c.UserNamespaces = true
	if m := sysMount(c, "/run/netns/kild-w1"); m.Type != "bind" || m.Source != "/sys" || !slices.Contains(m.Options, "ro") || !slices.Contains(m.Options, "rbind") {
		t.Errorf("user namespace + host netns: %+v, want a read-only rbind of /sys", m)
	}
	if m := sysMount(c, ""); m.Type != "sysfs" {
		t.Errorf("user namespace, own netns: %+v, want sysfs", m)
	}
	c.UserNamespaces = false
	if m := sysMount(c, "/run/netns/kild-w1"); m.Type != "sysfs" {
		t.Errorf("no user namespace: %+v, want sysfs", m)
	}
}

// What programs are told of their memory changes with what the machine has free, so it is no part of what a
// workload is: one that runs is not replaced for another number. What the image or the service sets wins (D419).
func TestAdviceMakesNoOtherWorkload(t *testing.T) {
	a := &containerv1.WorkloadSpec{WorkloadId: "w", Env: map[string]string{"NODE_OPTIONS": "--mine"}}
	b := proto.CloneOf(a)
	b.EnvDefaults = map[string]string{"GOMEMLIMIT": "1", "NODE_OPTIONS": "--advice", "JAVA_TOOL_OPTIONS": "-advice"}
	if specHash(a) != specHash(b) || len(b.EnvDefaults) != 3 {
		t.Error("another advice makes another workload")
	}
	env := envFor(buildInput{Spec: b, Image: ocispec.ImageConfig{Env: []string{"JAVA_TOOL_OPTIONS=-image"}}})
	for _, want := range []string{"GOMEMLIMIT=1", "NODE_OPTIONS=--mine", "JAVA_TOOL_OPTIONS=-image"} {
		k, _, _ := strings.Cut(want, "=")
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, k+"=") && kv != want }) || !slices.Contains(env, want) {
			t.Errorf("want %s alone in %v", want, env)
		}
	}
}

// A swap limit changes while a workload runs, so it is no part of what it is (D409).
func TestSwapMakesNoOtherWorkload(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	a := &containerv1.WorkloadSpec{WorkloadId: "w", Resources: &containerv1.Resources{MemoryBytes: 1 << 30}}
	b := proto.CloneOf(a)
	b.Resources.MemorySwapBytes = n(5)
	if specHash(a) != specHash(b) || *b.Resources.MemorySwapBytes != 5 || !sameButSwap(a.Resources, b.Resources) {
		t.Error("another swap limit makes another workload")
	}
	b.Resources.MemoryBytes++
	if specHash(a) == specHash(b) || sameButSwap(a.Resources, b.Resources) || sameButSwap(nil, b.Resources) {
		t.Error("another memory limit does not")
	}
	for _, c := range []struct {
		r    *containerv1.Resources
		want int64
	}{{nil, -1}, {&containerv1.Resources{}, -1}, {&containerv1.Resources{MemoryBytes: 1}, 0}, {&containerv1.Resources{MemorySwapBytes: n(7)}, 7}, {&containerv1.Resources{MemoryBytes: 1, MemorySwapBytes: n(-1)}, -1}} {
		if got := swapMax(c.r); got != c.want {
			t.Errorf("%v: %d, want %d", c.r, got, c.want)
		}
	}
}
