//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// What the monitor does for a snapshot: it stops Firecracker, lets it write the
// memory, and keeps the disk of that same moment beside it (Firecracker's
// docs/snapshotting/snapshot-support.md: the disks are the caller's to keep).

// Resume lets a VM go on that stands still.
func (f *firecracker) Resume(ctx context.Context) error {
	if err := f.api.call(ctx, "PATCH", "/vm", map[string]any{"state": "Resumed"}); err != nil {
		return err
	}
	if f.raised { // a save did not work out; Firecracker answers one call at a time, so it does not write any more
		if err := f.limitFiles(); err != nil {
			return err
		}
	}
	if f.v.Load != nil {
		f.noted.Do(func() { go f.notePages() })
	}
	return nil
}

// Save writes the VM's memory, its devices and its disk into its folder. The
// guest has stopped its workload already. exit: the VM ends once its memory is
// written; its disk is moved then and not copied.
func (f *firecracker) Save(ctx context.Context, exit bool) error {
	dir := f.v.SnapDir
	disk := filepath.Join(dir, snapDisk)
	clean := func() { // of an earlier save, or of this one when it fails: nobody else deletes them, as only the VM's monitor knows whether they are being written
		for _, name := range []string{snapDone, snapMemory, snapState, snapDisk} {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	clean()
	if err := f.api.call(ctx, "PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		return fmt.Errorf("stop the VM: %w", err)
	}
	if err := f.writeMemory(ctx, dir); err != nil {
		clean()
		return err
	}
	if exit {
		f.Kill()
		<-f.gone
		if err := os.Rename(f.v.Disk, disk); err != nil {
			return fmt.Errorf("keep the VM's disk: %w", err)
		}
	} else if err := copySparse(ctx, f.v.Disk, disk); err != nil {
		clean()
		return fmt.Errorf("copy the VM's disk: %w", noRoom(dir, err))
	}
	done := savedFile{Exit: exit, Boot: bootID()}
	for _, v := range f.v.Volumes {
		st, _ := stamp(v.Path) // none: no volume is like it, so only the files are of use later
		done.Volumes = append(done.Volumes, st)
	}
	return saveJSON(filepath.Join(dir, snapDone), done)
}

// writeMemory lets Firecracker write its two files. They are made for it and
// taken back: it has no right to make any itself, and the limit on how long its
// files may be is raised for the memory only while it is written.
func (f *firecracker) writeMemory(ctx context.Context, dir string) error {
	uid := int(f.v.UID)
	for _, name := range []string{snapMemory, snapState} {
		p := filepath.Join(dir, name)
		if err := os.Remove(p); err != nil && !isMissing(err) {
			return err
		}
		h, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return fmt.Errorf("make the snapshot's files: %w", noRoom(dir, err))
		}
		if err := errors.Join(h.Chown(uid, uid), h.Close()); err != nil {
			return err
		}
	}
	const devices = 64 << 20                                   // far more than their state takes (Firecracker stops at 10 MB)
	n := max(f.v.largest(), uint64(f.v.MemoryMiB)<<20+devices) //nolint:gosec // a memory size
	f.raised = true
	if err := unix.Prlimit(f.cmd.Process.Pid, unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: n, Max: n}, nil); err != nil {
		return fmt.Errorf("let Firecracker write the memory: %w", err)
	}
	err := f.api.call(ctx, "PUT", "/snapshot/create", map[string]any{
		"snapshot_type": "Full", "snapshot_path": jailSnap + "/" + snapState, "mem_file_path": jailSnap + "/" + snapMemory,
		// Done later, when the VM goes on again: nobody uses the files before that.
		"sync_snapshot_files": false,
	})
	if ctx.Err() != nil {
		// It cannot be told to stop writing, and answers one call at a time: the VM
		// can go on, and its files can be deleted, once it answers the next one.
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), ms(f.v.SaveMs))
		_ = f.api.call(wait, "GET", "/", nil)
		cancel()
	}
	if err != nil {
		return fmt.Errorf("write the VM's memory: %w", noRoom(dir, err))
	}
	for _, name := range []string{snapMemory, snapState} {
		if err := os.Chown(filepath.Join(dir, name), 0, 0); err != nil {
			return err
		}
	}
	return f.limitFiles()
}

