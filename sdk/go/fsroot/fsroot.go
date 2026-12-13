// Package fsroot serves the kild.files.v1 calls (list, stat, read, write,
// make directory, rename, remove, chmod) against a directory tree, for the
// container backends (a workload's root) and the volume drivers (a volume's
// data directory).
//
// Everything goes through an *os.Root, so no path, ".." or symlink reaches
// outside the tree. os.Root refuses absolute symlinks; a container image is
// full of them (/etc/localtime, /var/run), so Resolve walks the path itself
// and re-roots absolute targets at the tree's root, as a chroot would.
//
//	open := func(ctx context.Context, target string) (*fsroot.Tree, error) {
//		return fsroot.Open(dirFor(target), fsroot.Options{})
//	}
//	func (d *driver) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
//		return fsroot.Files(ctx, open, req)
//	}
package fsroot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// Options tune a Tree.
type Options struct {
	// Special lists absolute paths whose trees are listed but never opened
	// (WorkloadSpecial for a container's /proc, /sys and /dev).
	Special []string
	// ListLimit caps one listing when the request names none (default 10000).
	ListLimit int
	// ChunkSize is the size of ReadFile messages (default 64 KiB).
	ChunkSize int
}

// WorkloadSpecial are the trees of a workload's root that are never opened.
var WorkloadSpecial = []string{"/proc", "/sys", "/dev"}

// Tree is one opened directory tree.
type Tree struct {
	r   *os.Root
	opt Options
}

// Open opens dir as a Tree. Close it after the call.
func Open(dir string, opt Options) (*Tree, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, Err(err)
	}
	if opt.ListLimit <= 0 {
		opt.ListLimit = 10000
	}
	if opt.ChunkSize <= 0 {
		opt.ChunkSize = 64 << 10
	}
	return &Tree{r: r, opt: opt}, nil
}

// Close releases the tree.
func (t *Tree) Close() error { return t.r.Close() }

// Opener finds the tree of a target (a workload handle, a volume id).
type Opener func(ctx context.Context, target string) (*Tree, error)

// Files serves kild.files.v1 Files.
func Files(ctx context.Context, open Opener, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	t, err := open(ctx, req.Msg.Target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.Close() }()
	res, err := t.Do(req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// ReadFile serves kild.files.v1 ReadFile.
func ReadFile(ctx context.Context, open Opener, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	t, err := open(ctx, req.Msg.Target)
	if err != nil {
		return err
	}
	defer func() { _ = t.Close() }()
	return t.Read(ctx, req.Msg, stream.Send)
}

// WriteFile serves kild.files.v1 WriteFile.
func WriteFile(ctx context.Context, open Opener, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("WriteFile needs a start message first"))
	}
	start := stream.Msg().GetStart()
	if start == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first WriteFile message must be start"))
	}
	t, err := open(ctx, start.Target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.Close() }()
	info, err := t.Write(start, func() ([]byte, error) {
		if !stream.Receive() {
			if err := stream.Err(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return stream.Msg().GetData(), nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&filesv1.WriteFileResponse{Info: info}), nil
}

// Clean turns a request path into the absolute, cleaned form ("/a/b").
func Clean(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("the path contains a NUL byte"))
	}
	return path.Clean("/" + p), nil
}

// rel is the os.Root name of a cleaned absolute path.
func rel(abs string) string {
	if abs == "/" {
		return "."
	}
	return abs[1:]
}

func (t *Tree) special(abs string) bool {
	for _, s := range t.opt.Special {
		if abs == s || strings.HasPrefix(abs, s+"/") {
			return true
		}
	}
	return false
}

func (t *Tree) refuseSpecial(abs string) error {
	if t.special(abs) {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is a kernel or device tree: it is listed but never opened", abs))
	}
	return nil
}

