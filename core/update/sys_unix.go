//go:build unix

package update

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func freeSpace(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // block size is positive
}

func (Host) Owner(name string) (int, int, error) {
	if name == "" || name == "root" {
		return 0, 0, nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		return -1, -1, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// lockFile takes an exclusive, non-blocking lock on path. It returns
// CodeBusy when another updater holds it; the kernel drops the lock when the
// process dies, so a killed run never leaves a stale lock.
func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // root-owned work dir
	if err != nil {
		return nil, fsErr("taking the update lock", path, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // fds fit in int
		pid, _ := os.ReadFile(path) //nolint:gosec // root-owned work dir
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &Error{Code: CodeBusy, What: "another update is already running",
				Why: fmt.Sprintf("process %s holds %s", string(pid), path),
				Fix: "wait for it to finish and watch it: sudo kild update status"}
		}
		return nil, fsErr("taking the update lock", path, err)
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN); _ = f.Close() }, nil //nolint:gosec // fds fit in int
}
