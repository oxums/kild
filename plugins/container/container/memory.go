package container

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Memory policy (P2b): a soft limit (memory.high) under the kill line
// (memory.max), memory.oom.group, memory.low protection and oom_score_adj,
// written through the OCI spec's cgroup v2 "unified" map, which crun applies
// as is (kernel Documentation/admin-guide/cgroup-v2.rst, "Memory Interface
// Files"; runtime-spec config-linux.md "Unified"). cgroup v1 has no
// memory.high, so there the capability is off and the core sends none.

// softLimitSupport reports whether this host can hold a soft memory limit, and why not.
func softLimitSupport() (bool, string) {
	if runtime.GOOS != "linux" {
		return false, "c/container runs workloads on Linux only"
	}
	b, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		return false, "this host uses cgroup v1, which has no memory.high; boot with systemd.unified_cgroup_hierarchy=1 (in WSL: kernelCommandLine = cgroup_no_v1=all in .wslconfig) to use a soft memory limit"
	}
	if !strings.Contains(" "+strings.TrimSpace(string(b))+" ", " memory ") {
		return false, "the memory cgroup controller is not enabled at /sys/fs/cgroup; enable it (cgroup.subtree_control) to use a soft memory limit"
	}
	return true, ""
}

// swapSupport says whether this host holds a workload to a swap limit (D409). It is
// written to the cgroup itself and not through the runtime: that way it is the same
// for crun, gVisor and a VM's monitor, and can change while they run.
func swapSupport() *containerv1.SwapLimit {
	l := &containerv1.SwapLimit{Ready: cgroup.CanLimitSwap(), Live: true}
	if _, why := softLimitSupport(); !l.Ready {
		l.Reason = cmp.Or(why, "this kernel does not count swap for each service. Boot it with swapaccount=1")
	}
	return l
}

// ownSwap says whether a workload has a swap limit of its own.
func ownSwap(r *containerv1.Resources) bool { return r != nil && r.MemorySwapBytes != nil }

// swapMax is how much of a workload's memory may be in swap, below 0 any amount.
func swapMax(r *containerv1.Resources) int64 {
	if !ownSwap(r) && r.GetMemoryBytes() == 0 {
		return -1
	}
	return r.GetMemorySwapBytes()
}

// sameButSwap compares resources without the swap limit, which can change while a workload runs.
func sameButSwap(a, b *containerv1.Resources) bool {
	if a == nil || b == nil {
		return a == b
	}
	a = proto.CloneOf(a)
	a.MemorySwapBytes = b.MemorySwapBytes
	return proto.Equal(a, b)
}

// limitSwap holds a running workload to its swap limit.
func limitSwap(ctx context.Context, ctr containerd.Container, r *containerv1.Resources) error {
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return err
	}
	if spec.Linux == nil || strings.Trim(spec.Linux.CgroupsPath, "/") == "" { // never the machine's own
		return errors.New("it names no cgroup")
	}
	return cgroup.LimitSwap(spec.Linux.CgroupsPath, swapMax(r))
}

// giveSwap gives a workload that just started its swap limit, if it has one of its own.
func (b *backend) giveSwap(ctx context.Context, ctr containerd.Container, r *containerv1.Resources) {
	if !ownSwap(r) {
		return
	}
	if err := limitSwap(ctx, ctr, r); err != nil && !errors.Is(err, os.ErrNotExist) { // it ended already
		b.sysLog(ctr.ID(), fmt.Sprintf("its swap limit could not be set, so it is as without one: %v", err))
	}
}

// applyMemoryPolicy adds the P2b memory settings to a spec's resources
// (memory_bytes is already the hard limit, memory.max).
func applyMemoryPolicy(r *containerv1.Resources, s *specs.Spec) {
	lr := s.Linux.Resources
	set := func(k, v string) {
		if lr.Unified == nil {
			lr.Unified = map[string]string{}
		}
		lr.Unified[k] = v
	}
	if h := r.GetMemoryHighBytes(); h > 0 {
		set("memory.high", strconv.FormatUint(h, 10))
	}
	if r.GetMemoryOomGroup() {
		set("memory.oom.group", "1")
	}
	if l := r.GetMemoryLowBytes(); l > 0 {
		set("memory.low", strconv.FormatUint(l, 10))
	}
	if a := r.GetOomScoreAdj(); a != 0 && s.Process != nil {
		adj := int(max(-1000, min(1000, a)))
		s.Process.OOMScoreAdj = &adj
	}
}

// validateMemory checks the P2b memory fields.
func validateMemory(r *containerv1.Resources, bad func(p, code, msg string)) {
	if h := r.GetMemoryHighBytes(); h > 0 {
		if ok, why := softLimitSupport(); !ok {
			bad("/resources/memoryHighBytes", "unsupported", why)
		}
		if m := r.GetMemoryBytes(); m != 0 && h >= m {
			bad("/resources/memoryHighBytes", "range", fmt.Sprintf("the soft limit (%d bytes) must be below the kill line memoryBytes (%d)", h, m))
		}
		if h < 6<<20 {
			bad("/resources/memoryHighBytes", "range", "the smallest soft memory limit is 6 MiB")
		}
	}
	if a := r.GetOomScoreAdj(); a < -1000 || a > 1000 {
		bad("/resources/oomScoreAdj", "range", "oom_score_adj is -1000..1000")
	}
}

// rewriteFiles writes new content into a workload's mounted files in place
// (same inode), so the bind mounts show it at once: a file replaced by
// rename would leave the mount on the old one (docs/17 "Live reload hazard").
func (b *backend) rewriteFiles(ctx context.Context, ctr containerd.Container, handle string, files []*containerv1.FileMount) error {
	info, err := ctr.Info(ctx)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	spec := specOf(info)
	idx := map[string]int{}
	for i, f := range spec.Files {
		idx[path.Clean(f.Path)] = i
	}
	fdir := filepath.Join(b.env.StateDir, "files", handle)
	for _, f := range files {
		i, ok := idx[path.Clean(f.Path)]
		if !ok {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s is not mounted in workload %s; adding or moving a file mount needs a redeploy", f.Path, handle))
		}
		if max := b.cfg.Get().MaxFileKiB << 10; max > 0 && len(f.Content) > max {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s is %d bytes; this backend takes files up to %d KiB (maxFileKiB)", f.Path, len(f.Content), max>>10))
		}
		if b.fl.VM != nil {
			err = b.fl.VM.Reload(ctx, handle, path.Clean(f.Path), f.Content)
		} else {
			err = writeInPlace(filepath.Join(fdir, "f"+strconv.Itoa(i)), f.Content)
		}
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("rewrite %s: %w", f.Path, err))
		}
		spec.Files[i].Content = f.Content
	}
	unlock := b.pauseLock(handle) // as in Update
	err = ctr.Update(ctx, func(_ context.Context, _ *containerd.Client, c *containers.Container) error {
		return setSpecExtension(c, proto.Clone(spec).(*containerv1.WorkloadSpec))
	})
	unlock()
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	return nil
}

// writeInPlace truncates and rewrites a file, keeping its inode, owner and mode.
func writeInPlace(p string, content []byte) error {
	st, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the rendered file is gone from %s (the workload's files were cleaned up); redeploy", p)
		}
		return err
	}
	mode := st.Mode().Perm()
	if mode&0o200 == 0 {
		if err := os.Chmod(p, mode|0o200); err != nil {
			return err
		}
		defer func() { _ = os.Chmod(p, mode) }()
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
