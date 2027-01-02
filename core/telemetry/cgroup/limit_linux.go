//go:build linux

package cgroup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Make creates the cgroup at dir (below Root) with its limits, or sets them on
// one that is there. Errors name the limit that did not work.
func Make(dir string, set []Limit) error {
	var st unix.Statfs_t
	if err := unix.Statfs(Root, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		return ErrNotUnified
	}
	dir = abs(dir)
	p := Root
	for _, part := range strings.Split(strings.Trim(strings.TrimPrefix(dir, Root), "/"), "/") {
		for _, ctl := range []string{"cpu", "memory", "pids", "io"} { // one at a time: one this kernel lacks fails alone
			_ = os.WriteFile(filepath.Join(p, "cgroup.subtree_control"), []byte("+"+ctl), 0)
		}
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // as every cgroup
			return fmt.Errorf("make the cgroup: %w", err)
		}
	}
	for _, s := range set {
		if err := os.WriteFile(filepath.Join(dir, s.File), []byte(s.Value), 0); err != nil && s.Must {
			return fmt.Errorf("%s = %s: %w. Is the %s controller on? cat /sys/fs/cgroup/cgroup.controllers must list it",
				s.File, s.Value, err, s.File[:strings.IndexByte(s.File, '.')])
		}
	}
	return nil
}

// Move puts a process, and what it starts from now on, into the cgroup at dir.
func Move(dir string, pid int) error {
	return os.WriteFile(filepath.Join(abs(dir), "cgroup.procs"), []byte(strconv.Itoa(pid)), 0)
}

// CanLimitSwap says whether this kernel holds a cgroup to a swap limit. The root
// has no such file, so any other cgroup with the memory controller tells.
func CanLimitSwap() bool {
	for _, p := range []string{"*", "*/*"} {
		if found, _ := filepath.Glob(filepath.Join(Root, p, "memory.swap.max")); len(found) > 0 {
			return true
		}
	}
	_, err := os.Stat(filepath.Join(Root, "memory.swap.max")) // in a container
	return err == nil
}

// LimitSwap holds the cgroup's memory in swap to n bytes, below 0 to nothing. What is
// there already stays until it is used again.
func LimitSwap(dir string, n int64) error {
	v := "max"
	if n >= 0 {
		v = strconv.FormatInt(n, 10)
	}
	return os.WriteFile(filepath.Join(abs(dir), "memory.swap.max"), []byte(v), 0)
}

// ErrNoReclaim: Reclaim needs a kernel that has the file.
var ErrNoReclaim = errors.New("this kernel cannot be asked to take memory back from one service (memory.reclaim, since Linux 5.19)")

// CanReclaim says whether this kernel has what Reclaim needs. The root has the file too.
func CanReclaim() bool {
	_, err := os.Stat(filepath.Join(Root, "memory.reclaim"))
	return err == nil
}

// Reclaim asks the kernel to take back up to n bytes of the cgroup's memory that
// was not used for longest, to swap where the kernel can be told so, else also by
// dropping cached files, and says how much it took. It may take less, also none.
// It asks piece by piece, because one write takes as long as the disk needs for all
// of it, and stops a tenth before the time of ctx is over, so that the answer still arrives.
// perSecond, if not 0, is about how many bytes it takes in a second: in small pieces with
// pauses, so that others hardly feel it on the disk and it ends soon after ctx does.
func Reclaim(ctx context.Context, dir string, n, perSecond uint64) (uint64, error) {
	piece := uint64(8 << 20)
	if perSecond > 0 {
		piece = 1 << 20
	}
	if end, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-time.Until(end)/10))
		defer cancel()
	}
	file := func(name string) string { return filepath.Join(abs(dir), name) }
	held := func() uint64 { b, _ := os.ReadFile(file("memory.current")); return single(string(b)) }
	fd, err := unix.Open(file("memory.reclaim"), unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(abs(dir)); err != nil {
			return 0, err // the workload is gone
		}
		return 0, ErrNoReclaim
	}
	if err != nil {
		return 0, fmt.Errorf("open memory.reclaim: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	before, asked, took := held(), n, uint64(0)
	for start := time.Now(); n > 0 && ctx.Err() == nil; n -= min(n, piece) {
		if perSecond > 0 {
			ahead := time.Duration(float64(asked-n)/float64(perSecond)*float64(time.Second)) - time.Since(start)
			if t := time.NewTimer(ahead); ahead > 0 { // a slow disk is no reason to hurry afterwards: see start below
				select {
				case <-t.C:
				case <-ctx.Done():
					continue
				}
			} else {
				start = start.Add(-ahead)
			}
		}
		size := strconv.FormatUint(min(n, piece), 10)
		// Never os.WriteFile: to Go, EAGAIN means "not ready", and it waits for ever for a file that never says it is.
		_, err := unix.Write(fd, []byte(size+" swappiness=200")) // cached files count as room already
		if errors.Is(err, unix.EINVAL) {                         // before Linux 6.10
			_, err = unix.Write(fd, []byte(size))
		}
		switch {
		case err == nil:
			took += min(n, piece)
			continue
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENODEV): // it went while it was asked
			return 0, os.ErrNotExist
		case !errors.Is(err, unix.EAGAIN):
			return 0, fmt.Errorf("write to memory.reclaim: %w", err)
		}
		break // EAGAIN: it has no more to give. How much it gave of this piece shows below
	}
	return min(asked, max(took, before-min(before, held()))), nil
}

