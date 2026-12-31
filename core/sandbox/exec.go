package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/terminal"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// SandboxExec runs one command (E2B commands.run).
type SandboxExec struct {
	Command   string            `json:"command,omitempty" maxLength:"100000" doc:"A shell command line, run with /bin/sh -c."`
	Args      []string          `json:"args,omitempty" doc:"Or the program and its arguments, run directly (no shell)."`
	Cwd       string            `json:"cwd,omitempty" doc:"Working directory. Default: the image's."`
	Env       map[string]string `json:"env,omitempty"`
	Stdin     string            `json:"stdin,omitempty" doc:"Sent to its standard input, which is then closed."`
	TimeoutMs int               `json:"timeoutMs,omitempty" minimum:"0" doc:"Stop waiting after this long (exit code 124). Default: sandbox.exec.timeout."`
	// Quiet is not activity: the timeout is not refilled (dev boxes' idle probe, core/coding).
	Quiet bool `json:"-"`
	// Input follows Stdin, for as long as the command runs. Whoever gives one
	// ends it after Exec: a Read that waits is not interrupted.
	Input io.Reader `json:"-"`
}

// SandboxExecResult is a finished command.
type SandboxExecResult struct {
	ExitCode   int32  `json:"exitCode"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"durationMs"`
	Truncated  bool   `json:"truncated,omitempty" doc:"Output passed sandbox.exec.max_output_bytes and was cut."`
	TimedOut   bool   `json:"timedOut,omitempty" doc:"It ran past its timeout; the exit code is 124."`
}

// ExecTimedOut is the exit code of a command stopped by its timeout (as timeout(1)).
const ExecTimedOut = 124

// running loads a sandbox that can run commands.
func (m *Manager) running(ctx context.Context, id string) (*record, error) {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	switch rec.State {
	case StateRunning:
		return rec, nil
	case StatePaused:
		return nil, problem(409, "paused", "The sandbox is paused", "Its memory is saved and nothing runs. Resume it first: Resume on its Sandboxes tab, or POST /v1/sandboxes/"+id+"/resume.")
	case StateCreating, StateResuming:
		return nil, problem(409, "starting", "The sandbox is still starting", "Try again in a moment, or create it with wait=true.")
	}
	return nil, problem(409, "not_running", "The sandbox is not running", "It is "+rec.State+". "+rec.Message)
}

// Exec runs a command; out gets stdout ("stdout") and stderr ("stderr") as it
// arrives. It is activity: the sandbox's base time refills as it starts and ends.
func (m *Manager) Exec(ctx context.Context, id string, req SandboxExec, out func(stream string, b []byte) error) (code int32, timedOut bool, err error) {
	rec, err := m.running(ctx, id)
	if err != nil {
		return 0, false, err
	}
	if !req.Quiet {
		if err := m.reset(ctx, id); err != nil {
			return 0, false, err
		}
		m.command(id, 1)
		defer m.command(id, -1)
		defer func() {
			if err := m.reset(context.WithoutCancel(ctx), id); err != nil {
				m.log.Debug("sandbox: refilling its time after a command", "sandbox", id, "err", err)
			}
		}()
	}
	argv := req.Args
	if len(argv) == 0 {
		if strings.TrimSpace(req.Command) == "" {
			return 0, false, problem(422, "invalid", "No command", "Send command (a shell line) or args.")
		}
		argv = []string{"/bin/sh", "-c", req.Command}
	}
	if req.Cwd != "" {
		argv = append([]string{"/bin/sh", "-c", `cd "$0" && exec "$@"`, req.Cwd}, argv...)
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = setExecTimeout.Get(m.cfg, rec.env().chain())
	}
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return 0, false, backendErr("run the command", rec.Backend, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if timeout > 0 {
		var tc context.CancelFunc
		ctx, tc = context.WithTimeout(ctx, timeout)
		defer tc()
	}
	st := c.Exec(ctx)
	// Once an answer has begun, net/http looks at ctx only after the last of the input. This ends the call at once.
	context.AfterFunc(ctx, func() { _ = st.CloseResponse() })
	if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: rec.Handle, Command: argv, Env: req.Env}}}); err != nil && !errors.Is(err, io.EOF) { // EOF: it failed already, and Receive says why
		return 0, false, backendErr("run the command", rec.Backend, err)
	}
	go func() {
		if req.Stdin != "" {
			if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte(req.Stdin)}}); err != nil {
				return
			}
		}
		for buf := make([]byte, 32<<10); req.Input != nil; {
			n, err := req.Input.Read(buf)
			if n > 0 && st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: buf[:n]}}) != nil {
				return
			}
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil { // not all of it came, so the command is not told that this is the end
				cancel()
				return
			}
		}
		if st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
			_ = st.CloseRequest()
		}
	}()
	for {
		msg, err := st.Receive()
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return ExecTimedOut, true, nil
			}
			if errors.Is(err, io.EOF) {
				return 0, false, problem(502, "backend", "The command's stream ended without an exit code", "The sandbox backend restarted or the sandbox stopped. Check the sandbox, then run it again.")
			}
			return 0, false, backendErr("run the command", rec.Backend, err)
		}
		switch x := msg.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			if err := out("stdout", x.Stdout); err != nil {
				return 0, false, err
			}
		case *containerv1.ExecResponse_Stderr:
			if err := out("stderr", x.Stderr); err != nil {
				return 0, false, err
			}
		case *containerv1.ExecResponse_ExitCode:
			_ = st.CloseResponse()
			return x.ExitCode, false, nil
		}
	}
}

