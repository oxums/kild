package gpu

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// rootOnly reports why others than root could change what is at name, or put
// something else in its place: every folder on the way, also on the way of the
// links in it, has to belong to root and be closed to everybody else's writing.
func rootOnly(name string) error {
	if !path.IsAbs(name) {
		return fmt.Errorf("%s is not an absolute path", name)
	}
	at, rest, links := "/", strings.Split(path.Clean(name), "/"), 0
	for {
		st, err := os.Lstat(at)
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 { // a link has no rights of its own, the folder it is in was checked
			if links++; links > 40 {
				return fmt.Errorf("%s: too many links", name)
			}
			to, err := os.Readlink(at)
			if err != nil {
				return err
			}
			if path.IsAbs(to) {
				at = "/"
			} else {
				at = path.Dir(at)
			}
			rest = append(strings.Split(to, "/"), rest...)
			continue
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: its owner cannot be read", at)
		}
		if sys.Uid != 0 || st.Mode().Perm()&0o022 != 0 {
			return &Problem{What: fmt.Sprintf("%s can be changed by others than root (owner %d, rights %#o), and what it leads to runs as root or opens devices when a container starts", at, sys.Uid, st.Mode().Perm()),
				Fix: "Give it to root alone", Command: fmt.Sprintf("sudo chown root:root %s && sudo chmod go-w %s", at, at)}
		}
		for len(rest) > 0 && (rest[0] == "" || rest[0] == ".") {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return nil
		}
		at, rest = path.Join(at, rest[0]), rest[1:]
	}
}

// node reads a device node of this machine. A link is not one.
func node(name string) (major, minor int64, mode fs.FileMode, err error) {
	st, err := os.Lstat(name)
	if err != nil {
		return 0, 0, 0, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || st.Mode()&fs.ModeCharDevice == 0 {
		return 0, 0, 0, fmt.Errorf("%s is not a character device", name)
	}
	return int64(unix.Major(sys.Rdev)), int64(unix.Minor(sys.Rdev)), st.Mode().Perm(), nil
}

// makeNode makes a node in nodesDir and says where it is. Its name has the
// numbers, so one that is there already is right, unless its maker was cut off.
func makeNode(n Node) (string, error) {
	if err := os.Mkdir(nodesDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if err := rootOnly(nodesDir); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s/%d-%d", nodesDir, n.Major, n.Minor)
	if major, minor, mode, err := node(name); err == nil && major == n.Major && minor == n.Minor && mode == 0o666 {
		return name, nil
	}
	_ = os.Remove(name)
	number := unix.Mkdev(uint32(n.Major), uint32(n.Minor))              //nolint:gosec // the kernel's own numbers fit
	if err := unix.Mknod(name, unix.S_IFCHR, int(number)); err != nil { //nolint:gosec // as above
		return "", err
	}
	return name, os.Chmod(name, 0o666) //nolint:gosec // only root gets to it
}

// lock waits for the lock of the machine's claims. The kernel gives it back
// when this process dies.
func lock(ctx context.Context, name string) (unlock func(), err error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) //nolint:gosec // fds fit in int
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