// BringBack asks the kernel to read what the programs in the cgroup have in swap, about most bytes of it,
// all at once. By themselves they would wait for one piece after another as they use it (F61: 1.5 s instead
// of 10 s for 300 MiB). It is a hint, which a kernel before 5.15 does not take.
func BringBack(ctx context.Context, dir string, most uint64) error {
	read := func(name string) uint64 { b, _ := os.ReadFile(filepath.Join(abs(dir), name)); return single(string(b)) }
	if read("memory.swap.current") == 0 {
		return nil
	}
	held := func() uint64 { return read("memory.current") }
	before := held()
	enough := func() bool { n := held(); return ctx.Err() != nil || n-min(before, n) >= most }
	var last error
	for _, d := range tree(abs(dir)) {
		b, _ := os.ReadFile(filepath.Join(d, "cgroup.procs"))
		for _, pid := range strings.Fields(string(b)) {
			if enough() {
				return last
			}
			if err := BringBackOf(pid, enough); err != nil && !errors.Is(err, unix.ESRCH) && !errors.Is(err, os.ErrNotExist) { // it ended
				last = err
			}
		}
	}
	return last
}

// BringBackOf does it for one program, until enough says so.
func BringBackOf(pid string, enough func() bool) error {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return nil
	}
	fd, err := unix.PidfdOpen(n, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	maps, err := os.ReadFile(filepath.Join("/proc", pid, "maps"))
	if err != nil {
		return err
	}
	const piece = 2 << 20 // the program cannot change its memory while one of these is asked for
	for l := range strings.Lines(string(maps)) {
		w := strings.Fields(l) // "7f0c8000-7f0c9000 rw-p 00000000 00:00 0 [heap]"
		if len(w) < 5 || len(w[1]) < 4 || w[1][1] != 'w' || w[4] != "0" && (len(w) < 6 || !shared(w[5])) {
			continue // a file, or nothing that can have changed
		}
		from, to, _ := strings.Cut(w[0], "-")
		a, aerr := strconv.ParseUint(from, 16, 64)
		z, zerr := strconv.ParseUint(to, 16, 64)
		for ; aerr == nil && zerr == nil && a < z; a += min(z-a, piece) {
			if enough() {
				return nil
			}
			v := unix.RemoteIovec{Base: uintptr(a), Len: int(min(z-a, piece))} //nolint:gosec // at most piece
			if _, _, e := unix.Syscall6(unix.SYS_PROCESS_MADVISE, uintptr(fd), uintptr(unsafe.Pointer(&v)), 1, unix.MADV_WILLNEED, 0, 0); e == unix.EINVAL || e == unix.ENOSYS || e == unix.EPERM {
				return fmt.Errorf("this kernel does not read a program's memory back ahead of time: %w", e)
			} // any other: that part is gone by now
		}
	}
	return nil
}

// shared says whether what is mapped there is memory that programs share, which can be in swap, and no file on a disk.
func shared(name string) bool {
	return slices.ContainsFunc([]string{"/memfd:", "/dev/zero", "/dev/shm/", "/SYSV"}, func(p string) bool { return strings.HasPrefix(name, p) })
}

// End kills everything in the cgroup and below it and removes them. Nothing
// there is not an error.
func End(dir string, limit time.Duration) error {
	dir = abs(dir)
	deadline := time.Now().Add(limit)
	for {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		all := tree(dir)
		if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0); err != nil { // before Linux 5.14
			for _, d := range all {
				KillEach(d)
			}
		}
		var err error
		for _, d := range slices.Backward(all) { // the deepest first
			err = os.Remove(d)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the processes in it did not end within %s (%s: %w). One that waits for a disk cannot be killed: look at `dmesg` and at the disk", limit, dir, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tree is dir and every cgroup below it, parents first.
func tree(dir string) (out []string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			out = append(out, p)
		}
		return nil // one that is gone already is fine
	})
	return out
}

// KillEach kills the members one by one. A pidfd names one process for good;
// whether it still is a member is asked again after it was opened, so a number
// that went to another process in between is left alone.
func KillEach(dir string) {
	members := func() []string {
		b, _ := os.ReadFile(filepath.Join(abs(dir), "cgroup.procs"))
		return strings.Fields(string(b))
	}
	for _, l := range members() {
		pid, err := strconv.Atoi(l)
		if err != nil || pid <= 0 {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		if slices.Contains(members(), l) {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
		}
		_ = unix.Close(fd)
	}
}
