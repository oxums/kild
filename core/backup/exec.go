package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// execResult is a finished command.
type execResult struct {
	Code   int32
	Stderr string // the last lines (bounded)
}

// tailBuffer keeps the last max bytes written to it and logs each line.
type tailBuffer struct {
	mu   sync.Mutex
	buf  []byte
	max  int
	line func(string)
	part []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	if t.line != nil {
		t.part = append(t.part, p...)
		for {
			i := bytes.IndexByte(t.part, '\n')
			if i < 0 {
				break
			}
			if s := strings.TrimRight(string(t.part[:i]), "\r"); s != "" {
				t.line(s)
			}
			t.part = t.part[i+1:]
		}
		if len(t.part) > 4096 { // a very long line without a newline
			t.line(string(t.part))
			t.part = t.part[:0]
		}
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// execIn runs `sh -c script` in a workload. stdin (may be nil) is streamed
// in and closed at EOF; stdout is streamed to out (may be nil: discarded) as
// it arrives, so nothing is buffered beyond one message: the gRPC stream's
// flow control backpressures the command when out is slow. stderr lines go
// to logLine and the last 8 KiB are returned.
func execIn(ctx context.Context, c containerv1connect.ContainerServiceClient, handle, script string, env map[string]string,
	stdin io.Reader, out io.Writer, logLine func(string)) (execResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := c.Exec(ctx)
	// net/http looks at the context of a running HTTP/2 request only once its
	// body ended. This resets the stream, and never looks like the end of stdin.
	context.AfterFunc(ctx, func() { _ = st.CloseResponse() })
	if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
		Handle: handle, Command: []string{"/bin/sh", "-c", script}, Env: env}}}); err != nil {
		return execResult{}, execErr(err)
	}
	// inErr is set when reading stdin failed (a corrupt or truncated
	// backup): the stream is cancelled so the command never sees a clean EOF
	// and cannot commit a partial restore.
	inErr := make(chan error, 1)
	go func() {
		if stdin != nil {
			buf := make([]byte, 64<<10)
			for {
				n, rerr := stdin.Read(buf)
				if n > 0 {
					if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: bytes.Clone(buf[:n])}}); err != nil {
						return // the receive side reports why
					}
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					inErr <- rerr // before cancel: the receive side reads it once the stream breaks
					cancel()
					return
				}
			}
		}
		if st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
			_ = st.CloseRequest()
		}
	}()
	stderr := &tailBuffer{max: 8 << 10, line: logLine}
	if out == nil {
		out = io.Discard
	}
	for {
		m, err := st.Receive()
		if err != nil {
			select {
			case e := <-inErr:
				return execResult{Stderr: stderr.String()}, e
			default:
			}
			if errors.Is(err, io.EOF) {
				return execResult{Stderr: stderr.String()}, fmt.Errorf("the command's stream ended without an exit code (the container backend restarted or the workload stopped)")
			}
			return execResult{Stderr: stderr.String()}, execErr(err)
		}
		switch x := m.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			if _, err := out.Write(x.Stdout); err != nil {
				return execResult{Stderr: stderr.String()}, err
			}
		case *containerv1.ExecResponse_Stderr:
			_, _ = stderr.Write(x.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			_ = st.CloseResponse()
			return execResult{Code: x.ExitCode, Stderr: stderr.String()}, nil
		}
	}
}

// execErr explains a failed Exec call.
func execErr(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		return problemf("exec_unsupported", "The container backend cannot run commands in workloads",
			"Database dumps and restores run inside the workload through the container contract's Exec, which this backend does not implement.",
			"Use c/container or c/docker as the container backend (Settings → Components), or back up the volume with method snapshot.", err)
	case connect.CodeNotFound, connect.CodeFailedPrecondition:
		return problemf("workload_not_running", "The workload is not running", connectMsg(err),
			"Start the service (deploy it) and run the backup again.", err)
	}
	return err
}

func connectMsg(err error) string { return rpcError{err}.Error() }

// rpcError reads like connectMsg and still says what it is: component.ErrNotFound of a machine that was removed.
type rpcError struct{ err error }

func (e rpcError) Unwrap() error { return e.err }

func (e rpcError) Error() string {
	err := e.err
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// execText runs a short command and returns its trimmed stdout.
func execText(ctx context.Context, c containerv1connect.ContainerServiceClient, handle, script string, env map[string]string, stdin io.Reader) (string, execResult, error) {
	var out bytes.Buffer
	lim := &limitWriter{w: &out, n: 1 << 20}
	r, err := execIn(ctx, c, handle, script, env, stdin, lim, nil)
	return strings.TrimSpace(out.String()), r, err
}

type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	k := min(len(p), l.n)
	l.n -= k
	_, err := l.w.Write(p[:k])
	return len(p), err
}

// countWriter counts bytes passing through.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
