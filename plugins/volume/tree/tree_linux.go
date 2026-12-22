package tree

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"
)

// syncsAll: syncAll covers every file, so small ones need no fsync of their own.
const syncsAll = true

type inode struct{ dev, ino uint64 }

func describe(fi fs.FileInfo) entry {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return entry{}
	}
	e := entry{
		mode: st.Mode & 0o7777, uid: st.Uid, gid: st.Gid, mtime: time.Unix(st.Mtim.Unix()),
		inode: inode{uint64(st.Dev), st.Ino}, nlink: uint64(st.Nlink), ctime: st.Ctim.Nano(), disk: st.Blocks * 512, //nolint:unconvert // types differ per architecture
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFREG:
		e.kind, e.size = kindFile, st.Size
	case syscall.S_IFDIR:
		e.kind = kindFolder
	case syscall.S_IFLNK:
		e.kind = kindSymlink
	case syscall.S_IFIFO:
		e.kind = kindFifo
	case syscall.S_IFCHR:
		if st.Rdev == 0 {
			e.kind = kindWhiteout
		}
	}
	return e
}

// openFile opens a file to read. O_NONBLOCK: a fifo that took its place must
// not block the walk; the caller then sees that it is another file.
func (d *folder) openFile(name string) (*os.File, error) {
	return d.root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK, 0)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return unix.Syncfs(int(f.Fd()))
}

// syncAll writes everything on the filesystem to the disk. Before Linux 5.8
// syncfs reports no write errors, which is why big files get an fsync too.
func (d *folder) syncAll() error { return unix.Syncfs(int(d.f.Fd())) }

// ---- extended attributes ----

// The xattr calls have no variant that starts at an open directory; the
// directory's /proc entry gives one. The l variants do not follow name itself.
func (d *folder) proc(name string) string {
	return "/proc/self/fd/" + strconv.Itoa(int(d.f.Fd())) + "/" + name
}

// readXattrs lists the attributes of name that are copied, sorted by name. buf
// must hold 64 KiB, the kernel's limit for the list and for a value.
func (d *folder) readXattrs(name string, buf []byte) ([]xattr, error) {
	p := d.proc(name)
	n, err := unix.Llistxattr(p, buf)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list its extended attributes (needs /proc): %w", err)
	}
	var out []xattr
	if n == 0 {
		return nil, nil
	}
	for a := range strings.SplitSeq(strings.TrimSuffix(string(buf[:n]), "\x00"), "\x00") {
		if !copied(a) {
			continue
		}
		n, err := unix.Lgetxattr(p, a, buf)
		if errors.Is(err, unix.ENODATA) {
			continue // removed since
		}
		if err != nil {
			return nil, fmt.Errorf("read its extended attribute %s: %w", a, err)
		}
		out = append(out, xattr{a, string(buf[:n])})
	}
	slices.SortFunc(out, func(a, b xattr) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// ---- files with holes ----

// findPieces lists where the file has data. holes: it has at least one hole.
func findPieces(f *os.File, size int64) (pieces []piece, holes bool, err error) {
	whole := []piece{{0, size}}
	for off := int64(0); off < size; {
		data, err := f.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break // a hole up to the end
		}
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
			return whole, false, nil // this filesystem does not tell
		}
		if err != nil {
			return nil, false, err
		}
		if data >= size { // it grew
			break
		}
		end := size
		if len(pieces) < maxPieces-1 {
			if end, err = f.Seek(data, unix.SEEK_HOLE); errors.Is(err, unix.ENXIO) {
				break // it shrank
			} else if err != nil {
				return nil, false, err
			}
		}
		end = min(end, size)
		pieces = append(pieces, piece{data, end - data})
		off = end
	}
	if len(pieces) == 1 && pieces[0] == whole[0] {
		return whole, false, nil
	}
	_, err = f.Seek(0, io.SeekStart)
	return pieces, true, err
}

// ---- making entries ----

func (d *folder) makeFifo(name string) error { return unix.Mkfifoat(int(d.f.Fd()), name, 0o600) }

func (d *folder) makeWhiteout(name string) error {
	return unix.Mknodat(int(d.f.Fd()), name, unix.S_IFCHR|0o600, 0)
}

// apply gives name the owner, permissions, attributes and time of e. The order
// matters: a new owner clears setuid bits and capabilities, an ACL sets
// permission bits, and everything before the last call may move the time.
func (d *folder) apply(name string, e *entry, buf []byte) error {
	fd := int(d.f.Fd())
	if err := unix.Fchownat(fd, name, int(e.uid), int(e.gid), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.EPERM) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf(
				"give %s its owner %d:%d: %w. The volume driver must run as root: it does under the kild agent", show(e.path), e.uid, e.gid, err))
		}
		return fmt.Errorf("give %s its owner %d:%d: %w", show(e.path), e.uid, e.gid, err)
	}
	p := d.proc(name)
	have, err := d.readXattrs(name, buf)
	if err != nil {
		return fmt.Errorf("%s: %w", show(e.path), err)
	}
	for _, h := range have { // a new entry inherits ACLs from its folder
		if !slices.ContainsFunc(e.xattrs, func(x xattr) bool { return x.name == h.name }) {
			if err := unix.Lremovexattr(p, h.name); err != nil && !errors.Is(err, unix.ENODATA) {
				return fmt.Errorf("remove the extended attribute %s of %s: %w", h.name, show(e.path), err)
			}
		}
	}
	if e.kind != kindSymlink { // follows links, and name is none
		if err := unix.Fchmodat(fd, name, e.mode, 0); err != nil {
			return fmt.Errorf("set the permissions of %s: %w", show(e.path), err)
		}
	}
	for _, x := range e.xattrs {
		if err := unix.Lsetxattr(p, x.name, []byte(x.value), 0); errors.Is(err, unix.ENOTSUP) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
				"%s has the extended attribute %s, which the filesystem of this machine's volumes cannot keep. Put the volume directory on ext4, XFS, Btrfs or ZFS "+
					"(zfs set xattr=sa acltype=posixacl <pool>), or remove the attribute with setfattr -x", show(e.path), x.name))
		} else if err != nil {
			return fmt.Errorf("set the extended attribute %s of %s: %w", x.name, show(e.path), err)
		}
	}
	ts, err := unix.TimeToTimespec(e.mtime)
	if err != nil {
		return fmt.Errorf("set the time of %s: %w", show(e.path), err)
	}
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, ts}
	if err := unix.UtimesNanoAt(fd, name, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("set the time of %s: %w", show(e.path), err)
	}
	return nil
}
