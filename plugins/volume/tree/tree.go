// Package tree copies the files of a volume to another machine and proves that
// both sides hold the same. The volume drivers that keep a volume as a folder
// (v/dir, v/btrfs, v/zfs, v/fake) share it.
//
// # The stream
//
// A PAX tar archive, readable by any tar, in one fixed order: a folder, then
// all that is in it, then its next sibling, names sorted by their bytes. The
// order lets the receiver merge the list with what it has on its disk, one
// folder at a time: a name that is not listed is deleted, as rsync --delete
// does. What tar itself cannot say is in records of our own:
//
//	KILD.kept    the content is not sent: the receiver has it from an earlier pass
//	KILD.size    the real size of a file whose data in the archive is shorter
//	KILD.sparse  number of pieces of a file with holes; the data starts with
//	             offset and length (8 bytes each, big endian) of every piece
//	KILD.extra   on the first entry: what the driver keeps next to the files
//
// Extended attributes are SCHILY.xattr.<name>, as GNU tar and Go write them.
//
// # Two passes
//
// The first pass runs while the volume is in use and sends everything. It
// leaves an index at the source: path, inode, size and change time of each
// file it sent. The last pass runs with the volume closed and sends only the
// files whose row does not match any more. Change time (ctime) is what
// decides, not modification time: programs set mtime as they like (tar, cp -p,
// rsync -a), nothing but the kernel sets ctime, and it also moves when a file
// is renamed, linked or gets another owner. The path and the inode are
// compared too, so a folder that was renamed counts as new. Without a matching
// index everything is sent again: slower, never wrong.
//
// Before both passes the filesystem is synced. A program that writes through a
// memory mapping moves ctime only when a clean page is written to for the
// first time; the sync makes all pages clean, so that later writes are seen.
// (tmpfs has no such moment: a volume must not live on one.)
//
// # What equal sums guarantee
//
// The sum is a sha256 over two parts.
//
// All entries: path, type, size, modification time to the nanosecond,
// permission bits, owner, group, link target, which paths are one file (hard
// links), extended attributes with ACLs and file capabilities. The source
// takes them from what it listed, the target reads them back from its disk
// after everything was written and synced.
//
// The content of the files sent in this pass: the source hashes what it reads,
// the target what it writes.
//
// A file that was not sent (KILD.kept) is covered by its size and modification
// time at the target, by the sum of the earlier pass that did send it, and by
// the source's index: there it is still the same inode with the same change
// time. Its bytes are not read again. That is on purpose: the last pass is the
// time the service is down, and reading everything twice would make it as long
// as the whole copy. A caller that wants all content covered by one sum copies
// with changed-since 0 while the volume is closed.
//
// Not in the sum, and not copied: access and birth times, inode numbers,
// attributes that belong to the machine (security.selinux, btrfs.*), chattr
// flags, sockets (dead without their process) and device nodes, which a
// container cannot use from a volume (the overlay "whiteout", character device
// 0:0, is kept). Skipped entries are counted in the log.
//
// Owners are sent as they are inside the container (see ExportOptions.IDBase);
// ids inside ACLs are copied as they are on the disk.
//
// Outside Linux (development only) there are no owners, extended attributes,
// hard links or holes, and the times of folders and links are left out.
package tree

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
)

const (
	sumTag = "kild tree 1\n" // first bytes of every sum: another way to count gets another tag

	recKept     = "KILD.kept"
	recSize     = "KILD.size"
	recSparse   = "KILD.sparse"
	recExtra    = "KILD.extra"
	xattrPrefix = "SCHILY.xattr."

	// maxDepth is how many folders may be inside each other. A path of 4096
	// bytes (PATH_MAX) has no more, and each level costs two open files.
	maxDepth = 2048
	// maxPieces bounds the list of pieces of a file with holes; the last piece
	// then runs to the end of the file, holes included.
	maxPieces = 1 << 16
	// maxExtra bounds KILD.extra.
	maxExtra = 64 << 10

	copyBuffer = 64 << 10
)

// Sum describes the files of a volume. See the package comment for what two
// equal ones guarantee.
type Sum struct {
	Digest string // sha256, hex
	Files  uint64 // entries below the volume's folder
	Bytes  uint64 // sizes of all files; one with several names counts once
}

type kind byte

const (
	kindOther    kind = 0 // sockets and device nodes: not copied
	kindFile     kind = 'f'
	kindFolder   kind = 'd'
	kindSymlink  kind = 'l'
	kindHardLink kind = 'h' // another name of an earlier entry
	kindFifo     kind = 'p'
	kindWhiteout kind = 'c' // character device 0:0
)

type xattr struct{ name, value string }

// copied says which extended attributes belong to the files. The others belong
// to the machine: SELinux labels, IMA signatures, settings of the filesystem.
func copied(name string) bool {
	switch name {
	case "security.capability", "system.posix_acl_access", "system.posix_acl_default":
		return true
	}
	return strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "trusted.")
}

