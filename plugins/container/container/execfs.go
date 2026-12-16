package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	"github.com/lu2000luk/kild/sdk/go/fsroot"
)

// File calls through tools run inside the workload (Flavor.ExecFiles): under
// gVisor the root filesystem lives in the sandbox (its overlay upper layer is
// sentry memory or a file only the sentry reads), so /proc/<pid>/root on the
// host shows nothing of it. These use POSIX sh, find, stat, cat, mkdir, mv,
// rm and chmod, which coreutils and busybox both have.

const statFormat = "%f:%s:%Y:%u:%g:%n"

// runTool runs argv in the workload and returns stdout (when out is nil),
// stderr and the exit code.
func (b *backend) runTool(ctx context.Context, handle string, stdin io.Reader, out io.Writer, argv ...string) ([]byte, string, int32, error) {
	ctr, t, err := b.task(ctx, handle)
	if err != nil {
		return nil, "", -1, err
	}
	if t == nil {
		return nil, "", -1, errNotRunning(handle)
	}
	var stdout, stderr bytes.Buffer
	if out == nil {
		out = &stdout
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	code, err := b.runProcess(ctx, ctr, t, argv, nil, false, 0, 0, stdin, out, &limitWriter{w: &stderr, n: 64 << 10}, nil)
	return stdout.Bytes(), strings.TrimSpace(stderr.String()), code, err
}

type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

// toolErr maps a failed tool to a connect error that says what happened.
func toolErr(p string, code int32, stderr string) error {
	low := strings.ToLower(stderr)
	switch {
	case code == 127 || code == 126 || strings.Contains(low, "executable file not found") || strings.Contains(low, "not found") && strings.Contains(low, "exec"):
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the image lacks the tools file access runs inside the sandbox (sh, find, stat, cat): %s. Use an image with coreutils or busybox", stderr))
	case code == 17 || strings.Contains(low, "file exists"):
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s already exists", p))
	case strings.Contains(low, "no such file"):
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s does not exist", p))
	case strings.Contains(low, "permission denied") || strings.Contains(low, "read-only file system"):
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: %s", p, stderr))
	case strings.Contains(low, "not a directory"), strings.Contains(low, "is a directory"), strings.Contains(low, "not empty"):
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: %s", p, stderr))
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: exit %d: %s", p, code, stderr))
}

// parseStat reads one statFormat line; nil for anything else.
func parseStat(line string) *filesv1.FileInfo {
	f := strings.SplitN(strings.TrimRight(line, "\r"), ":", 6)
	if len(f) != 6 || !strings.HasPrefix(f[5], "/") {
		return nil
	}
	mode, err1 := strconv.ParseUint(f[0], 16, 32)
	size, err2 := strconv.ParseUint(f[1], 10, 64)
	mtime, err3 := strconv.ParseInt(f[2], 10, 64)
	uid, err4 := strconv.ParseUint(f[3], 10, 32)
	gid, err5 := strconv.ParseUint(f[4], 10, 32)
	if errors.Join(err1, err2, err3, err4, err5) != nil {
		return nil
	}
	name := path.Base(f[5])
	if f[5] == "/" {
		name = "/"
	}
	typ := mode & 0o170000
	fi := &filesv1.FileInfo{Name: name, Size: size, Mode: uint32(mode & 0o7777), ModifiedMs: mtime * 1000, Uid: uint32(uid), Gid: uint32(gid), //nolint:gosec // parsed as 32-bit
		IsDir: typ == 0o040000, IsLink: typ == 0o120000}
	fi.Special = (typ != 0o100000 && !fi.IsDir && !fi.IsLink) || underSystemPath(f[5]) && f[5] != "/proc" && f[5] != "/sys" && f[5] != "/dev"
	if fi.IsDir {
		fi.Size = 0
	}
	return fi
}

func cleanPath(p string) (string, error) {
	abs, err := fsroot.Clean(p)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func refuseSystem(p string) error {
	if underSystemPath(p) {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is a kernel or device tree: it is listed but never opened", p))
	}
	return nil
}

func (b *backend) statPath(ctx context.Context, handle, p string) (*filesv1.FileInfo, error) {
	out, stderr, code, err := b.runTool(ctx, handle, nil, nil, "stat", "-c", statFormat, "--", p)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, toolErr(p, code, stderr)
	}
	fi := parseStat(strings.SplitN(string(out), "\n", 2)[0])
	if fi == nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("stat %s: unexpected output %q", p, string(out)))
	}
	return fi, nil
}

