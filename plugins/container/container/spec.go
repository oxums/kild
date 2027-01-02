package container

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/lu2000luk/kild/core/gpu"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// bindMount is a host path c/container resolved itself (a volume, a file
// mount, resolv.conf). The spec never carries host paths.
type bindMount struct {
	Source   string
	Dest     string
	ReadOnly bool
}

// idRange is a workload's user namespace mapping: container IDs 0–65535 map
// to host IDs Base–Base+65535.
type idRange struct{ Base uint32 }

const idRangeSize = 65536

// buildInput is everything buildSpec needs; it does no I/O.
type buildInput struct {
	Spec        *containerv1.WorkloadSpec
	Handle      string
	Image       ocispec.ImageConfig
	Cfg         Config
	Binds       []bindMount
	IDs         *idRange // nil: no user namespace
	CgroupsPath string
	GPU         *gpu.Edits // nil: no GPU
}

// specOpts turns a workload spec into OCI spec options. It is the allowlist:
// only the options below exist, so privileged mode, host namespaces, added
// capabilities and host paths cannot be produced from any input, and devices
// only by core/gpu.
func specOpts(in buildInput) []oci.SpecOpts {
	s, c := in.Spec, in.Cfg
	opts := []oci.SpecOpts{
		withProcess(in),
		oci.WithHostname(hostname(in)),
		oci.WithCapabilities(capsFor(c.Capabilities)),
		withNoAmbient,
		oci.WithNoNewPrivileges,
		seccomp.WithDefaultProfile(),
		oci.WithLinuxNamespace(specs.LinuxNamespace{Type: specs.CgroupNamespace}),
		oci.WithCgroup(in.CgroupsPath),
		withRlimitNoFile(c.NoFile),
		withShmSize(max(1, c.ShmSizeMiB)),
		withResources(s.GetResources(), c.DefaultPids),
		withBinds(in.Binds),
		withOldVersion,
	}
	if p := s.GetNetwork().GetNetnsPath(); p != "" {
		opts = append(opts, oci.WithLinuxNamespace(specs.LinuxNamespace{Type: specs.NetworkNamespace, Path: p}))
	}
	if in.IDs != nil {
		m := []specs.LinuxIDMapping{{ContainerID: 0, HostID: in.IDs.Base, Size: idRangeSize}}
		opts = append(opts, oci.WithUserNamespace(m, m))
		if s.GetNetwork().GetNetnsPath() != "" {
			opts = append(opts, withHostSysfs)
		}
	}
	if c.ApparmorProfile != "" {
		opts = append(opts, oci.WithApparmorProfile(c.ApparmorProfile))
	}
	if in.GPU != nil {
		opts = append(opts, withGPU(in.GPU))
	}
	return opts
}

func hostname(in buildInput) string {
	if h := in.Spec.GetNetwork().GetHostname(); h != "" {
		return h
	}
	return in.Handle
}

