package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/initsys"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Checks (D399): the commands of the "How to fix" cards that only look. This
// process is root on every machine, so it can run them there without anybody
// typing a password. What it may start is core/fixes' list, compiled in here.

var setChecks = config.NewBool("agent.checks.enabled", true,
	config.Desc("Let admins run checks here", "Admins of this Kild can look at this machine from a \"How to fix\" card: its processor, free disk space, open ports, the kernel's log. Only commands of Kild's own list that read and change nothing. Off: they run them by hand and paste what they print."))

// What the agent allows at most, whatever a server asks for.
const (
	maxCheckTime   = time.Minute
	maxCheckOutput = 1 << 20
	maxCheckLine   = 16 << 10 // of one line; lscpu's flags have 3 KiB
	checkGrace     = 2 * time.Second
)

// checkPath is where a check's programs are looked up: the system's own
// directories (and NixOS'), never this process' PATH.
var checkPath = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin", "/run/current-system/sw/bin"}

// checkTools are the packages the programs of checks come from.
var checkTools = map[string]require.Requirement{
	"cat":         hostreq.Package("cat", "coreutils", "coreutils", "coreutils", "coreutils"),
	"curl":        hostreq.Package("curl", "curl", "curl", "curl", "curl"),
	"date":        hostreq.Package("date", "coreutils", "coreutils", "coreutils", "coreutils"),
	"df":          hostreq.Package("df", "coreutils", "coreutils", "coreutils", "coreutils"),
	"dmesg":       hostreq.Package("dmesg", "util-linux", "util-linux", "util-linux", "util-linux"),
	"findmnt":     hostreq.Package("findmnt", "util-linux", "util-linux", "util-linux", "util-linux"),
	"free":        hostreq.Package("free", "procps", "procps-ng", "procps", "procps-ng"),
	"getent":      hostreq.Package("getent", "libc-bin", "glibc-common", "musl-utils", "glibc"),
	"grep":        hostreq.Package("grep", "grep", "grep", "grep", "grep"),
	"journalctl":  hostreq.Package("journalctl (part of systemd)", "systemd", "systemd", "", "systemd"),
	"lscpu":       hostreq.Package("lscpu", "util-linux", "util-linux", "util-linux", "util-linux"),
	"lsof":        hostreq.Package("lsof", "lsof", "lsof", "lsof", "lsof"),
	"ping":        hostreq.Package("ping", "iputils-ping", "iputils", "iputils", "iputils"),
	"ps":          hostreq.Package("ps", "procps", "procps-ng", "procps", "procps-ng"),
	"resolvectl":  hostreq.Package("resolvectl", "systemd-resolved", "systemd-resolved", "", "systemd"),
	"ss":          hostreq.Package("ss", "iproute2", "iproute", "iproute2", "iproute2"),
	"stat":        hostreq.Package("stat", "coreutils", "coreutils", "coreutils", "coreutils"),
	"sysctl":      hostreq.Package("sysctl", "procps", "procps-ng", "procps", "procps-ng"),
	"tail":        hostreq.Package("tail", "coreutils", "coreutils", "coreutils", "coreutils"),
	"timedatectl": hostreq.Package("timedatectl (part of systemd)", "systemd", "systemd", "", "systemd"),
	"uname":       hostreq.Package("uname", "coreutils", "coreutils", "coreutils", "coreutils"),
}

// running are the checks that run now, by id: one of each at a time.
type running struct {
	mu  sync.Mutex
	ids map[string]bool
}

func (r *running) start(id string) (end func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids[id] {
		return nil, false
	}
	if r.ids == nil {
		r.ids = map[string]bool{}
	}
	r.ids[id] = true
	return func() { r.mu.Lock(); delete(r.ids, id); r.mu.Unlock() }, true
}

func (s *service) RunCheck(ctx context.Context, req *connect.Request[agentv1.RunCheckRequest]) (*connect.Response[agentv1.RunCheckResponse], error) {
	r := req.Msg
	if !setChecks.Get(s.a.cfg, config.Instance) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("checks are turned off on this machine: set agent.checks.enabled to true in its agent.yaml and restart the kild agent"))
	}
	c, ok := fixes.CheckByID(r.Id)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("this agent knows no check %q", r.Id))
	}
	ps, err := c.Programs(initsys.Host(), strconv.FormatUint(uint64(r.Port), 10))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if c.Root && !isRoot() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this check needs root, and the kild agent of this machine does not run as root (agent.require_root is off): start it as root"))
	}
	end, ok := s.a.checks.start(c.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeAborted, errors.New("this check runs on this machine right now"))
	}
	limit, size := checkLimits(r)
	res := runPrograms(ctx, ps, limit, size, c.Root, findProgram, end)
	if err := ctx.Err(); err != nil { // who asked is gone
		return nil, connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewResponse(res), nil
}

// checkLimits is what the server asked for, as far as the agent allows it.
func checkLimits(r *agentv1.RunCheckRequest) (limit time.Duration, size int) {
	limit, size = maxCheckTime, maxCheckOutput
	if ms := r.TimeoutMs; ms > 0 && ms < maxCheckTime.Milliseconds() {
		limit = time.Duration(ms) * time.Millisecond
	}
	if n := r.MaxOutputBytes; n > 0 && n < maxCheckOutput {
		size = int(n)
	}
	return limit, size
}

func findProgram(name string) string {
	for _, dir := range checkPath {
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p
		}
	}
	return ""
}

