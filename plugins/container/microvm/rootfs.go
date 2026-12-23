package microvm

import (
	"archive/tar"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// The image as a disk: one read-only ext4 file per image, made once and shared
// by all VMs that run it. The layers are put together in a folder by
// containerd's own code, as for a container, and written into a file by a
// library that needs no mount, no loop device and no program of the host.
//
// ext4 and not erofs, which containerd offers for this: every kernel and every
// tool can read it, and making an erofs needs mkfs.erofs on the machine.

// rootFormat is part of a file's name: a new way of writing them makes new files.
const rootFormat = "v1"

type rootfs struct {
	dir   string   // <StateDir>/images
	locks sync.Map // a chan struct{} per image, held by the one who makes its disk
	free  func(path string) (uint64, bool)

	cleared atomic.Uint64 // bytes that sweep has deleted
}

// lock is held by the one who makes, picks or deletes the image's disk.
func (r *rootfs) lock(key string) chan struct{} {
	l, _ := r.locks.LoadOrStore(key, make(chan struct{}, 1))
	return l.(chan struct{}) //nolint:forcetypeassert // stored above
}

// budget is what an image may still take while it is unpacked.
type budget struct {
	stream int64 // of the layers' own bytes
	bytes  int64 // of the files, holes included: they are written out
	files  int64 // and folders, those that no entry names included
	last   string
}

// charge counts one entry before it is made.
func (b *budget) charge(h *tar.Header) error {
	// An entry can make every folder on its path. Those it shares with the entry before it are there.
	name := strings.Trim(filepath.ToSlash(filepath.Clean(h.Name)), "/")
	parts, i := strings.Split(name, "/"), 0
	for j, p := range strings.Split(b.last, "/") {
		if j >= len(parts)-1 || p != parts[j] {
			break
		}
		i++
	}
	b.last = name
	n := len(parts) - i
	if h.Typeflag == tar.TypeSymlink { // and every folder on the link's, once something is put behind it
		n += strings.Count(h.Linkname, "/")
	}
	if b.files -= int64(n); b.files < 0 {
		return errTooMany
	}
	if b.bytes -= 512 + h.Size; b.bytes < 0 {
		return errTooBig
	}
	return nil
}

// layer is a readable, still compressed layer.
type layer func(ctx context.Context) (io.ReadCloser, error)

// path is where the disk of an image is, or would be. The image's config names
// its layers by content: two references to one image share a disk.
func (r *rootfs) path(ctx context.Context, img containerd.Image) (string, error) {
	m, err := images.Manifest(ctx, img.ContentStore(), img.Target(), img.Platform())
	if err != nil {
		return "", fmt.Errorf("read the image's manifest: %w", err)
	}
	return r.file(m.Config.Digest.Encoded()), nil
}

func (r *rootfs) file(key string) string { return filepath.Join(r.dir, key+"-"+rootFormat+".ext4") }

// ensure returns the disk of an image, making it when there is none.
func (r *rootfs) ensure(ctx context.Context, img containerd.Image, maxBytes, maxFiles int64, log func(string)) (string, error) {
	cs := img.ContentStore()
	m, err := images.Manifest(ctx, cs, img.Target(), img.Platform())
	if err != nil {
		return "", fmt.Errorf("read the image's manifest: %w", err)
	}
	var layers []layer
	var packed int64
	for _, d := range m.Layers {
		packed += d.Size
		layers = append(layers, func(ctx context.Context) (io.ReadCloser, error) { return openLayer(ctx, cs, d) })
	}
	return r.make(ctx, m.Config.Digest.Encoded(), layers, packed, maxBytes, maxFiles, log)
}

func openLayer(ctx context.Context, cs content.Store, d ocispec.Descriptor) (io.ReadCloser, error) {
	ra, err := cs.ReaderAt(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("read layer %s: %w. Its copy on this machine is damaged. Turn off the services that use this image, run `sudo kild agent images prune --min-age 1s` and deploy again, which fetches it new", d.Digest, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(ra, 0, ra.Size()), ra}, nil
}

func (r *rootfs) make(ctx context.Context, key string, layers []layer, packed, maxBytes, maxFiles int64, log func(string)) (_ string, err error) {
	lock := r.lock(key)
	select {
	case lock <- struct{}{}:
	default:
		log("waiting for another start to finish making this image's disk")
		select {
		case lock <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() { <-lock }()
	out := r.file(key)
	if _, err := os.Stat(out); err == nil {
		now := time.Now()
		_ = os.Chtimes(out, now, now) // when it was last used, for sweep
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	begun := time.Now()
	log("making a disk of the image for its VMs. This happens once per image")
	tmp, err := os.MkdirTemp(r.dir, tmpPrefix)
	if err != nil {
		return "", r.explain(err, 0, packed)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	files, disk := filepath.Join(tmp, "files"), filepath.Join(tmp, "disk")
	if err := os.Mkdir(files, 0o755); err != nil { //nolint:gosec // it becomes the image's root; its parent is private
		return "", r.explain(err, 0, packed)
	}
	left := &budget{stream: maxBytes, bytes: maxBytes, files: maxFiles}
	for i, open := range layers {
		if err := applyLayer(ctx, files, open, left); err != nil {
			return "", r.explain(fmt.Errorf("unpack layer %d of %d: %w", i+1, len(layers), err), maxBytes-left.bytes, packed)
		}
	}
	size, err := writeDisk(ctx, files, disk, maxBytes)
	if err != nil {
		return "", r.explain(fmt.Errorf("write the disk: %w", err), maxBytes-left.bytes, packed)
	}
	if err := os.Rename(disk, out); err != nil {
		return "", r.explain(err, 0, packed)
	}
	log(fmt.Sprintf("the image's disk is ready (%s, %s)", sizeText(uint64(max(0, size))), time.Since(begun).Round(time.Millisecond)))
	return out, nil
}

const tmpPrefix = "making-"

var (
	errTooBig  = errors.New("it is larger than the limit")
	errTooMany = errors.New("it has more files than the limit")
)

// limited stops a layer that unpacks to more than what is left.
type limited struct {
	r    io.Reader
	left *int64
}

func (l limited) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if *l.left -= int64(n); *l.left < 0 {
		return n, errTooBig
	}
	return n, err
}

func applyLayer(ctx context.Context, to string, open layer, left *budget) (err error) {
	rc, err := open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	d, err := compression.DecompressStream(rc)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	r := limited{d, &left.stream}
	// An entry's size is counted too, not only the bytes that arrive: a few of them can stand for a file that is one large hole.
	if _, err := archive.Apply(ctx, to, r, archive.WithFilter(func(h *tar.Header) (bool, error) { return true, left.charge(h) })); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, r) // what follows the archive's end belongs to the layer
	return err
}

// writeDisk writes the folder's content as an ext4.
func writeDisk(ctx context.Context, from, to string, maxBytes int64) (int64, error) {
	f, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o444) //nolint:gosec // many VMs' users read it, through their jails; the folder is private
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	files := archive.Diff(ctx, "", from)
	defer func() { _ = files.Close() }()
	all := withXattrs(from, files)
	defer func() { _ = all.Close() }()
	if err := tar2ext4.ConvertTarToExt4(all, f, tar2ext4.InlineData, tar2ext4.MaximumDiskSize(2*maxBytes)); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil { // renamed next: a power cut must not leave a half-written one under its final name
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), f.Close()
}

const paxXattr = "SCHILY.xattr."

// withXattrs adds to an archive of the folder from the extended attributes that
// containerd leaves out of it: it keeps file capabilities only.
func withXattrs(from string, r io.Reader) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(addXattrs(from, tar.NewReader(r), tar.NewWriter(pw))) }()
	return pr
}

func addXattrs(from string, in *tar.Reader, out *tar.Writer) error {
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return out.Close()
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeLink { // a second name of a file that had its turn
			xs, err := readXattrs(filepath.Join(from, filepath.FromSlash(h.Name)))
			if err != nil {
				return fmt.Errorf("%s: %w", h.Name, err)
			}
			for k, v := range xs {
				switch {
				case strings.HasPrefix(k, "system.posix_acl_"):
					if v, err = diskACL(v); err != nil {
						return fmt.Errorf("%s: its access list: %w", h.Name, err)
					}
				case !strings.HasPrefix(k, "user.") && k != "security.capability": // this machine's (SELinux's labels, overlayfs' marks)
					continue
				}
				if h.PAXRecords == nil {
					h.PAXRecords = map[string]string{}
				}
				h.PAXRecords[paxXattr+k] = string(v)
			}
		}
		h.Format = tar.FormatPAX
		if err := out.WriteHeader(h); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
		if _, err := io.Copy(out, in); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
	}
}

