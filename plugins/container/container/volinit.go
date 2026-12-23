package container

// Volume initialisation (D71, capabilities.volume_init): a writable volume
// that was never initialised is prepared once, before the first start that
// mounts it, while it is still empty. This is Docker's volume copy-up ("a new
// volume mounted over a directory that exists in the image gets that
// directory's contents, owner and mode": docs.docker.com/engine/storage/volumes,
// "Populate a volume using a container"); where the image has nothing at the
// mount path the volume's root goes to the workload's user, which Docker does
// not do and Kubernetes covers with fsGroup and Railway with RAILWAY_RUN_UID.
// Like fsGroupChangePolicy: OnRootMismatch, nothing is walked again later: a
// record next to the volume (init.json) says it is done, and a volume that
// already holds data is only recorded, never changed. Existing root-owned
// volumes are fixed on request (kild.volume.v1 SetOwner, "Fix volume
// permissions"). Podman's `:U` mount option chowns on every start instead;
// its `idmap` option is what the user namespace remap does here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/dustin/go-humanize"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

const (
	initFile    = "init.json" // <volumeRoot>/<id>/init.json, next to v/dir's meta.json and data/
	initCopying = "copying"   // a fill started: everything in data/ is ours, so it may be redone
	initDone    = "done"
)

// initRecord is init.json.
type initRecord struct {
	State   string `json:"state"`
	AtMs    int64  `json:"atMs"`
	Image   string `json:"image,omitempty"`
	Path    string `json:"path,omitempty"`    // the mount path it was initialised for
	Outcome string `json:"outcome,omitempty"` // copied | owned | had-data
	Owner   string `json:"owner,omitempty"`   // host uid:gid its root was given
}

func initRecordPath(volRoot, id string) string { return filepath.Join(volRoot, id, initFile) }

// readInit reads a volume's record; nil without one.
func readInit(p string) (*initRecord, error) {
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r initRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged (%w). If the volume already holds the service's data, write {\"state\":\"done\"} into it; "+
			"if it is empty, delete it and the next start initialises the volume again", p, err)
	}
	return &r, nil
}

// writeInit replaces the record atomically and durably: a crash leaves the old or the new one.
func writeInit(p string, r *initRecord) error {
	r.AtMs = time.Now().UnixMilli()
	data, _ := json.Marshal(r)
	return WriteDurable(p, data)
}

// WriteDurable replaces a file so that a power cut leaves the old one or all of the new one.
func WriteDurable(p string, data []byte) error {
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(p)); err == nil {
		_ = d.Sync() // not every filesystem can
		_ = d.Close()
	}
	return nil
}

// volumeEmpty: nothing in the volume but a filesystem's lost+found.
func volumeEmpty(data string) (bool, error) {
	f, err := os.Open(data)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	return len(names) == 0 || len(names) == 1 && names[0] == "lost+found", nil
}

// parseOwner reads Mount.owner: "uid" (the group is then the same number) or "uid:gid".
func parseOwner(s string) (uid, gid uint32, hasGid bool, err error) {
	u, g, hasGid := strings.Cut(s, ":")
	a, err := strconv.ParseUint(u, 10, 32)
	if err == nil && hasGid {
		var b uint64
		b, err = strconv.ParseUint(g, 10, 32)
		gid = uint32(b) //nolint:gosec // ParseUint bounds it to 32 bits
	}
	if err != nil || a == 1<<32-1 || hasGid && gid == 1<<32-1 {
		return 0, 0, false, fmt.Errorf("volume owner %q must be numeric: uid or uid:gid, like 1000 or 1000:1000", s)
	}
	return uint32(a), gid, hasGid, nil //nolint:gosec // ParseUint bounds it to 32 bits
}

func isNotDir(err error) bool { return errors.Is(err, syscall.ENOTDIR) }