// command counts the commands running in a sandbox: a drain waits for them.
func (m *Manager) command(id string, d int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.commands[id] += d; m.commands[id] <= 0 {
		delete(m.commands, id)
	}
}

type outputKey struct{}

// WithOutput makes Run (and the API's other exec operations) also pass each
// piece of output to fn as it arrives: the assistant streams a command's
// output into its tool row (D158).
func WithOutput(ctx context.Context, fn func(stream string, b []byte)) context.Context {
	return context.WithValue(ctx, outputKey{}, fn)
}

// Output is ctx's output tee, or nil.
func Output(ctx context.Context) func(stream string, b []byte) {
	fn, _ := ctx.Value(outputKey{}).(func(string, []byte))
	return fn
}

// Run runs a command and collects its output up to sandbox.exec.max_output_bytes.
func (m *Manager) Run(ctx context.Context, id string, req SandboxExec) (*SandboxExecResult, error) {
	rec, err := m.load(ctx, m.st, id)
	if err != nil {
		return nil, err
	}
	limit := setExecMaxOutput.Get(m.cfg, rec.env().chain())
	var stdout, stderr bytes.Buffer
	res := &SandboxExecResult{}
	keep := func(b *bytes.Buffer, p []byte) {
		if room := limit - stdout.Len() - stderr.Len(); room < len(p) {
			p, res.Truncated = p[:max(room, 0)], true
		}
		b.Write(p)
	}
	start := time.Now()
	tee := Output(ctx)
	code, timedOut, err := m.Exec(ctx, id, req, func(stream string, p []byte) error {
		if tee != nil {
			tee(stream, p)
		}
		if stream == "stderr" {
			keep(&stderr, p)
		} else {
			keep(&stdout, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.ExitCode, res.TimedOut, res.Stdout, res.Stderr, res.DurationMs = code, timedOut, stdout.String(), stderr.String(), time.Since(start).Milliseconds()
	return res, nil
}

// Workload is the sandbox as the web terminal and file browser reach it.
func (m *Manager) Workload(ctx context.Context, id string) (*terminal.Workload, *Sandbox, error) {
	rec, err := m.running(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	c, err := m.comps.Container(rec.Backend)
	if err != nil {
		return nil, nil, backendErr("reach the sandbox", rec.Backend, err)
	}
	caps, _ := m.capabilities(ctx, rec.Backend)
	r := terminal.Replica{Handle: rec.Handle, Healthy: true, StartedMs: rec.CreatedAt.UnixMilli()}
	return &terminal.Workload{Backend: c, BackendID: rec.Backend, Caps: caps, Replica: r, Replicas: []terminal.Replica{r},
		Find: map[string]string{LabelSandbox: rec.ID}}, &rec.Sandbox, nil
}