// runPrograms runs a check's programs one after the other within limit and
// returns what they printed. end is called when the last of them is really
// gone, which can be after this returns: a program that waits for a broken disk
// can't even be killed, and nobody waits for it.
func runPrograms(ctx context.Context, ps []fixes.Program, limit time.Duration, size int, root bool, find func(string) string, end func()) *agentv1.RunCheckResponse {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errCheckTime)
	defer cancel()
	res := &agentv1.RunCheckResponse{}
	var out bytes.Buffer
	for i, p := range ps {
		res.Commands = append(res.Commands, p.String())
		if len(ps) > 1 { // which part came from which, as in a terminal
			if i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString("$ " + p.String() + "\n")
		}
		path := find(p.Argv[0])
		if path == "" {
			fmt.Fprintf(&out, "%s: not installed\n", p.Argv[0])
			if !p.Aside {
				if res.ExitCode == 0 {
					res.ExitCode = 127 // what a shell says
				}
				if res.Missing == "" {
					res.Missing = checkTools[p.Argv[0]].Name + " is not installed on this machine. " + checkTools[p.Argv[0]].Fix()
				}
			}
			continue
		}
		done := make(chan int, 1)
		stdout, stderr := newLines(p, size), newLines(fixes.Program{}, 8<<10)
		go func() { done <- runProgram(ctx, path, p.Argv, root, stdout, stderr) }()
		code, gone := 0, true
		select {
		case code = <-done:
		case <-ctx.Done():
			select {
			case code = <-done:
			case <-time.After(checkGrace + time.Second):
				code, gone = -1, false
			}
		}
		res.Truncated = stdout.to(&out) || res.Truncated
		stderr.to(&out)
		if code == 1 && p.Finds {
			code = 0
		}
		if code != 0 && res.ExitCode == 0 && !p.Aside {
			res.ExitCode = int32(code) //nolint:gosec // an exit code
		}
		if ctx.Err() != nil {
			res.TimedOut = errors.Is(context.Cause(ctx), errCheckTime)
			res.ExitCode = -1
			if !gone {
				ended := end
				go func() { <-done; ended() }()
				end = func() {}
			}
			break
		}
	}
	end()
	res.Output = out.Bytes()
	if len(res.Output) > size {
		res.Output, res.Truncated = res.Output[:size], true
	}
	return res
}

var errCheckTime = errors.New("the check took too long")

// runProgram runs one program and returns its exit code, -1 when it was ended.
func runProgram(ctx context.Context, path string, argv []string, root bool, stdout, stderr *lines) int {
	// A program that dies with its parent dies with the parent's thread, so nothing else may use (and end) that thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.CommandContext(ctx, path, argv[1:]...) //nolint:gosec // a program of core/fixes' list, with its arguments
	cmd.Env = checkEnv(argv[0])
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = checkGrace
	isolateCheck(cmd, root)
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s could not be started: %v\n", argv[0], err)
		return 126
	}
	lowestPriority(cmd.Process.Pid)
	_ = cmd.Wait() // the exit code says it
	return cmd.ProcessState.ExitCode()
}

// checkEnv is all a check's program gets of the environment: nothing of the agent's own, which can hold secrets.
func checkEnv(program string) []string {
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/nonexistent"}
	if program == "curl" { // it asks whether the registry is reachable the way the agent reaches it
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
			if v := os.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	return env
}

// lines keeps of a program's output what the check wants to see, in little
// memory however much is printed.
type lines struct {
	mu         sync.Mutex
	keep       *regexp.Regexp
	head, tail int
	size       int // bytes kept at most
	n          int // lines that matched
	part       []byte
	kept       [][]byte
	bytes      int
	cut        bool
}

func newLines(p fixes.Program, size int) *lines {
	l := &lines{head: p.Head, tail: p.Tail, size: size}
	if p.Keep != "" {
		l.keep = regexp.MustCompile("(?i)" + p.Keep)
	}
	return l
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(b)
	for len(b) > 0 {
		line, rest, whole := bytes.Cut(b, []byte{'\n'})
		if room := maxCheckLine - len(l.part); len(line) > room {
			line, l.cut = line[:room], true
		}
		l.part = append(l.part, line...)
		if whole {
			l.add()
		}
		b = rest
	}
	return n, nil
}

func (l *lines) add() {
	line := append(l.part, '\n')
	l.part = nil
	if l.keep != nil && !l.keep.Match(line) {
		return
	}
	l.n++
	switch {
	case l.tail > 0:
		l.kept = append(l.kept, line)
		l.bytes += len(line)
		for len(l.kept) > l.tail || l.bytes > l.size && len(l.kept) > 1 {
			l.cut = l.cut || len(l.kept) <= l.tail
			l.bytes -= len(l.kept[0])
			l.kept = l.kept[1:]
		}
	case l.head > 0 && l.n > l.head:
	case l.bytes+len(line) > l.size:
		l.cut = true
	default:
		l.kept = append(l.kept, line)
		l.bytes += len(line)
	}
}

// to writes what was kept and reports whether something is missing.
func (l *lines) to(out *bytes.Buffer) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.part) > 0 {
		l.add()
	}
	for _, line := range l.kept {
		out.Write(line)
	}
	return l.cut
}

// RunCheck looks at the client's machine (fixes.Check). Errors keep the agent's code: see the proto.
func (c *Client) RunCheck(ctx context.Context, id string, port int, limit time.Duration, size int) (*agentv1.RunCheckResponse, error) {
	res, err := c.Agent.RunCheck(ctx, connect.NewRequest(&agentv1.RunCheckRequest{Id: id, Port: uint32(port), TimeoutMs: limit.Milliseconds(), MaxOutputBytes: int64(size)})) //nolint:gosec // a port
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}