// diskACL turns an access list as system calls carry it (version 2, 8 bytes per
// entry: linux/posix_acl_xattr.h) into the one ext4 keeps (version 1, an id only
// where there is one: fs/ext4/acl.h). In the other form the kernel refuses every
// access to the file.
func diskACL(b []byte) ([]byte, error) {
	const user, group = 0x02, 0x08 // ACL_USER, ACL_GROUP: the entries with an id
	if len(b) < 4 || (len(b)-4)%8 != 0 || binary.LittleEndian.Uint32(b) != 2 {
		return nil, errors.New("it has a form this release does not know")
	}
	out := binary.LittleEndian.AppendUint32(nil, 1)
	for e := b[4:]; len(e) > 0; e = e[8:] {
		n := 4
		if tag := binary.LittleEndian.Uint16(e); tag == user || tag == group {
			n = 8
		}
		out = append(out, e[:n]...)
	}
	return out, nil
}

// diskFull: some of the code in between keeps an error's text only.
func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(strings.ToLower(err.Error()), "no space left") // Firecracker writes it with a capital
}

func (r *rootfs) explain(err error, unpacked, packed int64) error {
	switch {
	case diskFull(err):
		free := ""
		if n, ok := r.free(r.dir); ok {
			free = fmt.Sprintf(", %s are free now", sizeText(n))
		}
		return fmt.Errorf("the disk is full: this image's disk could not be made in %s (%s compressed, %s unpacked so far%s; making it takes about twice the unpacked size for a moment). What was written is removed again. "+
			"Free space (sudo kild agent images prune --min-age 1s removes the images nothing uses) or make the disk larger, then deploy again: %w", r.dir, sizeText(uint64(max(0, packed))), sizeText(uint64(max(0, unpacked))), free, err)
	case errors.Is(err, errTooBig):
		return fmt.Errorf("this image unpacks to more than the limit for microVMs. Use a smaller image, or raise Largest image (maxImageGiB) in %s", settingsAt)
	case errors.Is(err, errTooMany):
		return fmt.Errorf("this image has more files than the limit for microVMs. Use a smaller image, or raise Most files of an image (maxImageFiles) in %s", settingsAt)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return fmt.Errorf("this image's disk could not be made: %w", err)
}

// sweep removes what a killed process left half made, and the disks no VM uses that were not used for keep. It returns what those took.
func (r *rootfs) sweep(inUse map[string]bool, keep time.Duration, all bool) (freed uint64) {
	es, _ := os.ReadDir(r.dir)
	for _, e := range es {
		p := filepath.Join(r.dir, e.Name())
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			if all { // at the start of the component, when nothing is being made
				_ = os.RemoveAll(p)
			}
			continue
		}
		if !inUse[p] && strings.HasSuffix(e.Name(), ".ext4") && names(p) < 2 { // more: snapshots have it too, and VMs that came from one
			freed += r.drop(p, keep)
		}
	}
	r.cleared.Add(freed)
	return freed
}

// drop deletes the disk p if it was not used for keep. One that a start is picking this moment stays.
func (r *rootfs) drop(p string, keep time.Duration) uint64 {
	key, _, _ := strings.Cut(filepath.Base(p), "-")
	lock := r.lock(key)
	select {
	case lock <- struct{}{}:
	default:
		return 0
	}
	defer func() { <-lock }()
	fi, err := os.Stat(p)
	if err != nil || time.Since(fi.ModTime()) <= keep || os.Remove(p) != nil {
		return 0
	}
	return uint64(max(0, fi.Size())) //nolint:gosec // a file's size
}

// sizeText is a size for people.
func sizeText(n uint64) string {
	for _, u := range []struct {
		at   uint64
		name string
	}{{1 << 40, "TiB"}, {1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if n >= u.at {
			return fmt.Sprintf("%.1f %s", float64(n)/float64(u.at), u.name)
		}
	}
	return fmt.Sprintf("%d B", n)
}