// Resolve follows the symlinks of p (all of them, or all but the last
// component when keepLast is set), re-rooting absolute targets at the tree's
// root. The result holds no symlink outside its last component.
func (t *Tree) Resolve(p string, keepLast bool) (string, error) {
	abs, err := Clean(p)
	if err != nil {
		return "", err
	}
	parts := strings.Split(strings.TrimPrefix(abs, "/"), "/")
	if abs == "/" {
		parts = nil
	}
	cur := "/"
	for hops := 0; len(parts) > 0; {
		name := parts[0]
		parts = parts[1:]
		next := path.Join(cur, name)
		if keepLast && len(parts) == 0 {
			return next, nil
		}
		fi, err := t.r.Lstat(rel(next))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // the rest cannot hold links that exist
				return path.Join(append([]string{next}, parts...)...), nil
			}
			return "", Err(err)
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: too many levels of symbolic links", abs))
		}
		target, err := t.r.Readlink(rel(next))
		if err != nil {
			return "", Err(err)
		}
		if !path.IsAbs(target) {
			target = path.Join(cur, target)
		}
		rest := strings.Split(strings.TrimPrefix(path.Clean(target), "/"), "/")
		if path.Clean(target) == "/" {
			rest = nil
		}
		parts = append(rest, parts...)
		cur = "/"
	}
	return cur, nil
}

// Do runs one Files operation.
func (t *Tree) Do(req *filesv1.FilesRequest) (*filesv1.FilesResponse, error) {
	switch op := req.Op.(type) {
	case *filesv1.FilesRequest_List:
		return t.list(op.List)
	case *filesv1.FilesRequest_Stat:
		p, err := t.Resolve(op.Stat.Path, false)
		if err != nil {
			return nil, err
		}
		info, err := t.info(p, path.Base(must(Clean(op.Stat.Path))))
		if err != nil {
			return nil, err
		}
		return &filesv1.FilesResponse{Info: info}, nil
	case *filesv1.FilesRequest_Mkdir:
		return t.mkdir(op.Mkdir)
	case *filesv1.FilesRequest_Rename:
		return t.rename(op.Rename)
	case *filesv1.FilesRequest_Remove:
		return nil, t.remove(op.Remove)
	case *filesv1.FilesRequest_Chmod:
		p, err := t.Resolve(op.Chmod.Path, false)
		if err != nil {
			return nil, err
		}
		if err := t.refuseSpecial(p); err != nil {
			return nil, err
		}
		if err := t.r.Chmod(rel(p), fs.FileMode(op.Chmod.Mode&0o7777)); err != nil {
			return nil, Err(err)
		}
		info, err := t.info(p, path.Base(p))
		return &filesv1.FilesResponse{Info: info}, err
	}
	return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("FilesRequest needs an op: list, stat, mkdir, rename, remove or chmod"))
}

func must(s string, _ error) string { return s }

func (t *Tree) list(op *filesv1.ListOp) (*filesv1.FilesResponse, error) {
	p, err := t.Resolve(op.Path, false)
	if err != nil {
		return nil, err
	}
	if err := t.refuseSpecial(p); err != nil {
		return nil, err
	}
	f, err := t.r.Open(rel(p))
	if err != nil {
		return nil, Err(err)
	}
	defer func() { _ = f.Close() }()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, Err(err)
	}
	limit := t.opt.ListLimit
	if op.Limit > 0 {
		limit = min(int(op.Limit), limit)
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	res := &filesv1.FilesResponse{Entries: make([]*filesv1.FileInfo, 0, min(len(ents), limit))}
	for _, e := range ents {
		if len(res.Entries) >= limit {
			res.Truncated = true
			break
		}
		child := path.Join(p, e.Name())
		info, err := t.lstatInfo(child)
		if err != nil {
			continue // vanished while listing
		}
		res.Entries = append(res.Entries, info)
	}
	return res, nil
}

// lstatInfo describes a path without following a final symlink, but says
// whether the link leads to a directory (so a browser can open it).
func (t *Tree) lstatInfo(p string) (*filesv1.FileInfo, error) {
	fi, err := t.r.Lstat(rel(p))
	if err != nil {
		return nil, Err(err)
	}
	info := toInfo(fi)
	info.Name = path.Base(p)
	if fi.Mode()&fs.ModeSymlink != 0 {
		info.IsLink = true
		info.LinkTarget, _ = t.r.Readlink(rel(p))
		if rp, err := t.Resolve(p, false); err == nil {
			if st, err := t.r.Stat(rel(rp)); err == nil {
				info.IsDir = st.IsDir()
			}
		}
	}
	if t.special(p) {
		info.Special = true
	}
	return info, nil
}

