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

	"github.com/lu2000luk/kild/core/gpu"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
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
	env, mark := cutoff.Mark(start.Env, start.Tty)
	cmd := cutoff.Guard(ctx, mark, time.Duration(max(1000, b.cfg.Get().CleanupTimeoutMs))*time.Millisecond, func(ctx context.Context, line string) {
		_, _ = b.runProcess(ctx, ctr, t, []string{"/bin/sh", "-c", line}, nil, false, 0, 0, nil, io.Discard, io.Discard, nil)
	})
	defer func() { cmd.End(); _ = stdinW.Close() }()
	code, err := b.runProcess(cmd.Context, ctr, t, start.Command, env, start.Tty, start.Cols, start.Rows,
		stdinR, streamWriter{&mu, stream, false}, streamWriter{&mu, stream, true},
		func(p resizer) {
			go cmd.Feed(stream, func(b []byte) error { _, err := stdinW.Write(b); return err }, func() { _ = stdinW.Close() },
				func(cols, rows uint32) { _ = p.Resize(cmd.Context, cols, rows) })
		})
	if err != nil {
		return err
	}
	cmd.Ended()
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
	defer b.command(ctr.ID())()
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
	info, _ := ctr.Info(ctx, containerd.WithoutRefreshedMetadata)
	withGPU := info.Labels[gpu.Label] != ""
	defer func() {
		ctx, cancel := b.limited(context.WithoutCancel(ctx), info.Labels) // one that waits for a card that failed does not end, whatever it is sent
		defer cancel()
		if _, err := p.Delete(ctx, containerd.WithProcessKill); err != nil { // it may still write something, and by then the caller is gone
			p.IO().Cancel()
			p.IO().Wait()
			_ = p.IO().Close()
		}
	}()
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
		flushed := make(chan struct{})
		go func() { p.IO().Wait(); close(flushed) }()
		select {
		case <-flushed:
		case <-ctx.Done(): // something it left behind goes on with its output
		}
		if code, _, err := st.Result(); err == nil || !timeOver(ctx) { // with an error it may still run
			return int32(code), nil //nolint:gosec // exit codes fit
		}
		<-ctx.Done()
	case <-ctx.Done():
	}
	if !withGPU {
		return -1, ctx.Err()
	}
	left := gpu.ProgramsOf(p.Pid())
	if started == nil { // a check, or a tool of Kild's own. Containerd ends only its first program, and then waits for the output of the others
		left.Kill(spec.Linux.CgroupsPath)
	}
	return -1, &overtime{ctx.Err(), left}
}

// overtime is the error of a command in a workload with a GPU whose time was over
// before it ended, with the programs that ran then.
type overtime struct {
	error
	programs interface{ Hang() bool }
}

func (o *overtime) Unwrap() error { return o.error }
