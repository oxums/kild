package tree

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fixed is a time to give several files.
var fixed = time.Unix(1_600_000_000, 0)

const fcap = "\x01\x00\x00\x02\x00\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00" // cap_net_bind_service+ep

func setXattr(t *testing.T, path, name, value string) {
	t.Helper()
	err := unix.Lsetxattr(path, name, []byte(value), 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
		t.Logf("not tested: %s cannot be set here: %v", name, err)
	} else if err != nil {
		t.Fatal(name, err)
	}
}

func fillMore(t *testing.T, dir string) {
	p := func(s string) string { return filepath.Join(dir, s) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t, dir, "not-utf8-\xff\xfe\n", "x")
	write(t, dir, "tool", "setuid")
	must(os.Mkdir(p("sticky"), 0o755))
	write(t, dir, "sticky/inside", "x")
	must(os.Link(p("a/b/c.txt"), p("z-hard-link")))
	must(os.Link(p("a/b/c.txt"), p("a/another")))
	must(unix.Mkfifo(p("fifo"), 0o640))
	must(syscall.Symlink("no\xffwhere", p("dangling")))
	must(os.Symlink("dangling", p("link-hard")))
	must(os.Link(p("link-hard"), p("link-hard2")))
	if err := unix.Mknod(p("whiteout"), unix.S_IFCHR, 0); err != nil {
		t.Log("not tested: whiteout:", err)
	}
	if os.Getuid() == 0 {
		must(os.Lchown(p("tool"), 999, 1234))
		must(os.Lchown(p("dangling"), 70000, 5))
		must(os.Lchown(p("sticky"), 33, 33))
	} else {
		t.Log("not root: owners other than our own, capabilities and trusted attributes are not tested")
	}
	must(unix.Chmod(p("tool"), 0o6755))
	must(unix.Chmod(p("sticky"), 0o3770))

	f, err := os.Create(p("holes"))
	must(err)
	_, err = f.WriteAt([]byte("start"), 0)
	must(err)
	_, err = f.WriteAt([]byte("middle"), 40<<20)
	must(err)
	must(f.Truncate(9 << 30)) // over 8 GiB, a hole at the end
	must(f.Close())

	setXattr(t, p("a.b"), "user.kild%=x", "v\x00\n")
	setXattr(t, p("a.b"), "user.empty", "")
	setXattr(t, p("a"), "user.folder", strings.Repeat("v", 3000))
	setXattr(t, p("tool"), "security.capability", fcap)
	setXattr(t, p("tool"), "trusted.kild", "t")
	// user::rwx, user:1000:r--, group::r-x, mask::r-x, other::---
	acl := "\x02\x00\x00\x00" +
		"\x01\x00\x07\x00\xff\xff\xff\xff" + "\x02\x00\x04\x00\xe8\x03\x00\x00" +
		"\x04\x00\x05\x00\xff\xff\xff\xff" + "\x10\x00\x05\x00\xff\xff\xff\xff" + "\x20\x00\x00\x00\xff\xff\xff\xff"
	setXattr(t, p("big.bin"), "system.posix_acl_access", acl)
	setXattr(t, p("a/empty-folder"), "system.posix_acl_default", acl)
	write(t, dir, "a/empty-folder/no-acl", "x") // inherits the ACL; without it here, a copy must not get it
	_ = unix.Lremovexattr(p("a/empty-folder/no-acl"), "system.posix_acl_access")

	old := []unix.Timespec{{Sec: 5}, {Sec: 1_000_000_000, Nsec: 987_654_321}}
	for _, n := range []string{"dangling", "tool", "a/b"} {
		must(unix.UtimesNanoAt(unix.AT_FDCWD, p(n), old, unix.AT_SYMLINK_NOFOLLOW))
	}
}

func checkMore(t *testing.T, dir string) {
	stat := func(n string) (st unix.Stat_t) {
		t.Helper()
		if err := unix.Lstat(filepath.Join(dir, n), &st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if a, b, c := stat("a/b/c.txt"), stat("z-hard-link"), stat("a/another"); a.Ino != b.Ino || a.Ino != c.Ino || a.Nlink != 3 {
		t.Error("hard links became copies")
	}
	if a, b := stat("link-hard"), stat("link-hard2"); a.Ino != b.Ino {
		t.Error("hard links of a symlink became copies")
	}
	if st := stat("holes"); st.Size != 9<<30 || st.Blocks*512 > 1<<20 {
		t.Errorf("a file with holes has %d bytes, %d on the disk", st.Size, st.Blocks*512)
	}
	f, err := os.Open(filepath.Join(dir, "holes"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	got := make([]byte, 6)
	if _, err := f.ReadAt(got, 40<<20); err != nil || string(got) != "middle" {
		t.Errorf("content in the middle of a file with holes: %q, %v", got, err)
	}
	if st := stat("tool"); st.Mode&0o7777 != 0o6755 || st.Mtim.Sec != 1_000_000_000 || st.Mtim.Nsec != 987_654_321 {
		t.Errorf("tool: mode %o, time %d.%d", st.Mode&0o7777, st.Mtim.Sec, st.Mtim.Nsec)
	} else if os.Getuid() == 0 && (st.Uid != 999 || st.Gid != 1234) {
		t.Errorf("tool: owner %d:%d", st.Uid, st.Gid)
	}
	if st := stat("dangling"); st.Mtim.Sec != 1_000_000_000 {
		t.Error("the time of a link is not kept")
	}
	if st := stat("fifo"); st.Mode != unix.S_IFIFO|0o640 {
		t.Errorf("fifo: mode %o", st.Mode)
	}
	if link, err := os.Readlink(filepath.Join(dir, "dangling")); err != nil || link != "no\xffwhere" {
		t.Errorf("link target %q, %v", link, err)
	}
	if os.Getuid() == 0 {
		buf := make([]byte, 100)
		if n, err := unix.Lgetxattr(filepath.Join(dir, "tool"), "security.capability", buf); err != nil || !bytes.Equal(buf[:n], []byte(fcap)) {
			t.Errorf("file capability: %x, %v", buf[:max(0, n)], err)
		}
	}
}

func TestSocketsAndDevicesAreSkipped(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "a", "x")
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	t.Chdir(src) // a socket's path may have 107 bytes only
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: "sock"}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mknod("null", unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))); err != nil {
		t.Log("not tested: device node:", err)
	}
	data, sum := export(t, src, ExportOptions{Closed: true})
	mustImport(t, dst, data, sum)
	if exists(dst, "sock") || exists(dst, "null") || sum.Files != 1 {
		t.Errorf("a socket or device was copied: %+v", sum)
	}
}