// fillJob initialises one empty volume from an image's root filesystem.
type fillJob struct {
	image    *os.Root // the image's root filesystem, read-only
	path     string   // the mount path
	data     string   // the volume's data directory
	noCopy   bool     // Mount.no_copy
	user     [2]uint32
	owner    string                 // Mount.owner; "" none
	mapID    func(id uint32) uint32 // container ID → host ID (the user namespace remap)
	maxBytes int64                  // 0: no limit
	every    time.Duration          // progress interval; 0: none
	progress func(done, total, bytes, size int64)
}

type fillResult struct {
	copied       bool // the image had the path and it was copied
	files, bytes int64
	skipped      int64 // devices, FIFOs and sockets: not copied
	uid, gid     uint32
}

var errTooBig = errors.New("too big")

// fill copies the image's files at the mount path into the volume (or, when
// the image has none there, gives the volume's root to the user), keeping
// each entry's mode and owner. Safe to run again after a crash: existing
// files are overwritten and nothing else is removed. Both sides are opened as
// os.Root, so no symbolic link (in the image or the volume) can lead a read
// or a write outside them; links are copied as links and changed with lchown.
// shortcut: hard links in the image become separate copies and extended
// attributes (file capabilities, ACLs) are not copied; copy them if an image
// needs them.
func fill(ctx context.Context, j fillJob) (fillResult, error) {
	var res fillResult
	ov := [2]uint32{}
	override := j.owner != ""
	if override {
		u, g, hasGid, err := parseOwner(j.owner)
		if err != nil {
			return res, err
		}
		if !hasGid {
			g = u
		}
		ov = [2]uint32{u, g}
	}
	target := func(uid, gid uint32) (uint32, uint32) {
		if override {
			uid, gid = ov[0], ov[1]
		}
		return j.mapID(uid), j.mapID(gid)
	}
	dst, err := os.OpenRoot(j.data)
	if err != nil {
		return res, err
	}
	defer func() { _ = dst.Close() }()

	rel, err := resolveIn(j.image, j.path) // follows links inside the image, as the mount itself does
	var st fs.FileInfo
	if err == nil {
		st, err = j.image.Stat(rel)
	}
	if err != nil || !st.IsDir() || j.noCopy {
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !isNotDir(err) {
			return res, fmt.Errorf("look up %s in the image: %w", j.path, err)
		}
		res.uid, res.gid = target(j.user[0], j.user[1])
		return res, lchownAt(dst, ".", res.uid, res.gid)
	}
	src, err := j.image.OpenRoot(rel)
	if err != nil {
		return res, fmt.Errorf("open %s in the image: %w", j.path, err)
	}
	defer func() { _ = src.Close() }()

	var total, size int64
	err = fs.WalkDir(src.FS(), ".", func(_ string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		total++
		if de.Type().IsRegular() {
			if info, err := de.Info(); err == nil {
				size += info.Size()
			}
		}
		if j.maxBytes > 0 && size > j.maxBytes {
			return errTooBig
		}
		return ctx.Err()
	})
	if errors.Is(err, errTooBig) {
		return res, fmt.Errorf("the image holds more than %s at %s, above the copy limit (copyUpMaxMiB in the c/container settings). "+
			"Raise copyUpMaxMiB, or turn volumes.copy_up off for this project (Settings → Config): the volume then starts empty, owned by the workload's user",
			humanize.IBytes(uint64(j.maxBytes)), j.path) //nolint:gosec // positive
	}
	if err != nil {
		return res, fmt.Errorf("read %s in the image: %w", j.path, err)
	}

	type dirFix struct {
		name     string
		mode     fs.FileMode
		uid, gid uint32
	}
	var dirs []dirFix // owners and modes last, deepest first: a read-only directory must still take its files
	last := time.Now()
	err = fs.WalkDir(src.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := src.Lstat(p)
		if err != nil {
			return err
		}
		su, sg := ownerOf(info)
		uid, gid := target(su, sg)
		mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		switch t := info.Mode(); {
		case p == ".":
			dirs = append(dirs, dirFix{p, mode, uid, gid})
		case t.IsDir():
			if err := dst.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			dirs = append(dirs, dirFix{p, mode, uid, gid})
		case t.IsRegular():
			n, err := copyIn(src, dst, p)
			if err != nil {
				return err
			}
			res.bytes += n
			if err := lchownAt(dst, p, uid, gid); err != nil {
				return err
			}
			if err := dst.Chmod(p, mode); err != nil { // after chown, which clears set-ID bits
				return err
			}
			_ = dst.Chtimes(p, info.ModTime(), info.ModTime())
		case t&fs.ModeSymlink != 0:
			to, err := src.Readlink(p)
			if err != nil {
				return err
			}
			if err := dst.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) { // an earlier, cut-short run
				return err
			}
			if err := dst.Symlink(to, p); err != nil {
				return err
			}
			if err := lchownAt(dst, p, uid, gid); err != nil {
				return err
			}
		default: // devices, FIFOs, sockets: never data a volume needs
			res.skipped++
			return nil
		}
		res.files++
		if j.every > 0 && j.progress != nil && time.Since(last) >= j.every {
			last = time.Now()
			j.progress(res.files, total, res.bytes, size)
		}
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("copy %s from the image into the volume: %w", j.path, err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := lchownAt(dst, d.name, d.uid, d.gid); err != nil {
			return res, err
		}
		if err := dst.Chmod(d.name, d.mode); err != nil {
			return res, err
		}
	}
	res.copied, res.uid, res.gid = true, dirs[0].uid, dirs[0].gid
	return res, nil
}