// capsFor keeps only allowed capabilities, whatever the config says.
func capsFor(want []string) []string {
	var out []string
	for _, c := range want {
		for _, a := range allowedCaps {
			if strings.EqualFold(c, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// withHostSysfs swaps the sysfs mount for a read-only bind of the host's /sys.
// Mounting sysfs needs CAP_SYS_ADMIN over the network namespace, and the one
// the network component made belongs to the host, not to the workload's user
// namespace: runc fails with EPERM ("error mounting "sysfs" to rootfs at
// "/sys""), crun falls back to this same bind, and so does runc's own test for
// this setup (tests/integration/userns.bats). Host file permissions still apply:
// the workload's root is an unprivileged host user.
func withHostSysfs(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
	for i, m := range s.Mounts {
		if m.Type == "sysfs" {
			s.Mounts[i] = specs.Mount{Destination: m.Destination, Type: "bind", Source: "/sys", Options: []string{"rbind", "ro", "nosuid", "nodev", "noexec"}}
		}
	}
	return nil
}

// withOldVersion writes the oldest version the spec needs. containerd writes its
// library's own (1.3.0), and crun before 1.14.3 (Ubuntu 24.04 has 1.14.1, Debian
// 12 has 1.8.1) refuses anything but 1.0 with "unknown version specified". No
// runtime turns a feature on or off by this number.
func withOldVersion(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
	s.Version = "1.0.2"
	return nil
}

func withNoAmbient(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
	if s.Process != nil && s.Process.Capabilities != nil {
		s.Process.Capabilities.Ambient = nil
		s.Process.Capabilities.Inheritable = nil
	}
	return nil
}

// withShmSize sizes /dev/shm (containerd's own option compares paths with
// filepath, which breaks spec generation in tests on Windows).
func withShmSize(mib uint32) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
		for i, m := range s.Mounts {
			if path.Clean(m.Destination) == "/dev/shm" && m.Type == "tmpfs" {
				var o []string
				for _, x := range m.Options {
					if !strings.HasPrefix(x, "size=") {
						o = append(o, x)
					}
				}
				s.Mounts[i].Options = append(o, fmt.Sprintf("size=%dm", mib))
			}
		}
		return nil
	}
}

func withRlimitNoFile(n uint64) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
		if n == 0 {
			return nil
		}
		var kept []specs.POSIXRlimit
		for _, r := range s.Process.Rlimits {
			if r.Type != "RLIMIT_NOFILE" {
				kept = append(kept, r)
			}
		}
		s.Process.Rlimits = append(kept, specs.POSIXRlimit{Type: "RLIMIT_NOFILE", Hard: n, Soft: n})
		return nil
	}
}

// withProcess sets args, env, cwd, user and tty from the image and the spec,
// with Docker's semantics: a spec entrypoint replaces the image's entrypoint
// and command; a spec command replaces only the command.
func withProcess(in buildInput) oci.SpecOpts {
	return func(ctx context.Context, cl oci.Client, ctr *containers.Container, s *specs.Spec) error {
		p, img := in.Spec.GetProcess(), in.Image
		var args []string
		switch {
		case len(p.GetEntrypoint()) > 0:
			args = append(append(args, p.GetEntrypoint()...), p.GetCommand()...)
		case len(p.GetCommand()) > 0:
			args = append(append(args, img.Entrypoint...), p.GetCommand()...)
		default:
			args = append(append(args, img.Entrypoint...), img.Cmd...)
		}
		if len(args) == 0 {
			return fmt.Errorf("the image has no entrypoint or command and the spec gives none: set a start command")
		}
		s.Process.Args = args
		s.Process.Terminal = p.GetTty()
		s.Process.Cwd = "/"
		if img.WorkingDir != "" {
			s.Process.Cwd = img.WorkingDir
		}
		if p.GetWorkdir() != "" {
			s.Process.Cwd = p.GetWorkdir()
		}
		if err := oci.WithEnv(envFor(in))(ctx, cl, ctr, s); err != nil {
			return err
		}
		user := img.User
		if p.GetUser() != "" {
			user = p.GetUser()
		}
		if user == "" {
			user = "0:0"
		}
		if uid, gid, ok := numericUser(user); ok {
			s.Process.User.UID, s.Process.User.GID = uid, gid
			return nil
		}
		return oci.WithUser(user)(ctx, cl, ctr, s) // a name: resolved from the image's /etc/passwd
	}
}