func TestAChangeThatKeepsSizeAndTimeIsSent(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	index := filepath.Join(t.TempDir(), "index")
	write(t, src, "a", "one")
	write(t, src, "b", "two")
	for _, n := range []string{"a", "b"} {
		if err := os.Chtimes(filepath.Join(src, n), fixed, fixed); err != nil {
			t.Fatal(err)
		}
	}
	first := later()
	data, sum := export(t, src, ExportOptions{StartedMs: first, Index: index})
	mustImport(t, dst, data, sum)

	// The two files change places: names, sizes and times are all as before.
	for _, m := range [][2]string{{"a", "t"}, {"b", "a"}, {"t", "b"}} {
		if err := os.Rename(filepath.Join(src, m[0]), filepath.Join(src, m[1])); err != nil {
			t.Fatal(err)
		}
	}
	data, sum = export(t, src, ExportOptions{StartedMs: first + 1, SinceMs: first, Index: index, Closed: true})
	mustImport(t, dst, data, sum)
	if read(t, dst, "a") != "two" || read(t, dst, "b") != "one" {
		t.Error("the copy still has the old contents")
	}
}

func TestExportNeverFollowsALink(t *testing.T) {
	src := t.TempDir()
	write(t, src, "folder/file", "x")
	write(t, src, "file", "x")
	write(t, src, "other/file", "not listed under this name")
	d, err := openFolder(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	was := map[string]os.FileInfo{}
	for name, to := range map[string]string{"folder": "other", "file": "other/file"} {
		if was[name], err = d.root.Lstat(name); err != nil {
			t.Fatal(err)
		}
		// Replaced after it was listed, by a link that stays in the volume: os.Root would follow it.
		if err := os.RemoveAll(filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := d.sub("folder", was["folder"]); !gone(err) {
		t.Errorf("a link was opened as the folder it replaced: %v, %v", s, err)
	}
	x := &exporter{}
	if _, err := x.file(d, "file", was["file"], &entry{path: "file"}); !gone(err) {
		t.Errorf("a link was read as the file it replaced: %v", err)
	}
}

// The link that replaces a file may get the file's inode number.
func TestReplacedUnderTheSameInode(t *testing.T) {
	src := t.TempDir()
	d, err := openFolder(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	for range 1000 {
		write(t, src, "file", "x")
		was, err := d.root.Lstat("file")
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Remove(filepath.Join(src, "file")), os.Symlink("/etc", filepath.Join(src, "file"))); err != nil {
			t.Fatal(err)
		}
		now, err := d.root.Lstat("file")
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(was, now) {
			if _, err := (&exporter{}).file(d, "file", was, &entry{path: "file"}); !gone(err) {
				t.Errorf("a file that was replaced counts as unreadable: %v", err)
			}
			return
		}
		if err := os.Remove(filepath.Join(src, "file")); err != nil {
			t.Fatal(err)
		}
	}
	t.Skip("this file system does not use inode numbers again")
}

func TestOwnersAreShiftedBack(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to give files away")
	}
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "a", "x")
	write(t, src, "b", "x")
	for n, id := range map[string]int{".": 1_000_000, "a": 1_000_999, "b": 42} {
		if err := os.Lchown(filepath.Join(src, n), id, id); err != nil {
			t.Fatal(err)
		}
	}
	data, sum := export(t, src, ExportOptions{IDBase: 1_000_000})
	mustImport(t, dst, data, sum)
	for n, id := range map[string]uint32{".": 0, "a": 999, "b": 42} {
		fi, err := os.Lstat(filepath.Join(dst, n))
		if err != nil {
			t.Fatal(err)
		}
		if e := describe(fi); e.uid != id || e.gid != id {
			t.Errorf("%s belongs to %d:%d, want %d", n, e.uid, e.gid, id)
		}
	}
}