func (b *backend) execFiles(ctx context.Context, req *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	h := req.Msg.Target
	ok := func(fi *filesv1.FileInfo, err error) (*connect.Response[filesv1.FilesResponse], error) {
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&filesv1.FilesResponse{Info: fi}), nil
	}
	run := func(p string, argv ...string) error {
		_, stderr, code, err := b.runTool(ctx, h, nil, nil, argv...)
		if err != nil {
			return err
		}
		if code != 0 {
			return toolErr(p, code, stderr)
		}
		return nil
	}
	switch op := req.Msg.Op.(type) {
	case *filesv1.FilesRequest_List:
		dir, err := cleanPath(op.List.Path)
		if err != nil {
			return nil, err
		}
		if dir != "/" {
			if err := refuseSystem(dir); err != nil {
				return nil, err
			}
		}
		fi, err := b.statPath(ctx, h, dir)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is not a directory", dir))
		}
		out, stderr, code, err := b.runTool(ctx, h, nil, nil, "find", dir, "-mindepth", "1", "-maxdepth", "1", "-exec", "stat", "-c", statFormat, "{}", "+")
		if err != nil {
			return nil, err
		}
		res := &filesv1.FilesResponse{}
		for line := range strings.SplitSeq(string(out), "\n") {
			if e := parseStat(line); e != nil {
				res.Entries = append(res.Entries, e)
			}
		}
		if code != 0 && len(res.Entries) == 0 {
			return nil, toolErr(dir, code, stderr)
		}
		sort.Slice(res.Entries, func(i, j int) bool { return res.Entries[i].Name < res.Entries[j].Name })
		limit := max(1, b.cfg.Get().FilesListLimit)
		if op.List.Limit > 0 {
			limit = min(int(op.List.Limit), limit)
		}
		if len(res.Entries) > limit {
			res.Entries, res.Truncated = res.Entries[:limit], true
		}
		return connect.NewResponse(res), nil
	case *filesv1.FilesRequest_Stat:
		p, err := cleanPath(op.Stat.Path)
		if err != nil {
			return nil, err
		}
		return ok(b.statPath(ctx, h, p))
	case *filesv1.FilesRequest_Mkdir:
		p, err := cleanPath(op.Mkdir.Path)
		if err != nil {
			return nil, err
		}
		if err := refuseSystem(p); err != nil {
			return nil, err
		}
		mode := op.Mkdir.Mode & 0o7777
		if mode == 0 {
			mode = 0o755
		}
		argv := []string{"mkdir", "-m", strconv.FormatUint(uint64(mode), 8)}
		if op.Mkdir.Parents {
			argv = append(argv, "-p")
		}
		if err := run(p, append(argv, "--", p)...); err != nil {
			return nil, err
		}
		return ok(b.statPath(ctx, h, p))
	case *filesv1.FilesRequest_Rename:
		from, err := cleanPath(op.Rename.From)
		if err != nil {
			return nil, err
		}
		to, err := cleanPath(op.Rename.To)
		if err != nil {
			return nil, err
		}
		for _, x := range []string{from, to} {
			if err := refuseSystem(x); err != nil {
				return nil, err
			}
		}
		script := `[ -e "$1" ] || [ -L "$1" ] || { echo "$1: No such file or directory" >&2; exit 2; }; ` +
			`if [ "$3" != 1 ] && { [ -e "$2" ] || [ -L "$2" ]; }; then echo "$2: File exists" >&2; exit 17; fi; mv -f -- "$1" "$2"`
		overwrite := "0"
		if op.Rename.Overwrite {
			overwrite = "1"
		}
		if err := run(from, "sh", "-c", script, "sh", from, to, overwrite); err != nil {
			return nil, err
		}
		return ok(b.statPath(ctx, h, to))
	case *filesv1.FilesRequest_Remove:
		p, err := cleanPath(op.Remove.Path)
		if err != nil {
			return nil, err
		}
		if p == "/" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the root directory cannot be removed"))
		}
		if err := refuseSystem(p); err != nil {
			return nil, err
		}
		script := `[ -e "$1" ] || [ -L "$1" ] || { echo "$1: No such file or directory" >&2; exit 2; }; ` +
			`if [ "$2" = 1 ]; then rm -rf -- "$1"; elif [ -d "$1" ] && [ ! -L "$1" ]; then rmdir -- "$1"; else rm -f -- "$1"; fi`
		rec := "0"
		if op.Remove.Recursive {
			rec = "1"
		}
		if err := run(p, "sh", "-c", script, "sh", p, rec); err != nil {
			return nil, err
		}
		return connect.NewResponse(&filesv1.FilesResponse{}), nil
	case *filesv1.FilesRequest_Chmod:
		p, err := cleanPath(op.Chmod.Path)
		if err != nil {
			return nil, err
		}
		if err := refuseSystem(p); err != nil {
			return nil, err
		}
		if err := run(p, "chmod", strconv.FormatUint(uint64(op.Chmod.Mode&0o7777), 8), "--", p); err != nil {
			return nil, err
		}
		return ok(b.statPath(ctx, h, p))
	}
	return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a files request needs an operation"))
}

