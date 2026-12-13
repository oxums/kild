package docker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
)

// The file calls go through the daemon's archive API (GET, PUT
// /containers/{id}/archive), which works for remote, rootless and Docker
// Desktop daemons alike and on stopped workloads; the daemon resolves paths
// inside the container's root. Rename, remove and chmod have no archive
// equivalent, so they exec mv, rm and chmod (no shell; busybox as fallback).

const maxLinkHops = 40

func filesErr(err error) error {
	if err == nil {
		return nil
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		var ce *connect.Error
		if errors.As(err, &ce) {
			return err
		}
		return connect.NewError(connect.CodeInternal, err)
	}
	switch ae.Status {
	case http.StatusNotFound:
		return connect.NewError(connect.CodeNotFound, err)
	case http.StatusForbidden:
		return connect.NewError(connect.CodePermissionDenied, err)
	case http.StatusBadRequest, http.StatusConflict:
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func refuseSpecial(p string) error {
	if underSystemPath(p) {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is a kernel or device tree: it is listed but never opened", p))
	}
	return nil
}

func infoOf(h *tar.Header, p string) *filesv1.FileInfo {
	name := path.Base(p)
	info := &filesv1.FileInfo{Name: name, Size: uint64(max(h.Size, 0)), Mode: uint32(h.Mode & 0o7777), ModifiedMs: h.ModTime.UnixMilli(), //nolint:gosec // permission bits
		Uid: uint32(max(h.Uid, 0)), Gid: uint32(max(h.Gid, 0)), IsDir: h.Typeflag == tar.TypeDir, //nolint:gosec // ids fit
		IsLink: h.Typeflag == tar.TypeSymlink, Special: underSystemPath(p) && p != "/" ||
			h.Typeflag == tar.TypeChar || h.Typeflag == tar.TypeBlock || h.Typeflag == tar.TypeFifo}
	if info.IsLink {
		info.LinkTarget = h.Linkname
	}
	if info.IsDir || info.IsLink {
		info.Size = 0
	}
	return info
}

// archive opens GET /archive for p; the caller closes the body.
func (b *backend) archive(ctx context.Context, handle, p string) (io.ReadCloser, *tar.Reader, *tar.Header, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := b.describe(ctx, handle); err != nil {
		return nil, nil, nil, notFound(handle, err)
	}
	res, err := cl.send(ctx, cl.stream, "GET", "/containers/"+url.PathEscape(handle)+"/archive", url.Values{"path": {p}}, nil, nil)
	if err != nil {
		return nil, nil, nil, filesErr(err)
	}
	tr := tar.NewReader(res.Body)
	h, err := tr.Next()
	if err != nil {
		_ = res.Body.Close()
		return nil, nil, nil, filesErr(fmt.Errorf("read the archive of %s: %w", p, err))
	}
	return res.Body, tr, h, nil
}

// head is p's own entry, without following a final symlink.
func (b *backend) head(ctx context.Context, handle, p string) (*tar.Header, error) {
	body, _, h, err := b.archive(ctx, handle, p)
	if err != nil {
		return nil, err
	}
	_ = body.Close() // only the first header is needed
	return h, nil
}

// resolve follows final-component symlinks inside the workload's root, so
// the special-tree rule holds for what a link points at too.
func (b *backend) resolve(ctx context.Context, handle, p string) (string, *tar.Header, error) {
	for range maxLinkHops {
		if err := refuseSpecial(p); err != nil {
			return "", nil, err
		}
		h, err := b.head(ctx, handle, p)
		if err != nil {
			return "", nil, err
		}
		if h.Typeflag != tar.TypeSymlink {
			return p, h, nil
		}
		t := h.Linkname
		if !strings.HasPrefix(t, "/") {
			t = path.Join(path.Dir(p), t)
		}
		p = path.Clean("/" + t)
	}
	return "", nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: too many levels of symbolic links", p))
}

func (b *backend) Files(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	h := req.Msg.Target
	var (
		res *filesv1.FilesResponse
		err error
	)
	switch op := req.Msg.Op.(type) {
	case *filesv1.FilesRequest_List:
		res, err = b.list(ctx, h, op.List)
	case *filesv1.FilesRequest_Stat:
		res, err = b.stat(ctx, h, op.Stat.Path)
	case *filesv1.FilesRequest_Mkdir:
		res, err = b.mkdir(ctx, h, op.Mkdir)
	case *filesv1.FilesRequest_Rename:
		res, err = b.rename(ctx, h, op.Rename)
	case *filesv1.FilesRequest_Remove:
		res, err = b.remove(ctx, h, op.Remove)
	case *filesv1.FilesRequest_Chmod:
		res, err = b.chmod(ctx, h, op.Chmod)
	default:
		err = connect.NewError(connect.CodeInvalidArgument, errors.New("FilesRequest needs an op: list, stat, mkdir, rename, remove or chmod"))
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (b *backend) stat(ctx context.Context, handle, p string) (*filesv1.FilesResponse, error) {
	abs, err := fsroot.Clean(p)
	if err != nil {
		return nil, err
	}
	if underSystemPath(abs) { // listed, never opened: describe without reading it
		return &filesv1.FilesResponse{Info: &filesv1.FileInfo{Name: path.Base(abs), IsDir: true, Special: true}}, nil
	}
	_, h, err := b.resolve(ctx, handle, abs)
	if err != nil {
		return nil, err
	}
	return &filesv1.FilesResponse{Info: infoOf(h, abs)}, nil
}

// countingReader stops a listing scan after max bytes.
type countingReader struct {
	r   io.Reader
	n   int64
	max int64
}

var errScanCap = errors.New("scan cap reached")

func (c *countingReader) Read(p []byte) (int, error) {
	if c.n >= c.max {
		return 0, errScanCap
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// list lists a directory's direct children, sorted, at most filesListLimit.
func (b *backend) list(ctx context.Context, handle string, op *filesv1.ListOp) (*filesv1.FilesResponse, error) {
	c := b.cfg.Get()
	abs, err := fsroot.Clean(op.Path)
	if err != nil {
		return nil, err
	}
	dir, h, err := b.resolve(ctx, handle, abs)
	if err != nil {
		return nil, err
	}
	if h.Typeflag != tar.TypeDir {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a directory", abs))
	}
	res, err := b.listExec(ctx, handle, dir)
	if err != nil {
		if res, err = b.listArchive(ctx, handle, dir); err != nil {
			return nil, err
		}
	}
	sort.Slice(res.Entries, func(i, j int) bool { return res.Entries[i].Name < res.Entries[j].Name })
	limit := c.FilesListLimit
	if op.Limit > 0 {
		limit = min(int(op.Limit), limit)
	}
	if len(res.Entries) > limit {
		res.Entries, res.Truncated = res.Entries[:limit], true
	}
	return res, nil
}

// listExec lists dir with find and stat in the workload, which reads only the
// directory itself; an error means the image lacks them or it is not running.
func (b *backend) listExec(ctx context.Context, handle, dir string) (*filesv1.FilesResponse, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	args := []string{"find", dir, "-mindepth", "1", "-maxdepth", "1", "-exec", "stat", "-c", "%f:%s:%Y:%u:%g:%n", "{}", "+"}
	for _, argv := range [][]string{args, append([]string{"busybox"}, args...)} {
		out, code, err := b.runExec(ctx, cl, handle, argv, "0")
		if err != nil || code != 0 {
			continue
		}
		res := &filesv1.FilesResponse{}
		for line := range strings.SplitSeq(out, "\n") {
			if e := parseStatLine(line, dir); e != nil {
				res.Entries = append(res.Entries, e)
			}
		}
		return res, nil
	}
	return nil, errNoRelay
}

// parseStatLine reads one "mode-hex:size:mtime:uid:gid:path" line; nil for
// anything else (stderr lines, names with newlines).
func parseStatLine(line, dir string) *filesv1.FileInfo {
	f := strings.SplitN(line, ":", 6)
	if len(f) != 6 || path.Dir(f[5]) != dir && path.Clean(path.Dir(f[5])) != dir {
		return nil
	}
	mode, err1 := strconv.ParseUint(f[0], 16, 32)
	size, err2 := strconv.ParseInt(f[1], 10, 64)
	mtime, err3 := strconv.ParseInt(f[2], 10, 64)
	uid, err4 := strconv.ParseUint(f[3], 10, 32)
	gid, err5 := strconv.ParseUint(f[4], 10, 32)
	if errors.Join(err1, err2, err3, err4, err5) != nil {
		return nil
	}
	h := &tar.Header{Mode: int64(mode & 0o7777), Size: size, ModTime: time.Unix(mtime, 0), Uid: int(uid), Gid: int(gid), Typeflag: tar.TypeReg}
	switch mode & 0o170000 {
	case 0o040000:
		h.Typeflag = tar.TypeDir
	case 0o120000:
		h.Typeflag = tar.TypeSymlink
	case 0o020000:
		h.Typeflag = tar.TypeChar
	case 0o060000:
		h.Typeflag = tar.TypeBlock
	case 0o010000, 0o140000:
		h.Typeflag = tar.TypeFifo // sockets too: both are special, never opened
	}
	return infoOf(h, path.Join(dir, path.Base(f[5])))
}

// listArchive reads the directory's archive and keeps its direct children.
// The tar carries file contents too, so the scan stops at filesListScanMiB
// and the listing is then marked truncated.
func (b *backend) listArchive(ctx context.Context, handle, dir string) (*filesv1.FilesResponse, error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	r, err := cl.send(ctx, cl.stream, "GET", "/containers/"+url.PathEscape(handle)+"/archive", url.Values{"path": {dir}}, nil, nil)
	if err != nil {
		return nil, filesErr(err)
	}
	defer func() { _ = r.Body.Close() }()
	cr := &countingReader{r: r.Body, max: int64(b.cfg.Get().FilesListScanMiB) << 20}
	tr := tar.NewReader(cr)
	first, err := tr.Next()
	if err != nil {
		return nil, filesErr(err)
	}
	prefix := strings.TrimSuffix(first.Name, "/") + "/"
	res := &filesv1.FilesResponse{}
	for {
		e, err := tr.Next()
		if err != nil {
			res.Truncated = errors.Is(err, errScanCap) || cr.n >= cr.max
			break
		}
		name := strings.TrimSuffix(strings.TrimPrefix(e.Name, prefix), "/")
		if name == "" || strings.Contains(name, "/") || name == e.Name {
			continue
		}
		res.Entries = append(res.Entries, infoOf(e, path.Join(dir, name)))
	}
	return res, nil
}

func (b *backend) ReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	m := req.Msg
	abs, err := fsroot.Clean(m.Path)
	if err != nil {
		return err
	}
	if m.Offset < 0 || m.Length < 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("offset and length cannot be negative"))
	}
	p, h, err := b.resolve(ctx, m.Target, abs)
	if err != nil {
		return err
	}
	if h.Typeflag != tar.TypeReg {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a regular file", abs))
	}
	body, tr, h, err := b.archive(ctx, m.Target, p)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if _, err := io.CopyN(io.Discard, tr, min(m.Offset, h.Size)); err != nil {
		return filesErr(err)
	}
	var r io.Reader = tr
	if m.Length > 0 {
		r = io.LimitReader(tr, m.Length)
	}
	first := &filesv1.ReadFileResponse{Info: infoOf(h, abs)}
	buf := make([]byte, max(4, b.cfg.Get().FilesChunkKiB)<<10)
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 || first != nil {
			msg := &filesv1.ReadFileResponse{Data: append([]byte(nil), buf[:n]...)}
			if first != nil {
				first.Data, msg, first = msg.Data, first, nil
			}
			if err := stream.Send(msg); err != nil {
				return err
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
				return nil
			}
			return filesErr(rerr)
		}
	}
}

// put extracts one tar into dir (which must exist).
func (b *backend) put(ctx context.Context, handle, dir string, body io.Reader) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	return filesErr(cl.do(ctx, "PUT", "/containers/"+url.PathEscape(handle)+"/archive", url.Values{"path": {dir}}, body, nil))
}

func (b *backend) WriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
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
	abs, err := fsroot.Clean(start.Path)
	if err != nil {
		return nil, err
	}
	if abs == "/" || start.Offset < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("WriteFile needs a file path and a non-negative offset"))
	}
	h := start.Target
	p, existing, err := b.resolve(ctx, h, abs)
	if connect.CodeOf(err) == connect.CodeNotFound {
		p, existing, err = abs, nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := refuseSpecial(p); err != nil {
		return nil, err
	}
	switch {
	case existing != nil && start.Exclusive:
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s already exists", abs))
	case existing != nil && existing.Typeflag != tar.TypeReg:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a regular file", abs))
	}
	parentDir, parent, err := b.resolve(ctx, h, path.Dir(p))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the directory %s does not exist: create it first", path.Dir(p)))
		}
		return nil, err
	}
	if parent.Typeflag != tar.TypeDir {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a directory", path.Dir(p)))
	}
	// The archive API needs the whole file with its size up front: stage it
	// in a temporary file, capped at filesMaxWriteMiB.
	tmp, err := os.CreateTemp("", "kild-docker-write-*")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	limit := int64(b.cfg.Get().FilesMaxWriteMiB) << 20
	if existing != nil && !start.Truncate {
		body, tr, _, err := b.archive(ctx, h, p)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(tmp, io.LimitReader(tr, limit+1))
		_ = body.Close()
		if err != nil {
			return nil, filesErr(err)
		}
	}
	off := start.Offset
	for stream.Receive() {
		d := stream.Msg().GetData()
		if off+int64(len(d)) > limit {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the file would exceed %d MiB, the most c/docker writes through the archive API (filesMaxWriteMiB)", limit>>20))
		}
		if _, err := tmp.WriteAt(d, off); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		off += int64(len(d))
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	st, err := tmp.Stat()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: path.Base(p), Size: st.Size(), Mode: 0o644, ModTime: time.Now(), Uid: parent.Uid, Gid: parent.Gid}
	if start.Mode != 0 {
		hdr.Mode = int64(start.Mode & 0o7777)
	}
	if existing != nil { // overwriting keeps the file's owner and mode
		hdr.Mode, hdr.Uid, hdr.Gid = existing.Mode&0o7777, existing.Uid, existing.Gid
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(hdr)
		if err == nil {
			_, err = io.Copy(tw, tmp)
		}
		if err == nil {
			err = tw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	if err := b.put(ctx, h, parentDir, pr); err != nil {
		return nil, err
	}
	nh, err := b.head(ctx, h, p)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&filesv1.WriteFileResponse{Info: infoOf(nh, abs)}), nil
}

