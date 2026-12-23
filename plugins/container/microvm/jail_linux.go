//go:build linux

package microvm

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// The jail, step by step (Firecracker's docs/jailer.md and prod-host-setup.md):
//
//  1. This process has a mount namespace of its own. In it, a small filesystem
//     in memory is the jail's root. Nothing of it is ever visible on the host,
//     and all of it is gone with the last process in it, however that ends.
//  2. The files the VM needs are bind mounts there, read-only except its own
//     disks. No copies and no hard links.
//  3. The jailer takes over: it changes root to the jail, becomes the VM's own
//     user without any capability and starts Firecracker, which puts a filter
//     on its own system calls before it runs a guest.
//
// Firecracker itself is never started as root and never without the jailer.

// jail is where the jail is mounted, in the jail's own mount namespace.
func (d runDir) jail() string { return filepath.Join(string(d), "jail") }

func (v *vmFile) jailRoot(dir runDir) string {
	return filepath.Join(dir.jail(), filepath.Base(v.Firecracker), jailID(v.Handle), "root")
}

// jail never returns when it works: this process becomes the jailer and then Firecracker.
func jail(dir runDir) error {
	var st stateFile
	var v vmFile
	if err := readJSON(dir.state(), &st); err != nil {
		return err
	}
	if err := readJSON(st.Config, &v); err != nil {
		return err
	}
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(v.OOMScore)), 0); err != nil {
		return fmt.Errorf("set the VM's priority for when memory runs out: %w", err)
	}
	// Go made this namespace private when it made it (Unshareflags); a second time costs nothing and proves it is one.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make the jail's mounts private: %w", err)
	}
	if err := unix.Mount("tmpfs", dir.jail(), "tmpfs", unix.MS_NOSUID, fmt.Sprintf("mode=0755,size=%dm", v.JailMiB)); err != nil {
		return fmt.Errorf("make the jail: %w", err)
	}
	root := v.jailRoot(dir)
	if err := os.MkdirAll(filepath.Join(root, jailRun), 0o755); err != nil { //nolint:gosec // in the jail, which only it sees
		return fmt.Errorf("make the jail: %w", err)
	}
	type file struct {
		path, in string
		uid      int
		readOnly bool
	}
	files := []file{{v.Root, jailRoot, shared, true}, {v.Disk, jailDisk, int(v.UID), false}}
	if l := v.Load; l == nil {
		files = append(files, file{v.Kernel, jailKernel, shared, true}, file{v.Initrd, jailInitrd, shared, true})
	} else { // the kernel is in the memory, which is mapped privately: what this VM changes, no other one sees
		files = append(files, file{l.Memory, jailMemory, shared, true}, file{l.State, jailState, shared, true})
	}
	for i, d := range v.Volumes {
		files = append(files, file{d.Path, jailVolume(i), int(v.UID), d.ReadOnly})
	}
	for _, f := range files {
		if err := bindFile(f.path, filepath.Join(root, f.in), f.uid, f.readOnly); err != nil {
			return fmt.Errorf("give the VM %s: %w", f.path, err)
		}
	}
	if err := unix.Mount(dir.shared(), filepath.Join(root, jailRun), "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("give the VM a place for its sockets: %w", err)
	}
	if v.SnapDir != "" {
		// The folder is root's: the VM's user writes the two files that are made for it there while it is saved, and no others.
		if err := os.Mkdir(filepath.Join(root, jailSnap), 0o755); err != nil { //nolint:gosec // in the jail
			return fmt.Errorf("make the jail: %w", err)
		}
		if err := unix.Mount(v.SnapDir, filepath.Join(root, jailSnap), "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("give the VM a place for its snapshot: %w", err)
		}
	}
	id := strconv.FormatUint(uint64(v.UID), 10)
	args := []string{v.Jailer, "--id", jailID(v.Handle), "--exec-file", v.Firecracker, "--uid", id, "--gid", id,
		"--chroot-base-dir", dir.jail(), "--resource-limit", "no-file=" + strconv.Itoa(v.MaxOpen),
		// It is in this cgroup already. Without the name the jailer would look
		// for one named after Firecracker, and move it out of its limits.
		"--cgroup-version", "2", "--parent-cgroup", strings.Trim(v.Cgroup, "/"),
		"--", "--api-sock", filepath.Join(jailRun, apiName)}
	args = append(args, v.logArgs()...)
	// A machine that shuts down tells every process to end. Firecracker would, at
	// once; the monitor ends the workload first and lets the VM write its volumes.
	signal.Ignore(syscall.SIGTERM)
	err := unix.Exec(v.Jailer, args, []string{})
	return fmt.Errorf("start Firecracker's jailer (%s): %w", v.Jailer, err)
}

// shared is bindFile's uid for a file that many VMs read: it stays root's.
const shared = -1

// bindFile shows one file of the host in the jail. A disk of this VM's own is
// checked first (a plain file with one name, which a link planted in a volume's
// place is not) and given to uid, the VM's user, who opens it.
func bindFile(path, in string, uid int, readOnly bool) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if uid != shared {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
			return errors.New("it is not a plain file of its own (a link, a device, or a file with a second name); refusing to give it to a VM")
		}
		if err := unix.Fchownat(fd, "", uid, uid, unix.AT_EMPTY_PATH); err != nil {
			return fmt.Errorf("give it to the VM's user: %w", err)
		}
	}
	target, err := os.OpenFile(in, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // in the jail
	if err != nil {
		return err
	}
	_ = target.Close()
	if err := unix.Mount(fmt.Sprintf("/proc/self/fd/%d", fd), in, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	if readOnly {
		flags |= unix.MS_RDONLY
	}
	return unix.Mount("", in, "", flags, "")
}
