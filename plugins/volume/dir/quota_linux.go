//go:build linux

package dir

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Generic quotactl(2) on project quotas: the same calls work for XFS and ext4
// (include/uapi/linux/quota.h). Directory tagging is FS_IOC_FSSETXATTR with
// FS_XFLAG_PROJINHERIT, what xfs_quota "project -s" and chattr -p do.
const (
	prjQuota      = 2
	qGetInfo      = 0x800005
	qGetQuota     = 0x800007
	qSetQuota     = 0x800008
	qifBLimits    = 1
	qifBlockSize  = 1024
	fsIocGetXattr = 0x801c581f // _IOR('X', 31, struct fsxattr)
	fsIocSetXattr = 0x401c5820 // _IOW('X', 32, struct fsxattr)
	xflagProjInh  = 0x200
)

type ifDqblk struct {
	BHardLimit, BSoftLimit, CurSpace, IHardLimit, ISoftLimit, CurInodes, BTime, ITime uint64
	Valid                                                                             uint32
	_                                                                                 uint32
}

type ifDqinfo struct {
	BGrace, IGrace uint64
	Flags, Valid   uint32
}

type fsxattr struct {
	XFlags, ExtSize, NExtents, ProjID, CowExtSize uint32
	_                                             [8]byte
}

type projectQuota struct{ device string }

func qcmd(cmd int) uintptr { return uintptr(cmd<<8 | prjQuota) }

func (q *projectQuota) ctl(cmd int, id uint32, addr unsafe.Pointer) error {
	dev, err := unix.BytePtrFromString(q.device)
	if err != nil {
		return err
	}
	if _, _, e := unix.Syscall6(unix.SYS_QUOTACTL, qcmd(cmd), uintptr(unsafe.Pointer(dev)), uintptr(id), uintptr(addr), 0, 0); e != 0 {
		return e
	}
	return nil
}

// openProjectQuota finds root's filesystem and checks project quotas are on.
func openProjectQuota(root string) (*projectQuota, string) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Sprintf("can't resolve %s: %v", root, err)
	}
	mnt, fstype, device, err := mountOf(real)
	if err != nil {
		return nil, "can't read /proc/self/mountinfo: " + err.Error()
	}
	how := fmt.Sprintf("Put the volume directory on XFS mounted with prjquota, or on ext4 with the project feature (tune2fs -O project,quota %s while unmounted, then mount %s -o prjquota)", device, mnt)
	if fstype != "xfs" && fstype != "ext4" {
		return nil, fmt.Sprintf("%s is on %s (%s), which has no project quotas: size groups are measured, not enforced. %s", root, fstype, mnt, how)
	}
	q := &projectQuota{device: device}
	var info ifDqinfo
	if err := q.ctl(qGetInfo, 0, unsafe.Pointer(&info)); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			if fstype == "xfs" {
				return nil, fmt.Sprintf("project quotas are off on %s (XFS): add prjquota to its mount options in /etc/fstab and mount it again (XFS can't turn quotas on with a remount)", mnt)
			}
			return nil, fmt.Sprintf("project quotas are off on %s (ext4): run tune2fs -O project,quota %s while it is unmounted, then mount it with -o prjquota", mnt, device)
		}
		return nil, fmt.Sprintf("project quotas on %s can't be used (%v): size groups are measured, not enforced. %s", mnt, err, how)
	}
	return q, ""
}

// mountOf returns the mount point, type and source of the filesystem holding path.
func mountOf(path string) (mnt, fstype, device string, err error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// id parent major:minor root mountpoint options [optional...] - fstype source superopts
		left, right, ok := strings.Cut(sc.Text(), " - ")
		lf, rf := strings.Fields(left), strings.Fields(right)
		if !ok || len(lf) < 5 || len(rf) < 2 {
			continue
		}
		mp := unescapeMount(lf[4])
		if (path == mp || strings.HasPrefix(path, strings.TrimSuffix(mp, "/")+"/")) && len(mp) >= len(mnt) {
			mnt, fstype, device = mp, rf[0], unescapeMount(rf[1]) // later lines win: they are mounted on top
		}
	}
	return mnt, fstype, device, sc.Err()
}

func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

func (q *projectQuota) setLimit(projid uint32, maxBytes uint64) error {
	b := ifDqblk{BHardLimit: (maxBytes + qifBlockSize - 1) / qifBlockSize, Valid: qifBLimits}
	return q.ctl(qSetQuota, projid, unsafe.Pointer(&b))
}

func (q *projectQuota) used(projid uint32) (uint64, error) {
	var b ifDqblk
	err := q.ctl(qGetQuota, projid, unsafe.Pointer(&b))
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
		return 0, nil // no blocks charged yet
	}
	return b.CurSpace, err
}

// setProjectTree tags dir and everything below it with projid; directories
// also inherit it for new files. Symlinks, devices and sockets hold no blocks
// and are skipped.
func setProjectTree(dir string, projid uint32) error {
	return filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			return nil
		}
		return setProject(p, projid, e.IsDir())
	})
}

func setProject(path string, projid uint32, isDir bool) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var x fsxattr
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocGetXattr, uintptr(unsafe.Pointer(&x))); e != 0 {
		return fmt.Errorf("%s: %w", path, e)
	}
	x.ProjID = projid
	if isDir {
		if projid == 0 {
			x.XFlags &^= xflagProjInh
		} else {
			x.XFlags |= xflagProjInh
		}
	}
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocSetXattr, uintptr(unsafe.Pointer(&x))); e != 0 {
		return fmt.Errorf("%s: %w", path, e)
	}
	return nil
}
