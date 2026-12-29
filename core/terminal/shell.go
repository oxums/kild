package terminal

// Which shell an interactive session runs (D-shell, docs/06 "SSH gateway and
// web terminal"): the image's own choice, like VS Code Dev Containers and Zed
// (they read the remote user's passwd entry). The image's own command comes
// first when it is a shell (CMD ["zsh"]: the image says what it wants). One
// exec reads the user id, $SHELL and /etc/passwd; the next candidates are, in
// order, that user's login shell, $SHELL, then terminal.shells. OpenShell probes each with
// `-c 'exit 0'` (it must exist and run) and the first that works is kept for
// the workload (terminal.shell_cache), keyed by its handle and start time so a
// restart or a new image detects again.

import (
	"bytes"
	"context"
	"errors"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	setShell = config.NewString("terminal.shell", "",
		config.Desc("Shell", "The program interactive sessions (web terminal, `kild shell`, SSH) run, e.g. /bin/zsh. Empty: the image's own: the user's login shell in /etc/passwd, then $SHELL, then terminal.shells."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setShellCache = config.NewDuration("terminal.shell_cache", time.Hour,
		config.Desc("Remember the detected shell", "How long the shell found for a running container is reused before it is looked up again (a restart or a new image always looks again). 0: look it up for every session."),
		config.IsAdvanced())
)

// detectScript prints the user id, $SHELL and the passwd file (ParseShells reads it).
const detectScript = `id -u; echo "SHELL=$SHELL"; cat /etc/passwd`

// interactive are the programs an image command may name to count as its shell.
var interactive = map[string]bool{"sh": true, "ash": true, "dash": true, "bash": true, "zsh": true, "fish": true, "ksh": true, "mksh": true,
	"csh": true, "tcsh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true}

// ImageShell is an image command when it starts a shell and nothing else
// (["zsh"], ["/bin/bash", "-l"]), nil otherwise (["/bin/sh", "-c", "…"], a server).
func ImageShell(cmd []string) []string {
	if len(cmd) == 0 || !interactive[path.Base(cmd[0])] {
		return nil
	}
	for _, a := range cmd[1:] {
		if !strings.HasPrefix(a, "-") || a == "-c" {
			return nil
		}
	}
	return cmd
}

// noLogin are passwd shells that mean "no interactive login".
var noLogin = map[string]bool{"nologin": true, "false": true, "true": true, "sync": true, "halt": true, "shutdown": true}

func usableShell(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, " \t") && !noLogin[p[strings.LastIndexByte(p, '/')+1:]]
}

// ParseShells turns detectScript's output into the shells to try, best
// first: the login shell of the user it ran as, $SHELL, then fallbacks.
// Unusable entries (nologin, false, relative paths) and repeats are dropped.
func ParseShells(out string, fallbacks []string) []string {
	var uid, env, login string
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case i == 0 && line != "" && strings.Trim(line, "0123456789") == "":
			uid = line
		case strings.HasPrefix(line, "SHELL="):
			env = strings.TrimPrefix(line, "SHELL=")
		case uid != "" && login == "":
			// name:password:uid:gid:gecos:home:shell
			if f := strings.Split(line, ":"); len(f) == 7 && f[2] == uid {
				login = f[6]
			}
		}
	}
	var shells []string
	for _, s := range append([]string{login, env}, fallbacks...) {
		if s = strings.TrimSpace(s); usableShell(s) && !contains(shells, s) {
			shells = append(shells, s)
		}
	}
	return shells
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// shellCache remembers the shell that worked per workload.
type shellCache struct {
	mu sync.Mutex
	m  map[string]cachedShell
}

type cachedShell struct {
	shell string
	at    time.Time
}

func shellKey(wl *Workload) string {
	return wl.BackendID + "/" + wl.Replica.Handle + "@" + strconv.FormatInt(wl.Replica.StartedMs, 10)
}

func (c *shellCache) get(key string, ttl time.Duration, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || ttl <= 0 || now.Sub(e.at) > ttl {
		delete(c.m, key)
		return ""
	}
	return e.shell
}

func (c *shellCache) put(key, shell string, ttl time.Duration, now time.Time) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cachedShell{}
	}
	for k, e := range c.m { // drop expired entries: containers come and go
		if now.Sub(e.at) > ttl {
			delete(c.m, k)
		}
	}
	c.m[key] = cachedShell{shell: shell, at: now}
}

func (c *shellCache) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