// noRoom says how much room there is when an error is about that.
func noRoom(dir string, err error) error {
	if err == nil || !diskFull(err) {
		return err
	}
	var s unix.Statfs_t
	free := ""
	if unix.Statfs(dir, &s) == nil {
		free = fmt.Sprintf(" (%s are free)", sizeText(s.Bavail*uint64(s.Bsize))) //nolint:gosec // a block size
	}
	return fmt.Errorf("the disk that holds %s is full%s: a snapshot needs as much room as the VM's memory and what is on its disk. Free space, or delete snapshots that nobody needs: %w", dir, free, err)
}

// stamp is what changes when anybody writes to a file.
func stamp(p string) (fileStamp, error) {
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		return fileStamp{}, &os.PathError{Op: "stat", Path: p, Err: err}
	}
	return fileStamp{Inode: st.Ino, Size: st.Size, ModNs: st.Mtim.Nano(), ChangeNs: st.Ctim.Nano()}, nil
}

// names is how many names a file has: an image's disk has one more for each VM and each snapshot that needs it.
func names(p string) uint64 {
	var st unix.Stat_t
	if unix.Lstat(p, &st) != nil {
		return 0
	}
	return uint64(st.Nlink) //nolint:unconvert // it is 32 bits wide on arm64
}

// used is how much of the disk a file takes. Holes take nothing.
func used(p string) uint64 {
	var st unix.Stat_t
	if unix.Lstat(p, &st) != nil {
		return 0
	}
	return uint64(max(0, st.Blocks)) * 512 //nolint:gosec // not negative
}

// copySparse copies a file, holes as holes. Where the filesystem can (XFS,
// Btrfs), the copy shares the blocks and takes no time (ioctl_ficlone(2)).
func copySparse(ctx context.Context, from, to string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.Remove(to); err != nil && !isMissing(err) {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err = errors.Join(err, out.Close()); err != nil {
			_ = os.Remove(to)
		}
	}()
	if unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) == nil {
		return nil
	}
	st, err := in.Stat()
	if err != nil {
		return err
	}
	var fs unix.Statfs_t                                                                    // everything else on this machine that writes to that disk would fail with it
	if unix.Fstatfs(int(out.Fd()), &fs) == nil && fs.Bavail*uint64(fs.Bsize) < used(from) { //nolint:gosec // a block size
		return fmt.Errorf("a copy of %s: %w", sizeText(used(from)), unix.ENOSPC)
	}
	if err := out.Truncate(st.Size()); err != nil {
		return err
	}
	return extents(ctx, in, st.Size(), func(at, n int64) error {
		if _, err := out.Seek(at, io.SeekStart); err != nil {
			return err
		}
		_, err := io.Copy(out, io.NewSectionReader(in, at, n))
		return err
	})
}

// extents calls f for each part of a file that is not a hole, in pieces, so that ctx can end it.
func extents(ctx context.Context, f *os.File, size int64, each func(at, n int64) error) error {
	const piece = 16 << 20
	for at := int64(0); at < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := unix.Seek(int(f.Fd()), at, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil // only a hole is left
		}
		if err != nil {
			return err
		}
		hole, err := unix.Seek(int(f.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		n := min(hole-data, piece)
		if err := each(data, n); err != nil {
			return err
		}
		at = data + n
	}
	return nil
}

// punch turns part of a file into a hole.
func punch(f *os.File, at, n int64) error {
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, at, n)
}

