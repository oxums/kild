//go:build linux

package container

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/runtime/v2/logging"
	"github.com/opencontainers/image-spec/identity"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

func hostSupported() error {
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return errors.New("c/container needs cgroup v2 (the unified hierarchy at /sys/fs/cgroup), and this host has cgroup v1 or none. " +
			"Boot with systemd.unified_cgroup_hierarchy=1 (Ubuntu 21.10+, Debian 11+ do by default); in WSL2 add kernelCommandLine = cgroup_no_v1=all to .wslconfig")
	}
	return nil
}

type facts struct {
	kernel string
	memory uint64
}

func hostFacts() facts {
	var f facts
	var u unix.Utsname
	if unix.Uname(&u) == nil {
		f.kernel = unix.ByteSliceToString(u.Release[:])
	}
	if file, err := os.Open("/proc/meminfo"); err == nil {
		defer func() { _ = file.Close() }()
		sc := bufio.NewScanner(file)
		for sc.Scan() {
			if rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:"); ok {
				kb, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
				f.memory = kb * 1024
			}
		}
	}
	return f
}

func chown(path string, uid, gid uint32) error { return os.Lchown(path, int(uid), int(gid)) }

// lchownAt changes an owner inside r without following a final link. A var
// so tests can watch it.
var lchownAt = func(r *os.Root, name string, uid, gid uint32) error { return r.Lchown(name, int(uid), int(gid)) }

func ownerOf(fi fs.FileInfo) (uid, gid uint32) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Uid, st.Gid
	}
	return 0, 0
}

// withImageRoot mounts a read-only view of the image's unpacked layers (its
// files with their own owners, before any user namespace remap) and calls fn
// with the mount point. The view lives under a lease, so it is cleaned up even
// if this process dies inside fn.
func withImageRoot(ctx context.Context, cl *containerd.Client, snapshotter string, img containerd.Image, fn func(string) error) error {
	ctx, done, err := cl.WithLease(ctx)
	if err != nil {
		return fmt.Errorf("take a containerd lease: %w", err)
	}
	defer func() { _ = done(context.WithoutCancel(ctx)) }()
	diffs, err := img.RootFS(ctx)
	if err != nil {
		return fmt.Errorf("read the image's layers: %w", err)
	}
	sn := cl.SnapshotService(snapshotter)
	key := fmt.Sprintf("kild-volinit-%d", time.Now().UnixNano())
	mounts, err := sn.View(ctx, key, identity.ChainID(diffs).String())
	if err != nil {
		return fmt.Errorf("open a read-only view of the image: %w", err)
	}
	defer func() { _ = sn.Remove(context.WithoutCancel(ctx), key) }()
	return mount.WithReadonlyTempMount(ctx, mounts, fn)
}

// shiftOwnership moves a volume's files into the user namespace range at base
// (see shiftID). It only walks when the top directory is not already owned by
// that range, so a volume staying with its resource is never rewalked. The top
// directory goes last: a walk that was interrupted is done again.
func shiftOwnership(dir string, base, idBase uint32) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Uid >= base && sys.Uid < base+idRangeSize {
		return nil
	}
	shift := func(p string) error {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		sys, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		uid, su := shiftID(sys.Uid, base, idBase)
		gid, sg := shiftID(sys.Gid, base, idBase)
		if !su && !sg {
			return nil
		}
		if err := os.Lchown(p, int(uid), int(gid)); err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink == 0 && info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			return os.Chmod(p, info.Mode()) // chown clears setuid/setgid bits
		}
		return nil
	}
	err = filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		return shift(p)
	})
	if err != nil {
		return err
	}
	return shift(dir)
}

// dialInNetns connects to addr from inside the network namespace of pid, so
// a health probe reaches 127.0.0.1 of the workload. The socket stays in that
// namespace after the thread switches back.
func dialInNetns(ctx context.Context, pid int, addr string) (net.Conn, error) {
	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread exits with the goroutine if restoring fails
		orig, err := os.Open("/proc/self/task/" + strconv.Itoa(unix.Gettid()) + "/ns/net")
		if err != nil {
			ch <- result{nil, err}
			return
		}
		defer func() { _ = orig.Close() }()
		target, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
		if err != nil {
			ch <- result{nil, err}
			return
		}
		defer func() { _ = target.Close() }()
		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- result{nil, fmt.Errorf("enter the workload's network namespace: %w", err)}
			return
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if unix.Setns(int(orig.Fd()), unix.CLONE_NEWNET) == nil {
			runtime.UnlockOSThread()
		}
		ch <- result{c, err}
	}()
	r := <-ch
	return r.c, r.err
}

// RunLogDriver runs this process as a containerd shim logging driver writing
// to dir. It never returns. Call it when os.Args[1] == LogDriverArg.
func RunLogDriver(dir string) {
	logging.Run(func(ctx context.Context, cfg *logging.Config, ready func() error) error {
		return driverMain(ctx, dir, cfg.Stdout, cfg.Stderr, ready)
	})
}

// remappedSnapshot makes the root filesystem owned by the workload's ID range
// (containerd chowns a copy, or uses idmapped mounts where the kernel can).
// remappedSnapshot gives a workload a rootfs owned by its ID range: idmapped
// mounts when the snapshotter supports them (instant; overlayfs on kernel
// 5.19+), else a chowned copy of the image, made once per image and range
// (slow for large images). fast says which.
func remappedSnapshot(ctx context.Context, cl *containerd.Client, snapshotter, id string, img containerd.Image, base uint32) (opt containerd.NewContainerOpts, fast bool) {
	if caps, err := cl.GetSnapshotterCapabilities(ctx, snapshotter); err == nil && slices.Contains(caps, "remap-ids") {
		return containerd.WithNewSnapshot(id, img, containerd.WithRemapperLabels(0, base, 0, base, idRangeSize)), true
	}
	m := []specs.LinuxIDMapping{{ContainerID: 0, HostID: base, Size: idRangeSize}}
	return containerd.WithUserNSRemappedSnapshot(id, img, m, m), false
}