// numericUser parses "uid" or "uid:gid".
func numericUser(u string) (uint32, uint32, bool) {
	a, b, hasGID := strings.Cut(u, ":")
	uid, err := strconv.ParseUint(a, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	gid := uid
	if hasGID {
		if gid, err = strconv.ParseUint(b, 10, 32); err != nil {
			return 0, 0, false
		}
	}
	return uint32(uid), uint32(gid), true
}

// envFor is the image env, then the advice for the program where neither the
// image nor the spec says it (D419), then the spec env, then the volume variables
// (docs/11) unless the spec set them, without what asks NVIDIA's toolkit for
// GPUs.
func envFor(in buildInput) []string {
	env := append([]string{}, in.Image.Env...)
	for _, k := range sortedKeys(in.Spec.EnvDefaults) {
		_, set := in.Spec.Env[k]
		if !set && !slices.ContainsFunc(in.Image.Env, func(kv string) bool { return strings.HasPrefix(kv, k+"=") }) {
			env = append(env, k+"="+in.Spec.EnvDefaults[k])
		}
	}
	keys := make([]string, 0, len(in.Spec.Env))
	for k := range in.Spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+in.Spec.Env[k])
	}
	vol := volumeEnv(in.Spec)
	vkeys := make([]string, 0, len(vol))
	for k := range vol {
		vkeys = append(vkeys, k)
	}
	sort.Strings(vkeys)
	for _, k := range vkeys {
		if _, set := in.Spec.Env[k]; !set {
			env = append(env, k+"="+vol[k])
		}
	}
	return gpu.CleanEnv(env)
}

// volumeEnv is KILD_VOLUME_NAME / KILD_VOLUME_MOUNT_PATH for the first volume,
// their RAILWAY_ aliases, and KILD_VOLUMES listing every volume as JSON.
func volumeEnv(s *containerv1.WorkloadSpec) map[string]string {
	if len(s.Mounts) == 0 {
		return nil
	}
	name := func(m *containerv1.Mount) string {
		if m.Name != "" {
			return m.Name
		}
		return m.VolumeId
	}
	var list []string
	for _, m := range s.Mounts {
		list = append(list, fmt.Sprintf(`{"name":%q,"mountPath":%q}`, name(m), path.Clean(m.Path)))
	}
	first := s.Mounts[0]
	return map[string]string{
		"KILD_VOLUME_NAME": name(first), "KILD_VOLUME_MOUNT_PATH": path.Clean(first.Path),
		"RAILWAY_VOLUME_NAME": name(first), "RAILWAY_VOLUME_MOUNT_PATH": path.Clean(first.Path),
		"KILD_VOLUMES": "[" + strings.Join(list, ",") + "]",
	}
}

func withResources(r *containerv1.Resources, defaultPids uint32) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
		if s.Linux.Resources == nil {
			s.Linux.Resources = &specs.LinuxResources{}
		}
		lr := s.Linux.Resources
		if m := int64(r.GetMemoryBytes()); m > 0 { //nolint:gosec // bounded by validation
			lr.Memory = &specs.LinuxMemory{Limit: &m, Swap: &m} // swap = limit: no swap use
		}
		if c := r.GetCpuMillis(); c > 0 {
			period := uint64(100000)
			quota := int64(c) * 100 // millicores × period/1000
			lr.CPU = &specs.LinuxCPU{Period: &period, Quota: &quota}
		}
		pids := int64(r.GetPids())
		if pids == 0 {
			pids = int64(defaultPids)
		}
		if pids > 0 {
			lr.Pids = &specs.LinuxPids{Limit: &pids}
		}
		if w := r.GetIoWeight(); w > 0 {
			weight := uint16(min(max(w, 10), 1000))
			lr.BlockIO = &specs.LinuxBlockIO{Weight: &weight}
		}
		applyMemoryPolicy(r, s) // P2b: soft limit, oom group, protection, kill priority (memory.go)
		return nil
	}
}

func withBinds(binds []bindMount) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *specs.Spec) error {
		for _, b := range binds {
			o := []string{"rbind", "rprivate", "nosuid", "nodev"}
			if b.ReadOnly {
				o = append(o, "ro")
			}
			s.Mounts = append(s.Mounts, specs.Mount{Destination: b.Dest, Type: "bind", Source: b.Source, Options: o})
		}
		return nil
	}
}
