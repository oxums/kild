package api

// exec-resource: one command in a service's running replica, run to the end
// without a terminal (the non-interactive sibling of the web terminal, for
// scripts, the CLI and the assistant, D158). Same rules as the shell: the
// editor role and terminal.enabled.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/terminal"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	setExecTimeout = config.NewDuration("terminal.exec.timeout", time.Minute, config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.StepOf(1000),
		config.Desc("Command timeout", "A command run with POST /v1/resources/{id}/exec stops after this long (exit code 124) unless it asks for less; it can ask for up to terminal.exec.max_timeout."))
	setExecMaxTimeout = config.NewDuration("terminal.exec.max_timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000), config.StepOf(1000), config.IsAdvanced(),
		config.Desc("Longest command", "The most a command run with POST /v1/resources/{id}/exec may ask for (timeoutMs)."))
	setExecMaxOutput = config.NewInt("terminal.exec.max_output_bytes", 256<<10, config.Range(1024, 64<<20), config.UnitOf("B"), config.IsAdvanced(),
		config.Desc("Command output kept", "stdout and stderr of POST /v1/resources/{id}/exec are kept up to this many bytes together; the rest is dropped (truncated is set)."))
)

// ResourceExec is a command for a service's replica.
type ResourceExec struct {
	Command   string `json:"command" minLength:"1" maxLength:"100000" doc:"A shell command line, run with /bin/sh -c, without a terminal and with stdin closed: interactive programs (editors, pagers, a bare psql) would wait forever."`
	Replica   int    `json:"replica,omitempty" minimum:"0" doc:"Which replica (0-based). Default: the first."`
	TimeoutMs int    `json:"timeoutMs,omitempty" minimum:"0" doc:"Stop after this long (exit code 124). Default: terminal.exec.timeout; at most terminal.exec.max_timeout."`
}

// ResourceExecResult is a finished command.
type ResourceExecResult struct {
	ExitCode   int32  `json:"exitCode" doc:"124: it ran past its timeout."`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMs int64  `json:"durationMs"`
	Replica    int    `json:"replica"`
	Truncated  bool   `json:"truncated,omitempty" doc:"Output passed terminal.exec.max_output_bytes and was cut."`
	TimedOut   bool   `json:"timedOut,omitempty"`
}

func (s *Server) registerResourceExec() {
	type execIn struct {
		ID   string `path:"id"`
		Body ResourceExec
	}
	huma.Register(s.api, huma.Operation{OperationID: "exec-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/exec", Tags: []string{"Resources"},
		Summary: "Run a command in a service's replica",
		Description: "Runs it with /bin/sh -c in one running replica, without a terminal and with stdin closed, to the end (or terminal.exec.timeout), and answers its exit code, stdout and stderr " +
			"(kept up to terminal.exec.max_output_bytes). A non-zero exit code is a normal answer. Needs the editor role and terminal.enabled; audited as shell.exec. " +
			"For an interactive terminal use GET /v1/resources/{id}/shell."},
		func(ctx context.Context, in *execIn) (*struct{ Body ResourceExecResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, res, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if res.Kind == domain.KindVolume || res.Kind == domain.KindBucket || res.Kind == domain.KindQueue || res.Kind == domain.KindKV {
				return nil, problem(http.StatusBadRequest, "invalid", "Nothing runs in a "+string(res.Kind), "Only services, databases and virtual machines have something to run commands in. Browse a volume's files instead.")
			}
			chain := accessChain(e, pr)
			if !terminal.SetEnabled.Get(s.cfg, chain) {
				return nil, problem(http.StatusForbidden, "shell_disabled", "Commands are turned off here",
					"terminal.enabled is off for this scope, which keeps everyone out of running containers. An admin can turn it on in Settings (Shell access) for this environment.")
			}
			wl, err := s.access.workloads.Find(ctx, e.ID, res, in.ID, in.Body.Replica)
			if err != nil {
				return nil, s.fail(err)
			}
			timeout := setExecTimeout.Get(s.cfg, chain)
			if in.Body.TimeoutMs > 0 {
				timeout = min(time.Duration(in.Body.TimeoutMs)*time.Millisecond, setExecMaxTimeout.Get(s.cfg, chain))
			}
			out := runInReplica(ctx, wl, in.Body.Command, timeout, setExecMaxOutput.Get(s.cfg, chain), sandbox.Output(ctx))
			out.Replica = wl.Replica.Index
			s.auditAccess(ctx, "shell.exec", in.ID, res.Name, pr.ID, map[string]any{"replica": wl.Replica.Index, "command": clipBytes(in.Body.Command, 2000),
				"exitCode": out.ExitCode, "environmentId": e.ID, "source": "api"})
			if out.err != nil {
				return nil, problem(http.StatusBadGateway, "exec_failed", "The command could not run",
					out.err.Error()+". The replica may have stopped or restarted: check its status and deploy logs, then try again.")
			}
			return &struct{ Body ResourceExecResult }{out.ResourceExecResult}, nil
		})
}

type replicaRun struct {
	ResourceExecResult
	err error
}

// runInReplica runs cmd in wl; tee (may be nil) sees output as it arrives.
func runInReplica(ctx context.Context, wl *terminal.Workload, cmd string, timeout time.Duration, maxOut int, tee func(string, []byte)) replicaRun {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var r replicaRun
	var stdout, stderr bytes.Buffer
	keep := func(b *bytes.Buffer, p []byte) {
		if room := maxOut - stdout.Len() - stderr.Len(); room < len(p) {
			p, r.Truncated = p[:max(room, 0)], true
		}
		b.Write(p)
	}
	done := func() replicaRun {
		r.Stdout, r.Stderr, r.DurationMs = stdout.String(), stderr.String(), time.Since(start).Milliseconds()
		return r
	}
	st := wl.Backend.Exec(ctx)
	defer func() { _ = st.CloseResponse() }()
	if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: wl.Replica.Handle, Command: []string{"/bin/sh", "-c", cmd}}}}); err != nil {
		r.err = fmt.Errorf("the backend refused the command: %s", connectErrText(err))
		return done()
	}
	if st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
		_ = st.CloseRequest()
	}
	for {
		msg, err := st.Receive()
		if err != nil {
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				r.ExitCode, r.TimedOut = sandbox.ExecTimedOut, true
			case errors.Is(err, io.EOF):
				r.err = errors.New("the command's stream ended without an exit code")
			default:
				r.err = errors.New(connectErrText(err))
			}
			return done()
		}
		switch x := msg.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			if tee != nil {
				tee("stdout", x.Stdout)
			}
			keep(&stdout, x.Stdout)
		case *containerv1.ExecResponse_Stderr:
			if tee != nil {
				tee("stderr", x.Stderr)
			}
			keep(&stderr, x.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			r.ExitCode = x.ExitCode
			return done()
		}
	}
}

func connectErrText(err error) string {
	return strings.TrimPrefix(err.Error(), "unknown: ")
}