func syncAll(paths ...string) error {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// What a start uses in its first second is nearly the same every time (REAP,
// arxiv.org/abs/2101.09355). The first one notes it down, and later ones have
// it read in one go before they need it, page by page.
const (
	pagesAfter = time.Second
	pageGap    = 64 << 10 // two parts closer than this are one: reading a little too much is cheaper than another request
)

// readAhead asks the kernel for the pages an earlier start used. It returns at once.
func (f *firecracker) readAhead() {
	var parts [][2]int64
	if f.v.Load.Pages == "" || readJSON(f.v.Load.Pages, &parts) != nil {
		return
	}
	go func() {
		m, err := os.Open(f.v.Load.Memory)
		if err != nil {
			return
		}
		defer func() { _ = m.Close() }()
		for _, p := range parts {
			_ = unix.Fadvise(int(m.Fd()), p[0], p[1], unix.FADV_WILLNEED)
		}
	}()
}

// notePages writes down which pages of the memory this VM has touched since it
// was resumed, unless an earlier one did. Firecracker's page table says so.
func (f *firecracker) notePages() {
	p := f.v.Load.Pages
	if p == "" {
		return
	}
	if _, err := os.Stat(p); err == nil {
		return
	}
	select {
	case <-time.After(pagesAfter):
	case <-f.gone:
		return
	}
	var parts [][2]int64
	pid, err := hostPid(f.cmd.Process.Pid)
	if err == nil {
		parts, err = touched(pid, jailMemory)
	}
	if err == nil && len(parts) > 0 {
		_ = writeJSON(p, parts) // it only makes the next start faster
	}
}

// hostPid is a process's number in /proc: the monitor is in a process namespace
// of its own, and the /proc it sees is the machine's (proc_pid_fdinfo(5), Pid).
func hostPid(pid int) (int, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Close(fd) }()
	b, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if n, ok := strings.CutPrefix(line, "Pid:"); ok {
			return strconv.Atoi(strings.TrimSpace(n))
		}
	}
	return 0, errors.New("the kernel does not say which process it is")
}

// touched lists the parts of a file that a process has mapped pages of.
func touched(pid int, file string) ([][2]int64, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil, err
	}
	table, err := os.Open(fmt.Sprintf("/proc/%d/pagemap", pid))
	if err != nil {
		return nil, err
	}
	defer func() { _ = table.Close() }()
	page := int64(os.Getpagesize())
	var out [][2]int64
	for line := range strings.SplitSeq(string(maps), "\n") {
		from, to, offset, ok := mapping(line, file)
		if !ok {
			continue
		}
		buf := make([]byte, 1<<20)
		for at := from; at < to; {
			n := min(int64(len(buf)), (to-at)/page*8)
			got, err := table.ReadAt(buf[:n], at/page*8)
			if got < 8 {
				if err == nil || errors.Is(err, io.EOF) {
					break
				}
				return nil, err
			}
			for i := 0; i+8 <= got; i += 8 {
				const present = 0x80 | 0x40 // of the top byte: in memory, or swapped out
				if buf[i+7]&present != 0 {
					out = addPart(out, offset+at-from+int64(i/8)*page, page)
				}
			}
			at += int64(got/8) * page
		}
	}
	return out, nil
}

// mapping reads a line of /proc/<pid>/maps.
func mapping(line, file string) (from, to, offset int64, ok bool) {
	f := strings.Fields(line)
	if len(f) < 6 || f[5] != file {
		return 0, 0, 0, false
	}
	a, b, _ := strings.Cut(f[0], "-")
	var errs [3]error
	from, errs[0] = strconv.ParseInt(a, 16, 64)
	to, errs[1] = strconv.ParseInt(b, 16, 64)
	offset, errs[2] = strconv.ParseInt(f[2], 16, 64)
	return from, to, offset, errors.Join(errs[:]...) == nil
}

func addPart(parts [][2]int64, at, n int64) [][2]int64 {
	if i := len(parts) - 1; i >= 0 && at >= parts[i][0] && at-(parts[i][0]+parts[i][1]) <= pageGap {
		parts[i][1] = at + n - parts[i][0]
		return parts
	}
	return append(parts, [2]int64{at, n})
}

// alive reports whether the VM of a directory runs.
func alive(dir runDir) bool {
	var st stateFile
	return readJSON(dir.state(), &st) == nil && st.alive()
}

func kernelID() (string, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", err
	}
	return unix.ByteSliceToString(u.Release[:]) + " " + unix.ByteSliceToString(u.Version[:]), nil
}

func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}