func (b *backend) mkdir(ctx context.Context, handle string, op *filesv1.MkdirOp) (*filesv1.FilesResponse, error) {
	abs, err := fsroot.Clean(op.Path)
	if err != nil {
		return nil, err
	}
	if err := refuseSpecial(abs); err != nil {
		return nil, err
	}
	if _, h, err := b.resolve(ctx, handle, abs); err == nil {
		if h.Typeflag == tar.TypeDir && op.Parents {
			return &filesv1.FilesResponse{Info: infoOf(h, abs)}, nil
		}
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s already exists", abs))
	} else if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err
	}
	// Walk up to the deepest existing directory; create the rest under it
	// with its owner, as mkdir -p would for a process running as that owner.
	var missing []string
	base := abs
	var anc *tar.Header
	for {
		missing = append([]string{path.Base(base)}, missing...)
		base = path.Dir(base)
		resolved, h, err := b.resolve(ctx, handle, base)
		if err == nil {
			if h.Typeflag != tar.TypeDir {
				return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a directory", base))
			}
			base, anc = resolved, h
			break
		}
		if connect.CodeOf(err) != connect.CodeNotFound || base == "/" {
			return nil, err
		}
	}
	if len(missing) > 1 && !op.Parents {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the directory %s does not exist: create it first or set parents", path.Dir(abs)))
	}
	mode := int64(op.Mode & 0o7777)
	if mode == 0 {
		mode = 0o755
	}
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		var err error
		for i := range missing {
			m := int64(0o755)
			if i == len(missing)-1 {
				m = mode
			}
			if err = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: path.Join(missing[:i+1]...) + "/", Mode: m, ModTime: time.Now(), Uid: anc.Uid, Gid: anc.Gid}); err != nil {
				break
			}
		}
		if err == nil {
			err = tw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	if err := b.put(ctx, handle, base, pr); err != nil {
		return nil, err
	}
	return b.stat(ctx, handle, abs)
}