// entry is one name in the tree.
type entry struct {
	path   string // below the volume's folder, "" is the folder itself
	kind   kind
	mode   uint32 // permission bits with setuid, setgid and sticky
	uid    uint32
	gid    uint32
	size   int64 // files only
	mtime  time.Time
	target string // of a symlink; of a hard link the first path of the same file
	xattrs []xattr

	// Not in the sum.
	inode inode
	nlink uint64
	ctime int64 // ns
	disk  int64 // bytes on the disk
}

// piece is a part of a file that holds data; what is between pieces is zero.
type piece struct{ off, len int64 }

// comparePaths orders paths as a walk visits them: a folder, everything in
// it, then the name after it. So "/" comes before every other byte.
func comparePaths(a, b string) int {
	for i := range min(len(a), len(b)) {
		switch {
		case a[i] == b[i]:
		case a[i] == '/':
			return -1
		case b[i] == '/':
			return 1
		default:
			return cmp.Compare(a[i], b[i])
		}
	}
	return cmp.Compare(len(a), len(b))
}

func join(folder, name string) string {
	if folder == "" {
		return name
	}
	return folder + "/" + name
}

// show is a path for messages.
func show(path string) string { return fmt.Sprintf("%q", "/"+path) }

// ---- folders ----

// folder is an open directory. All work happens on single names inside one,
// so a path is never resolved twice and a link swapped in by a running
// workload leads nowhere.
type folder struct {
	root *os.Root
	f    *os.File // the same directory, for the calls os.Root does not have
}

func openFolder(dir string) (*folder, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return newFolder(r)
}

func newFolder(r *os.Root) (*folder, error) {
	f, err := r.Open(".")
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return &folder{root: r, f: f}, nil
}

func (d *folder) close() {
	_ = d.f.Close()
	_ = d.root.Close()
}

// sub opens the folder name, which was seen as `was`.
func (d *folder) sub(name string, was fs.FileInfo) (*folder, error) {
	r, err := d.root.OpenRoot(name)
	if err != nil {
		return nil, d.explain(name, was, err)
	}
	s, err := newFolder(r)
	if err != nil {
		return nil, d.explain(name, was, err)
	}
	// os.Root follows links that stay inside it: make sure this is the folder that was listed.
	if now, err := s.f.Stat(); err != nil || !os.SameFile(was, now) {
		s.close()
		return nil, errGone
	}
	return s, nil
}