// Shells are the shells to try in wl for a scope, best first: override
// (sandbox.shell), else terminal.shell, else the cached or detected one.
func (m *Manager) Shells(ctx context.Context, wl *Workload, chain config.Chain, override string) (shells [][]string, cached bool) {
	if s := strings.TrimSpace(override); s != "" {
		return [][]string{{s}}, false
	}
	if s := strings.TrimSpace(setShell.Get(m.cfg, chain)); s != "" {
		return [][]string{{s}}, false
	}
	fallbacks, _, probe := m.ShellParams(chain)
	if s := m.shells.get(shellKey(wl), setShellCache.Get(m.cfg, config.Instance), time.Now()); s != "" {
		return [][]string{{s}}, true
	}
	list := make([]string, len(fallbacks))
	for i, f := range fallbacks {
		list[i] = f[0]
	}
	if out, err := runSh(ctx, wl, probe, detectScript); err == nil {
		list = ParseShells(out, list)
	} // no /bin/sh, or the check failed: terminal.shells alone, as before
	shells = make([][]string, 0, len(list)+1)
	img := ImageShell(imageCommand(ctx, wl, probe))
	if img != nil {
		shells = append(shells, img)
	}
	for _, s := range list {
		if img == nil || len(img) > 1 || s != img[0] {
			shells = append(shells, []string{s})
		}
	}
	if len(shells) == 0 {
		shells = [][]string{{"/bin/sh"}}
	}
	return shells, false
}

// Open starts an interactive shell in wl: Shells, then OpenShell, remembering
// the one that started (auto-detected only).
func (m *Manager) Open(ctx context.Context, wl *Workload, chain config.Chain, override string, tty bool, cols, rows uint32, env map[string]string) (
	*connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse], <-chan Recv, string, error) {
	shells, cached := m.Shells(ctx, wl, chain, override)
	auto := strings.TrimSpace(override) == "" && strings.TrimSpace(setShell.Get(m.cfg, chain)) == ""
	// One explicit shell still gets the probe, so a wrong setting fails with a clear message.
	if len(shells) == 1 && !cached {
		if err := probeShell(ctx, wl, shells[0], setProbe.Get(m.cfg, config.Instance)); err != nil && (missingProgram(err) || errors.Is(err, errShellMissing)) {
			return nil, nil, "", problem(409, "no_shell", shells[0][0]+" is not in this image",
				"It was chosen by "+shellSource(override, auto)+" but the container cannot run it ("+connectMsg(err)+"). Install it in the image, or change that setting (empty picks the image's own shell).")
		}
	}
	stream, msgs, shell, err := OpenShell(ctx, wl, shells, tty, cols, rows, env, setProbe.Get(m.cfg, config.Instance))
	key := shellKey(wl)
	switch {
	case err != nil && cached:
		m.shells.forget(key) // the image changed under the same handle: detect again next time
	case err == nil && auto && !cached:
		m.shells.put(key, shell, setShellCache.Get(m.cfg, config.Instance), time.Now())
	}
	return stream, msgs, shell, err
}

func shellSource(override string, auto bool) string {
	switch {
	case strings.TrimSpace(override) != "":
		return "sandbox.shell"
	case !auto:
		return "terminal.shell"
	}
	return "detection"
}

// imageCommand is the replica's image command, listed from the backend when
// the workload was not built from a listing (sandboxes). nil: unknown.
func imageCommand(ctx context.Context, wl *Workload, probe time.Duration) []string {
	if len(wl.Replica.ImageCommand) > 0 || wl.Find == nil {
		return wl.Replica.ImageCommand
	}
	ctx, cancel := context.WithTimeout(ctx, probe)
	defer cancel()
	res, err := wl.Backend.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: wl.Find}))
	if err != nil {
		return nil
	}
	for _, w := range res.Msg.Workloads {
		if w.Handle == wl.Replica.Handle {
			return w.ImageCommand
		}
	}
	return nil
}

// runSh runs a script in wl and returns what it printed (stdout only), within limit.
func runSh(ctx context.Context, wl *Workload, limit time.Duration, script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	stream := wl.Backend.Exec(ctx)
	defer func() { _ = stream.CloseResponse() }()
	if err := stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
		Handle: wl.Replica.Handle, Command: append([]string{"/bin/sh", "-c", script}, args...)}}}); err != nil {
		return "", sendErr(stream, err)
	}
	if stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
		_ = stream.CloseRequest()
	}
	var out bytes.Buffer
	for {
		msg, err := stream.Receive()
		if err != nil {
			return out.String(), err
		}
		switch x := msg.GetMsg().(type) {
		case *containerv1.ExecResponse_Stdout:
			if out.Len() < 1<<20 { // a huge passwd (LDAP dump): the start is enough
				out.Write(x.Stdout)
			}
		case *containerv1.ExecResponse_ExitCode:
			if x.ExitCode == 126 || x.ExitCode == 127 {
				return "", errShellMissing
			}
			return out.String(), nil // a part of it may fail (cat, id); what was printed still counts
		}
	}
}