// tool runs a file utility in the workload as root, without a shell, trying
// busybox when the image lacks the utility.
func (b *backend) tool(ctx context.Context, handle string, argv ...string) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	for _, try := range [][]string{argv, append([]string{"busybox"}, argv...)} {
		out, code, err := b.runExec(ctx, cl, handle, try, "0")
		switch {
		case err != nil && notFoundExec(err.Error()), err == nil && (code == 126 || code == 127):
			continue
		case err != nil:
			return filesErr(err)
		case code != 0:
			msg := strings.TrimSpace(out)
			switch {
			case strings.Contains(msg, "ermission denied") || strings.Contains(msg, "ead-only"):
				return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: %s", argv[0], msg))
			case strings.Contains(msg, "not empty"):
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: %s", argv[0], msg))
			case strings.Contains(msg, "No such file"):
				return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: %s", argv[0], msg))
			}
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s exited with %d: %s", argv[0], code, msg))
		}
		return nil
	}
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the image has no %s (nor busybox), and the daemon's archive API cannot %s files, so c/docker cannot do this. "+
		"Use the Shell tab, or add busybox to the image", argv[0], map[string]string{"rm": "remove", "rmdir": "remove", "mv": "rename", "chmod": "change the mode of"}[argv[0]]))
}

func notFoundExec(msg string) bool {
	return strings.Contains(msg, "executable file not found") || strings.Contains(msg, "not found in $PATH") || strings.Contains(msg, "no such file or directory") && strings.Contains(msg, "exec")
}