func (t *Tree) info(resolved, name string) (*filesv1.FileInfo, error) {
	fi, err := t.r.Stat(rel(resolved))
	if err != nil {
		return nil, Err(err)
	}
	info := toInfo(fi)
	info.Name = name
	if t.special(resolved) {
		info.Special = true
	}
	return info, nil
}

func toInfo(fi fs.FileInfo) *filesv1.FileInfo {
	m := fi.Mode()
	info := &filesv1.FileInfo{
		Name: fi.Name(), Size: uint64(max(fi.Size(), 0)), Mode: uint32(m.Perm()), ModifiedMs: fi.ModTime().UnixMilli(), //nolint:gosec // non-negative
		IsDir: m.IsDir(), IsLink: m&fs.ModeSymlink != 0,
		Special: m&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeIrregular) != 0,
	}
	if m&fs.ModeSetuid != 0 {
		info.Mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		info.Mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		info.Mode |= 0o1000
	}
	info.Uid, info.Gid = owner(fi)
	return info
}

// inherit gives a path its parent directory's owner when the process can
// change owners (root, as the agent's components run).
func (t *Tree) inherit(p string) {
	if !canChown() {
		return
	}
	parent, err := t.r.Stat(rel(path.Dir(p)))
	if err != nil {
		return
	}
	uid, gid := owner(parent)
	_ = t.r.Lchown(rel(p), int(uid), int(gid))
}

func (t *Tree) mkdir(op *filesv1.MkdirOp) (*filesv1.FilesResponse, error) {
	p, err := t.Resolve(op.Path, true)
	if err != nil {
		return nil, err
	}
	if err := t.refuseSpecial(p); err != nil {
		return nil, err
	}
	if p == "/" {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("the root always exists"))
	}
	mode := fs.FileMode(op.Mode & 0o7777)
	if mode == 0 {
		mode = 0o755
	}
	if !op.Parents {
		parent, err := t.Resolve(path.Dir(p), false)
		if err != nil {
			return nil, err
		}
		p = path.Join(parent, path.Base(p))
		if err := t.r.Mkdir(rel(p), mode); err != nil {
			return nil, Err(err)
		}
		t.inherit(p)
	} else {
		// Create one component at a time so each new directory inherits its owner.
		cur := "/"
		for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
			next, err := t.Resolve(path.Join(cur, part), false)
			if err != nil {
				return nil, err
			}
			if err := t.r.Mkdir(rel(next), mode); err == nil {
				t.inherit(next)
			} else if !errors.Is(err, fs.ErrExist) {
				return nil, Err(err)
			}
			cur = next
		}
		p = cur
	}
	info, err := t.info(p, path.Base(p))
	return &filesv1.FilesResponse{Info: info}, err
}

func (t *Tree) rename(op *filesv1.RenameOp) (*filesv1.FilesResponse, error) {
	from, err := t.Resolve(op.From, true)
	if err != nil {
		return nil, err
	}
	to, err := t.Resolve(op.To, true)
	if err != nil {
		return nil, err
	}
	for _, p := range []string{from, to} {
		if p == "/" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the root cannot be renamed or replaced"))
		}
		if err := t.refuseSpecial(p); err != nil {
			return nil, err
		}
	}
	if pf, err := t.Resolve(path.Dir(from), false); err == nil {
		from = path.Join(pf, path.Base(from))
	}
	if pt, err := t.Resolve(path.Dir(to), false); err == nil {
		to = path.Join(pt, path.Base(to))
	}
	if from == to {
		return &filesv1.FilesResponse{}, nil
	}
	if strings.HasPrefix(to, from+"/") {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cannot move %s into itself", from))
	}
	if !op.Overwrite {
		if _, err := t.r.Lstat(rel(to)); err == nil {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s already exists", to))
		}
	}
	if err := t.r.Rename(rel(from), rel(to)); err != nil {
		return nil, Err(err)
	}
	info, err := t.lstatInfo(to)
	return &filesv1.FilesResponse{Info: info}, err
}