// names lists the folder, sorted. It can be called once.
func (d *folder) names() ([]string, error) {
	names, err := d.f.Readdirnames(-1)
	if err != nil && !gone(err) {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// errGone: the entry was deleted or replaced since it was listed.
var errGone = fmt.Errorf("changed while it was read: %w", fs.ErrNotExist)

func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// explain turns err into errGone when name is not what it was a moment ago.
// A new file may get the inode number of the one deleted just before it, so the type counts too.
func (d *folder) explain(name string, was fs.FileInfo, err error) error {
	if now, statErr := d.root.Lstat(name); statErr != nil || !os.SameFile(was, now) || was.Mode().Type() != now.Mode().Type() {
		return errGone
	}
	return err
}

// ---- walking ----

// walker visits a tree in the order of the stream.
type walker struct {
	ctx context.Context
	// visit gets every entry; for a file it may fill in what changed since it
	// was listed. listed: the entry is part of the tree. A hard link comes with
	// kind and target only.
	visit func(d *folder, name string, fi fs.FileInfo, e *entry) (listed bool, err error)
	// still: nobody may write to the tree now, so an entry that vanishes is an error.
	still bool
	// idBase: owners from here on, 65536 of them, are 0 to 65535 in the container. 0: owners as they are.
	idBase uint32

	links   map[inode]string // first path of files with more than one name
	buf     []byte           // for extended attributes
	skipped int              // sockets and device nodes
	example string
}

func (w *walker) run(dir string) error {
	top, err := openFolder(dir)
	if err != nil {
		return fmt.Errorf("open the volume's files at %s: %w", dir, err)
	}
	defer top.close()
	w.links, w.buf = map[inode]string{}, make([]byte, copyBuffer)
	fi, err := top.root.Lstat(".")
	if err != nil {
		return err
	}
	// This also proves that /proc is there: further down "not found" means deleted.
	e, err := w.describe(top, ".", "", fi)
	if err != nil {
		return err
	}
	if _, err := w.visit(top, ".", fi, &e); err != nil {
		return err
	}
	return w.folder(top, "", 1)
}

// describe is the entry of name as fi shows it, with its extended attributes.
func (w *walker) describe(d *folder, name, path string, fi fs.FileInfo) (entry, error) {
	e := describe(fi)
	e.path = path
	if w.idBase != 0 {
		e.uid, e.gid = plainID(e.uid, w.idBase), plainID(e.gid, w.idBase)
	}
	var err error
	if e.kind == kindSymlink {
		if e.target, err = d.root.Readlink(name); err != nil {
			return e, d.explain(name, fi, err)
		}
	}
	if e.kind != kindOther {
		if e.xattrs, err = d.readXattrs(name, w.buf); err != nil {
			return e, d.explain(name, fi, err)
		}
	}
	return e, nil
}

// idRange is how many ids a container's user namespace has.
const idRange = 1 << 16

func plainID(id, base uint32) uint32 {
	if id >= base && id-base < idRange {
		return id - base
	}
	return id
}

func (w *walker) folder(d *folder, path string, depth int) error {
	if depth > maxDepth {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"%s is more than %d folders deep, which no program can open by its path. Remove or flatten that folder, then try again", show(path[:64]+"..."), maxDepth))
	}
	names, err := d.names()
	if err != nil {
		return readErr(path, err)
	}
	for _, name := range names {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		p := join(path, name)
		if err := w.one(d, name, p, depth); gone(err) {
			if w.still {
				return stillWritten(p)
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) one(d *folder, name, path string, depth int) error {
	fi, err := d.root.Lstat(name)
	if err != nil {
		return readErr(path, err)
	}
	e, err := w.describe(d, name, path, fi)
	if err != nil {
		return readErr(path, err)
	}
	switch e.kind {
	case kindOther:
		if w.skipped++; w.skipped == 1 {
			w.example = path
		}
		return nil
	case kindFolder:
		sub, err := d.sub(name, fi)
		if err != nil {
			return readErr(path, err)
		}
		defer sub.close()
		if _, err := w.visit(sub, ".", fi, &e); err != nil {
			return err
		}
		return w.folder(sub, path, depth+1)
	}
	if e.nlink > 1 {
		if first, ok := w.links[e.inode]; ok {
			_, err := w.visit(d, name, fi, &entry{path: path, kind: kindHardLink, target: first})
			return err
		}
	}
	listed, err := w.visit(d, name, fi, &e)
	if err == nil && listed && e.nlink > 1 {
		w.links[e.inode] = path
	}
	return err
}

func readErr(path string, err error) error {
	if gone(err) {
		return err
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf(
		"cannot read %s in the volume: %w. The driver needs to run as root, and the disk to be healthy (sudo dmesg | grep -i error)", show(path), err))
}

func stillWritten(path string) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
		"%s changed while the closed volume was read: something on this machine still writes to it. Stop what uses the volume's folder "+
			"(sudo lsof +D <folder> lists it), then try again", show(path)))
}

// ---- sums ----

type summer struct {
	meta  hash.Hash
	data  hash.Hash
	files uint64
	bytes uint64
	buf   []byte
}

func newSummer() *summer { return &summer{meta: sha256.New(), data: sha256.New()} }

// add counts an entry of the tree.
func (s *summer) add(e *entry) {
	s.buf = e.appendTo(s.buf[:0])
	s.meta.Write(s.buf)
	if e.path != "" {
		s.files++
	}
	if e.kind == kindFile {
		s.bytes += uint64(max(0, e.size))
	}
}

// file starts the content of a file; its bytes are written to s.data next.
func (s *summer) file(e *entry, pieces []piece) {
	b := appendString(s.buf[:0], e.path)
	b = binary.AppendVarint(b, e.size)
	b = binary.AppendUvarint(b, uint64(len(pieces)))
	for _, p := range pieces {
		b = binary.AppendVarint(binary.AppendVarint(b, p.off), p.len)
	}
	s.data.Write(b)
	s.buf = b
}

func (s *summer) sum() Sum {
	h := sha256.New()
	h.Write([]byte(sumTag))
	h.Write(s.meta.Sum(nil))
	h.Write(s.data.Sum(nil))
	return Sum{Digest: hex.EncodeToString(h.Sum(nil)), Files: s.files, Bytes: s.bytes}
}

func appendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// appendTo writes the entry as it is in the sum. Every part has its length or
// a fixed form, so two different entries never give the same bytes.
func (e *entry) appendTo(b []byte) []byte {
	b = append(b, byte(e.kind))
	b = appendString(b, e.path)
	b = appendString(b, e.target)
	if e.kind == kindHardLink {
		return b // the rest is that of the file it is another name of
	}
	b = binary.AppendUvarint(b, uint64(e.mode))
	b = binary.AppendUvarint(b, uint64(e.uid))
	b = binary.AppendUvarint(b, uint64(e.gid))
	b = binary.AppendVarint(b, e.size)
	b = binary.AppendVarint(b, e.mtime.Unix())
	b = binary.AppendUvarint(b, uint64(e.mtime.Nanosecond()))
	b = binary.AppendUvarint(b, uint64(len(e.xattrs)))
	for _, x := range e.xattrs {
		b = appendString(appendString(b, x.name), x.value)
	}
	return b
}

// full says whether err means that the disk, or the volume's limit, is full.
func full(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