// chunkWriter sends what the tool prints as ReadFile messages.
type chunkWriter struct {
	mu     sync.Mutex
	stream *connect.ServerStream[filesv1.ReadFileResponse]
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		n := min(len(p), 64<<10)
		if err := c.stream.Send(&filesv1.ReadFileResponse{Data: bytes.Clone(p[:n])}); err != nil {
			return 0, err
		}
		p = p[n:]
	}
	return total, nil
}

func (b *backend) execReadFile(ctx context.Context, req *connect.Request[filesv1.ReadFileRequest], stream *connect.ServerStream[filesv1.ReadFileResponse]) error {
	m := req.Msg
	p, err := cleanPath(m.Path)
	if err != nil {
		return err
	}
	if err := refuseSystem(p); err != nil {
		return err
	}
	if m.Offset < 0 || m.Length < 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("offset and length cannot be negative"))
	}
	fi, err := b.statPath(ctx, m.Target, p)
	if err != nil {
		return err
	}
	if fi.IsDir {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is a directory", p))
	}
	if fi.Special {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s is a device, socket or pipe: never opened", p))
	}
	if err := stream.Send(&filesv1.ReadFileResponse{Info: fi}); err != nil {
		return err
	}
	argv := []string{"cat", "--", p}
	if m.Offset > 0 || m.Length > 0 {
		script := `tail -c +"$2" -- "$1"`
		if m.Length > 0 {
			script += ` | head -c "$3"`
		}
		argv = []string{"sh", "-c", script, "sh", p, strconv.FormatInt(m.Offset+1, 10), strconv.FormatInt(m.Length, 10)}
	}
	_, stderr, code, err := b.runTool(ctx, m.Target, nil, &chunkWriter{stream: stream}, argv...)
	if err != nil {
		return err
	}
	if code != 0 {
		return toolErr(p, code, stderr)
	}
	return nil
}

func (b *backend) execWriteFile(ctx context.Context, stream *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first WriteFile message must be start"))
	}
	st := stream.Msg().GetStart()
	if st == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first WriteFile message must be start"))
	}
	p, err := cleanPath(st.Path)
	if err != nil {
		return nil, err
	}
	if err := refuseSystem(p); err != nil {
		return nil, err
	}
	if !st.Truncate && st.Offset > 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: writing at an offset is not supported on %s; send the whole file with truncate", p, b.id()))
	}
	mode := st.Mode & 0o7777
	if mode == 0 {
		mode = 0o644
	}
	excl := "0"
	if st.Exclusive {
		excl = "1"
	}
	pr, pw := io.Pipe()
	go func() {
		for stream.Receive() {
			if _, err := pw.Write(stream.Msg().GetData()); err != nil {
				return
			}
		}
		_ = pw.CloseWithError(stream.Err())
	}()
	defer func() { _ = pr.Close() }()
	script := `if [ -e "$1" ]; then [ "$3" = 1 ] && { echo "$1: File exists" >&2; exit 17; }; cat > "$1" || exit 1; ` +
		`else cat > "$1" || exit 1; chmod "$2" "$1"; fi; stat -c '` + statFormat + `' -- "$1"`
	out, stderr, code, err := b.runTool(ctx, st.Target, pr, nil, "sh", "-c", script, "sh", p, strconv.FormatUint(uint64(mode), 8), excl)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, toolErr(p, code, stderr)
	}
	return connect.NewResponse(&filesv1.WriteFileResponse{Info: parseStat(strings.SplitN(string(out), "\n", 2)[0])}), nil
}
