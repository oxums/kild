package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// streamWriter sends what a process writes as Exec output messages.
type streamWriter struct {
	mu     *sync.Mutex
	stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]
	stderr bool
}

func (w streamWriter) Write(p []byte) (int, error) {
	buf := append([]byte(nil), p...)
	msg := &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: buf}}
	if w.stderr {
		msg = &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: buf}}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.stream.Send(msg); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (b *backend) Exec(ctx context.Context, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || len(start.Command) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first Exec message must be a start with a command"))
	}
	ctr, t, err := b.task(ctx, start.Handle)
	if err != nil {
		return err
	}
	if t == nil {
		return errNotRunning(start.Handle)
	}
	var mu sync.Mutex
	stdinR, stdinW := io.Pipe()
	defer func() { _ = stdinW.Close() }()
	code, err := b.runProcess(ctx, ctr, t, start.Command, start.Env, start.Tty, start.Cols, start.Rows,
		stdinR, streamWriter{&mu, stream, false}, streamWriter{&mu, stream, true},
		func(p resizer) {
			go func() { // stdin, resizes and close from the client
				for {
					req, err := stream.Receive()
					if err != nil { // without close_stdin before it, the input broke off, and the command must not take it for a whole one
						if errors.Is(err, io.EOF) {
							err = io.ErrUnexpectedEOF
						}
						_ = stdinW.CloseWithError(err)
						return
					}
					switch m := req.Msg.(type) {
					case *containerv1.ExecRequest_Stdin:
						if _, err := stdinW.Write(m.Stdin); err != nil {
							return
						}
					case *containerv1.ExecRequest_Resize:
						_ = p.Resize(ctx, m.Resize.Cols, m.Resize.Rows)
					case *containerv1.ExecRequest_CloseStdin:
						_ = stdinW.Close()
					}
				}
			}()
		})
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
}

var execSeq struct {
	sync.Mutex
	n uint64
}

// resizer is a running command whose terminal can change its size.
type resizer interface {
	Resize(ctx context.Context, cols, rows uint32) error
}

// endReader says when its reader came to the end, and not when it failed.
type endReader struct {
	io.Reader
	once  sync.Once
	ended chan struct{}
}

func (r *endReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		r.once.Do(func() { close(r.ended) })
	}
	return n, err
}

// runProcess runs a command inside a workload with the workload's own user,
// environment and limits, and returns its exit code.
func (b *backend) runProcess(ctx context.Context, ctr containerd.Container, t containerd.Task, cmd []string, env map[string]string,
	tty bool, cols, rows uint32, stdin io.Reader, stdout, stderr io.Writer, started func(resizer)) (int32, error) {
	if b.fl.VM != nil {
		return b.fl.VM.Exec(ctx, ctr.ID(), VMExec{Args: cmd, Env: env, TTY: tty, Cols: cols, Rows: rows, Stdin: stdin, Stdout: stdout, Stderr: stderr, Started: started})
	}
	spec, err := ctr.Spec(ctx)
	if err != nil {
		return -1, connect.NewError(connect.CodeInternal, err)
	}
	ps := *spec.Process
	ps.Args, ps.Terminal = cmd, tty
	ps.Env = append([]string(nil), spec.Process.Env...)
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return -1, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad variable name %q", k))
		}
		ps.Env = append(ps.Env, k+"="+v)
	}
	execSeq.Lock()
	execSeq.n++
	id := fmt.Sprintf("exec-%d-%d", time.Now().UnixNano(), execSeq.n)
	execSeq.Unlock()
	var in *endReader
	if stdin != nil && !tty { // a terminal goes on without input
		in = &endReader{Reader: stdin, ended: make(chan struct{})}
		stdin = in
	}
	opts := []cio.Opt{cio.WithStreams(stdin, stdout, stderr)}
	if tty {
		opts = append(opts, cio.WithTerminal)
	}
	p, err := t.Exec(ctx, id, &ps, cio.NewCreator(opts...))
	if err != nil {
		return -1, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("exec in %s: %w", ctr.ID(), err))
	}
	defer func() { _, _ = p.Delete(context.WithoutCancel(ctx), containerd.WithProcessKill) }()
	wait, err := p.Wait(ctx)
	if err != nil {
		return -1, connect.NewError(connect.CodeInternal, err)
	}
	if err := p.Start(ctx); err != nil {
		return -1, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("start %q: %w (is it installed in the image?)", strings.Join(cmd, " "), err))
	}
	if tty && cols > 0 && rows > 0 {
		_ = p.Resize(ctx, cols, rows)
	}
	if in != nil { // containerd's shim holds the input open as well: without this a command that reads to the end never ends
		over := make(chan struct{})
		defer close(over)
		go func() {
			select {
			case <-in.ended:
				_ = p.CloseIO(ctx, containerd.WithStdinCloser)
			case <-over:
			}
		}()
	}
	if started != nil {
		started(p)
	}
	select {
	case st := <-wait:
		p.IO().Wait() // flush the last output
		code, _, _ := st.Result()
		return int32(code), nil //nolint:gosec // exit codes fit
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}