func (t *Tree) remove(op *filesv1.RemoveOp) error {
	p, err := t.Resolve(op.Path, true)
	if err != nil {
		return err
	}
	if parent, err := t.Resolve(path.Dir(p), false); err == nil {
		p = path.Join(parent, path.Base(p))
	}
	if p == "/" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the root cannot be removed; remove what is inside it"))
	}
	if err := t.refuseSpecial(p); err != nil {
		return err
	}
	fi, err := t.r.Lstat(rel(p))
	if err != nil {
		return Err(err)
	}
	if !op.Recursive && fi.IsDir() {
		if d, err := t.r.Open(rel(p)); err == nil {
			names, _ := d.Readdirnames(1)
			_ = d.Close()
			if len(names) > 0 {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not empty: remove it recursively", p))
			}
		}
	}
	if op.Recursive {
		return Err(t.r.RemoveAll(rel(p)))
	}
	return Err(t.r.Remove(rel(p)))
}

// Read streams a file: the first message carries its info.
func (t *Tree) Read(ctx context.Context, req *filesv1.ReadFileRequest, send func(*filesv1.ReadFileResponse) error) error {
	p, err := t.Resolve(req.Path, false)
	if err != nil {
		return err
	}
	if err := t.refuseSpecial(p); err != nil {
		return err
	}
	f, err := t.r.Open(rel(p))
	if err != nil {
		return Err(err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return Err(err)
	}
	if fi.IsDir() {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is a directory", p))
	}
	if !fi.Mode().IsRegular() {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is not a regular file (a device, socket or pipe): it is never opened", p))
	}
	info := toInfo(fi)
	info.Name = path.Base(p)
	if req.Offset > 0 {
		if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
			return Err(err)
		}
	}
	var r io.Reader = f
	if req.Length > 0 {
		r = io.LimitReader(f, req.Length)
	}
	buf := make([]byte, t.opt.ChunkSize)
	first := true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := io.ReadFull(r, buf)
		if n > 0 || first {
			msg := &filesv1.ReadFileResponse{Data: append([]byte(nil), buf[:n]...)}
			if first {
				msg.Info, first = info, false
			}
			if err := send(msg); err != nil {
				return err
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			return nil
		}
		if rerr != nil {
			return Err(rerr)
		}
	}
}

// Write writes a file from chunks next returns until io.EOF.
func (t *Tree) Write(start *filesv1.WriteStart, next func() ([]byte, error)) (*filesv1.FileInfo, error) {
	p, err := t.Resolve(start.Path, false)
	if err != nil {
		return nil, err
	}
	if p == "/" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the root is a directory"))
	}
	if err := t.refuseSpecial(p); err != nil {
		return nil, err
	}
	mode := fs.FileMode(start.Mode & 0o7777)
	if mode == 0 {
		mode = 0o644
	}
	flag := os.O_WRONLY | os.O_CREATE
	if start.Exclusive {
		flag |= os.O_EXCL
	}
	if start.Truncate {
		flag |= os.O_TRUNC
	}
	existed := true
	if fi, err := t.r.Lstat(rel(p)); err != nil {
		existed = false
	} else if !fi.Mode().IsRegular() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a regular file", p))
	}
	f, err := t.r.OpenFile(rel(p), flag, mode)
	if err != nil {
		return nil, Err(err)
	}
	if !existed {
		t.inherit(p)
	}
	if start.Offset > 0 {
		if _, err := f.Seek(start.Offset, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, Err(err)
		}
	}
	for {
		data, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return nil, Err(err)
		}
	}
	if err := f.Close(); err != nil {
		return nil, Err(err)
	}
	return t.info(p, path.Base(p))
}

// Err maps filesystem errors to connect codes; nil stays nil.
func Err(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, syscall.ENOTEMPTY): // before ErrExist, which also matches it
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, fs.ErrExist):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, fs.ErrPermission):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.EXDEV):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, syscall.ENOSPC):
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%w: the disk or the volume's quota is full", err))
	case strings.Contains(err.Error(), "escapes from parent"), strings.Contains(err.Error(), "path escapes"):
		return connect.NewError(connect.CodePermissionDenied, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}