// maxLinks is how many symbolic links one lookup follows, as Linux's MAXSYMLINKS.
const maxLinks = 40

// resolveIn resolves p inside the image the way a container runtime resolves
// a mount target (runc via github.com/cyphar/filepath-securejoin): a symbolic
// link's absolute target starts again at the image's root and ".." stops at
// it, so the result never leaves the root. os.Root alone refuses an absolute
// link (the official Mastodon image links /mastodon to /opt/mastodon). It
// returns the path relative to the root, with no links left in it.
func resolveIn(root *os.Root, p string) (string, error) {
	var done []string
	todo := strings.Split(p, "/")
	for links := 0; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(done) > 0 {
				done = done[:len(done)-1]
			}
			continue
		}
		cur := path.Join(append(done, c)...)
		fi, err := root.Lstat(cur)
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			done = append(done, c)
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("%s: more than %d symbolic links to follow (a link loop in the image?)", p, maxLinks)
		}
		to, err := root.Readlink(cur)
		if err != nil {
			return "", err
		}
		if to = filepath.ToSlash(to); path.IsAbs(to) {
			done = done[:0]
		}
		todo = append(strings.Split(to, "/"), todo...)
	}
	return path.Join(append([]string{"."}, done...)...), nil
}

func copyIn(src, dst *os.Root, name string) (int64, error) {
	in, err := src.Open(name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()
	out, err := dst.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// volumeLocks serialises initialisation per volume within this process
// (the lease already keeps other workloads off it).
var volumeLocks sync.Map

func volumeLock(id string) *sync.Mutex {
	mu, _ := volumeLocks.LoadOrStore(id, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// initNote is the deploy-log line for an initialised volume.
func initNote(name, mountPath string, r fillResult) string {
	if !r.copied {
		return fmt.Sprintf("volume %s: new and empty; gave it to the workload's user (%d:%d on this host) so it can write %s", name, r.uid, r.gid, mountPath)
	}
	s := fmt.Sprintf("volume %s: new; copied the image's %s into it (%d files, %s) with their owners and modes", name, mountPath, r.files, humanize.IBytes(uint64(r.bytes))) //nolint:gosec // positive
	if r.skipped > 0 {
		s += fmt.Sprintf("; skipped %d devices, FIFOs or sockets", r.skipped)
	}
	return s
}

// initVolumes initialises o's writable volumes that never were (see the top
// of this file), after the container exists (its user resolved) and before
// its task starts. A volume with data and no record is recorded as done
// without being touched: it was made before volume initialisation, or
// restored, cloned or filled through the file browser.
func (b *backend) initVolumes(ctx context.Context, cl *containerd.Client, c Config, o *op, ref string, img containerd.Image, user [2]uint32, idr *idRange) error {
	type todo struct {
		m         *containerv1.Mount
		rec, data string
	}
	var work []todo
	for _, m := range o.spec.Mounts {
		if m.ReadOnly { // never written: whoever mounts it writable initialises it
			continue
		}
		root := volumeRootFor(c, m.VolumeId)
		rp, data := initRecordPath(root, m.VolumeId), dir.DataPath(root, m.VolumeId)
		rec, err := readInit(rp)
		if err != nil {
			return fmt.Errorf("volume %s: %w", volName(m), err)
		}
		switch {
		case rec != nil && rec.State == initDone:
			continue
		case rec == nil:
			empty, err := volumeEmpty(data)
			if err != nil {
				return fmt.Errorf("volume %s: %w", volName(m), err)
			}
			if !empty {
				if err := writeInit(rp, &initRecord{State: initDone, Path: m.Path, Outcome: "had-data"}); err != nil {
					return fmt.Errorf("volume %s: record it as initialised: %w", volName(m), err)
				}
				continue
			}
		}
		work = append(work, todo{m, rp, data})
	}
	if len(work) == 0 {
		return nil
	}
	mapID := func(id uint32) uint32 { return id }
	if idr != nil {
		mapID = func(id uint32) uint32 { v, _ := shiftID(id, idr.Base, c.IDBase); return v }
	}
	err := withImageRoot(ctx, cl, c.Snapshotter, img, func(rootfs string) error {
		image, err := os.OpenRoot(rootfs)
		if err != nil {
			return err
		}
		defer func() { _ = image.Close() }()
		for _, w := range work {
			if err := b.initOne(ctx, c, o, ref, image, user, mapID, w.m, w.rec, w.data); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("prepare the service's new volume (copy the image's files into it, or give it to the workload's user): %w. "+
			"Nothing ran yet and the next start tries again; to skip copying turn volumes.copy_up off (Settings → Config)", err)
	}
	return nil
}

func (b *backend) initOne(ctx context.Context, c Config, o *op, ref string, image *os.Root, user [2]uint32, mapID func(uint32) uint32, m *containerv1.Mount, rp, data string) error {
	mu := volumeLock(m.VolumeId)
	mu.Lock()
	defer mu.Unlock()
	if rec, err := readInit(rp); err == nil && rec != nil && rec.State == initDone { // another start got here first
		return nil
	}
	if err := writeInit(rp, &initRecord{State: initCopying, Image: ref, Path: m.Path}); err != nil {
		return fmt.Errorf("volume %s: %w", volName(m), err)
	}
	r, err := fill(ctx, fillJob{image: image, path: m.Path, data: data, noCopy: m.NoCopy, user: user, owner: m.Owner, mapID: mapID,
		maxBytes: int64(c.CopyUpMaxMiB) << 20, every: time.Duration(c.PrepareProgressMs) * time.Millisecond,
		progress: func(done, total, bytes, size int64) {
			b.sysLog(o.handle, fmt.Sprintf("volume %s: still copying the image's %s (%d of %d files, %s of %s)", volName(m), m.Path, done, total,
				humanize.IBytes(uint64(bytes)), humanize.IBytes(uint64(size)))) //nolint:gosec // positive
		}})
	if err != nil {
		return fmt.Errorf("volume %s: %w", volName(m), err)
	}
	outcome := "owned"
	if r.copied {
		outcome = "copied"
	}
	if err := writeInit(rp, &initRecord{State: initDone, Image: ref, Path: m.Path, Outcome: outcome, Owner: fmt.Sprintf("%d:%d", r.uid, r.gid)}); err != nil {
		return fmt.Errorf("volume %s: %w", volName(m), err)
	}
	b.sysLog(o.handle, initNote(volName(m), m.Path, r))
	return nil
}

func volName(m *containerv1.Mount) string {
	if m.Name != "" {
		return m.Name
	}
	return m.VolumeId
}