// runExec runs argv to completion and returns its combined output and exit code.
func (b *backend) runExec(ctx context.Context, cl *client, handle string, argv []string, user string) (string, int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	if err := cl.do(ctx, "POST", "/containers/"+url.PathEscape(handle)+"/exec", nil,
		map[string]any{"AttachStdout": true, "AttachStderr": true, "Cmd": argv, "User": user}, &created); err != nil {
		return "", -1, err
	}
	conn, br, err := cl.hijack(ctx, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return "", -1, err
	}
	defer func() { _ = conn.Close() }()
	var sb strings.Builder
	_ = demux(br, func(_ byte, p []byte) error { sb.Write(p); return nil })
	return sb.String(), int(b.execExit(ctx, cl, created.ID)), nil
}

func (b *backend) rename(ctx context.Context, handle string, op *filesv1.RenameOp) (*filesv1.FilesResponse, error) {
	from, err := fsroot.Clean(op.From)
	if err != nil {
		return nil, err
	}
	to, err := fsroot.Clean(op.To)
	if err != nil {
		return nil, err
	}
	for _, p := range []string{from, to} {
		if p == "/" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the root cannot be renamed"))
		}
		if err := refuseSpecial(p); err != nil {
			return nil, err
		}
	}
	if _, err := b.head(ctx, handle, from); err != nil {
		return nil, err
	}
	if _, err := b.head(ctx, handle, to); err == nil && !op.Overwrite {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s already exists", to))
	}
	if _, h, err := b.resolve(ctx, handle, path.Dir(to)); err != nil || h.Typeflag != tar.TypeDir {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the directory %s does not exist", path.Dir(to)))
	}
	if err := b.tool(ctx, handle, "mv", "-f", "--", from, to); err != nil {
		return nil, err
	}
	h, err := b.head(ctx, handle, to)
	if err != nil {
		return nil, err
	}
	return &filesv1.FilesResponse{Info: infoOf(h, to)}, nil
}

