package swapfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/emulation"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
)

// Here is this machine.
func Here() Machine {
	return Machine{Blocked: blocked, Free: free, Make: makeFile,
		Areas: func() []hostmem.SwapArea { return hostmem.ReadSwap(os.DirFS("/")).Areas },
		Available: func() uint64 {
			h, _ := hostmem.Read("/proc") // one that cannot be read has no room, and the file stays
			return h.Room(0)
		},
		On: func(ctx context.Context, path string) error {
			path = real(path)
			if err := onlyRoots(path); err != nil {
				return err
			}
			return run(ctx, "swapon", path)
		},
		Off:      func(ctx context.Context, path string) error { return run(ctx, "swapoff", path) },
		Emptying: emptying, Ahead: ahead, Back: back,
	}
}

// onlyRoots is why somebody else than root could put another file at path, which is a real one, or read
// this one: what is in it is the memory of every program. nil when only root can. What is not there yet is fine.
func onlyRoots(path string) *Problem {
	for p := path; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // the folder around it is there, / at the latest
		}
		if err != nil {
			return problem(Folder, "%w", err)
		}
		mode, st := fi.Mode(), fi.Sys().(*syscall.Stat_t) //nolint:forcetypeassert // on Linux it is one
		open, right := mode.Perm()&0o002 != 0 || mode.Perm()&0o020 != 0 && st.Gid != 0, "go-w"
		if p == path && !mode.IsDir() {
			open, right = !mode.IsRegular() || mode.Perm()&0o077 != 0, "600"
		} else if mode&fs.ModeSticky != 0 { // nobody can rename what is root's in there
			open = false
		}
		if st.Uid != 0 || open {
			return problem(Folder, "%s is open to others than root, so somebody could put another file there and read the memory of every program. If nobody else uses it, give it to root: sudo chown root:root '%[1]s' && sudo chmod %[2]s '%[1]s'", p, right)
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// each calls do for every program of this machine, until it says false.
func each(do func(pid string) bool) {
	all, _ := os.ReadDir("/proc")
	for _, d := range all {
		if pid := d.Name(); pid[0] >= '1' && pid[0] <= '9' && !do(pid) {
			return
		}
	}
}

func emptying() (is bool) {
	each(func(pid string) bool {
		stat, _ := os.ReadFile("/proc/" + pid + "/stat")
		_, state, ok := bytes.Cut(stat, []byte(" (swapoff) "))
		if !ok || len(state) == 0 || state[0] == 'Z' { // that one is done, and nobody asked how it went
			return true
		}
		its, _ := os.Readlink("/proc/" + pid + "/ns/pid")
		ours, _ := os.Readlink("/proc/self/ns/pid")
		is = its == ours // a program in a container can have any name
		return !is
	})
	return is
}

func back() uint64 {
	raw, _ := os.ReadFile("/proc/meminfo")
	_, l, _ := bytes.Cut(raw, []byte("SwapCached:"))
	var kib uint64
	_, _ = fmt.Sscan(string(l[:min(len(l), 32)]), &kib)
	return kib << 10
}

// ahead is a hint: what it does not read, swapoff does. What it has read and nobody used can go again without being written.
func ahead(stop func() bool) {
	var last time.Time
	done := false
	enough := func() bool { // asked for every 2 MiB that a program may have, which can be a million times
		if !done && time.Since(last) >= 10*time.Millisecond { // some 30 MiB from a fast disk
			done = stop()
			last = time.Now()
		}
		return done
	}
	each(func(pid string) bool {
		status, _ := os.ReadFile("/proc/" + pid + "/status")
		if _, swap, ok := bytes.Cut(status, []byte("VmSwap:")); ok && !bytes.HasPrefix(bytes.TrimSpace(swap), []byte("0 kB")) {
			_ = cgroup.BringBackOf(pid, enough) // it ended, or this kernel cannot
		}
		return !enough()
	})
}

// filesystems are those that a swap file can be on. On tmpfs it would take the memory it is for,
// overlayfs refuses it, and on ZFS the machine can lock up.
var filesystems = []string{"ext4", "xfs", "btrfs"}

func blocked(dir string) *Problem {
	root := os.DirFS("/")
	switch {
	case hostmem.ReadSwap(root).Container == "wsl":
		return &Problem{Code: WSL}
	case emulation.InContainer():
		return &Problem{Code: Container}
	case os.Geteuid() != 0:
		return &Problem{Code: NotRoot}
	}
	if !filepath.IsAbs(dir) {
		return problem(Folder, "agent.swap.dir is %s, which does not say where that is. Write the whole path, from / on", filepath.Dir(dir))
	}
	if p := onlyRoots(real(dir)); p != nil {
		return p
	}
	if kind, _ := hostmem.On(root, real(dir)); !slices.Contains(filesystems, kind) {
		return problem(Filesystem, "%s is on %s", dir, kind)
	}
	for _, p := range []string{"mkswap", "swapon", "swapoff"} {
		if program(p) == "" {
			return problem(Program, "%s is not installed", p)
		}
	}
	return nil
}

// real is dir without symbolic links, as far as it exists.
func real(dir string) string {
	if p, err := filepath.EvalSymlinks(dir); err == nil {
		return p
	}
	if up := filepath.Dir(dir); up != dir {
		return filepath.Join(real(up), filepath.Base(dir))
	}
	return dir
}

func free(dir string) uint64 {
	var s unix.Statfs_t
	for unix.Statfs(dir, &s) != nil {
		up := filepath.Dir(dir)
		if up == dir {
			return 0
		}
		dir = up
	}
	return s.Bavail * uint64(s.Bsize) //nolint:gosec // a block's size
}

// nocow is FS_NOCOW_FL: the file is changed in place, which Btrfs asks of a swap file. Only an empty one can get it.
const nocow = 0x00800000

// makeFile makes a swap file that is not on yet. All of it is reserved, since swapon refuses one with holes.
func makeFile(ctx context.Context, path string, size uint64) error {
	dir := filepath.Dir(path)
	kind, _ := hostmem.On(os.DirFS("/"), real(dir))
	if err := folder(ctx, dir, kind == "btrfs"); err != nil {
		return err
	}
	if err := onlyRoots(real(dir)); err != nil { // only now: where everybody may make one, somebody can have been first
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { // of a try that did not finish
		return problem(Refused, "%w", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return problem(Refused, "%w", err)
	}
	defer func() { _ = f.Close() }()
	if kind == "btrfs" {
		if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, nocow); err != nil { //nolint:gosec // a small number
			return problem(Refused, "turn off copy on write for %s: %w", path, err)
		}
	}
	for err = unix.EINTR; errors.Is(err, unix.EINTR); {
		err = unix.Fallocate(int(f.Fd()), 0, 0, int64(size)) //nolint:gosec // a small number, and a size that fits the disk
	}
	switch {
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT), errors.Is(err, unix.EFBIG):
		return problem(Room, "reserve %s for %s: %w", hostmem.Size(size), path, err)
	case err != nil:
		return problem(Refused, "reserve %s for %s: %w", hostmem.Size(size), path, err)
	}
	if err := run(ctx, "mkswap", path); err != nil {
		return err
	}
	if err := f.Sync(); err != nil { // before it gets its name
		return problem(Refused, "write %s: %w", path, err)
	}
	return nil
}

// folder makes the file's folder, which only root can look into. On Btrfs it is a subvolume, since one
// with a swap file in use cannot be snapshotted, and the one around it should be (btrfs(5), on swap files).
func folder(ctx context.Context, dir string, btrfs bool) error {
	_, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if !btrfs || program("btrfs") == "" || run(ctx, "btrfs", "subvolume", "create", dir) != nil {
			err = os.Mkdir(dir, 0o700)
		} else {
			err = os.Chmod(dir, 0o700)
		}
	}
	if err != nil {
		return problem(Refused, "the folder for the swap file: %w", err)
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return problem(Refused, "%s is not a folder. Move it away", dir)
	}
	return nil
}

// program is where one of the system's own programs is, whatever this process' PATH says.
func program(name string) string {
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin", "/run/current-system/sw/bin"} {
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p
		}
	}
	return ""
}

// run runs one of them. It ends with this process and with ctx, and everything else on the machine goes first.
func run(ctx context.Context, name string, args ...string) error {
	path := program(name)
	if path == "" {
		return problem(Program, "%s is not installed", name)
	}
	runtime.LockOSThread() // a program that dies with its parent dies with the parent's thread
	defer runtime.UnlockOSThread()
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // one of the names above, and Kild's own file
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return problem(Refused, "%w", err)
	}
	_ = syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, 19)                              // best effort, as the next one
	_ = os.WriteFile("/proc/"+strconv.Itoa(cmd.Process.Pid)+"/oom_score_adj", []byte("1000"), 0) // the agent, which is spared, started it
	err := cmd.Wait()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	said := strings.Join(strings.Fields(out.String()), " ")
	code := Refused
	if strings.Contains(said, "Cannot allocate memory") {
		code = Memory
	}
	return &Problem{code, fmt.Errorf("%s: %w: %s", name, err, said[:min(len(said), 400)])}
}