func (b *backend) remove(ctx context.Context, handle string, op *filesv1.RemoveOp) (*filesv1.FilesResponse, error) {
	abs, err := fsroot.Clean(op.Path)
	if err != nil {
		return nil, err
	}
	if abs == "/" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the root cannot be removed; remove what is inside it"))
	}
	if err := refuseSpecial(abs); err != nil {
		return nil, err
	}
	h, err := b.head(ctx, handle, abs) // a symlink is removed, not what it points at
	if err != nil {
		return nil, err
	}
	switch {
	case op.Recursive:
		err = b.tool(ctx, handle, "rm", "-rf", "--", abs)
	case h.Typeflag == tar.TypeDir:
		ls, lerr := b.list(ctx, handle, &filesv1.ListOp{Path: abs, Limit: 1})
		if lerr == nil && len(ls.Entries) > 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not empty: remove it recursively", abs))
		}
		err = b.tool(ctx, handle, "rmdir", "--", abs)
	default:
		err = b.tool(ctx, handle, "rm", "-f", "--", abs)
	}
	if err != nil {
		return nil, err
	}
	return &filesv1.FilesResponse{}, nil
}

func (b *backend) chmod(ctx context.Context, handle string, op *filesv1.ChmodOp) (*filesv1.FilesResponse, error) {
	abs, err := fsroot.Clean(op.Path)
	if err != nil {
		return nil, err
	}
	p, _, err := b.resolve(ctx, handle, abs)
	if err != nil {
		return nil, err
	}
	if err := b.tool(ctx, handle, "chmod", strconv.FormatUint(uint64(op.Mode&0o7777), 8), "--", p); err != nil {
		return nil, err
	}
	return b.stat(ctx, handle, abs)
}
