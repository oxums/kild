package gvisor

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/plugins/hostreq"
)

// Why a workload did not start (D139). runsc discards its own logs unless it
// is told where to write them, and a sandbox process that dies while it boots
// only shows as the first call runsc makes to it failing: `urpc method
// "containerManager.SetNetworkArgs" failed: connection reset by peer: the
// sandbox exited before the container started (see the sandbox logs)`,
// whatever the cause was (gVisor issue 18058 has the same message for a
// pivot_root that failed). So c/gvisor has runsc keep its logs, one file per
// command it runs (runsc.log.<time>.<command>.txt), reads the sandbox's own
// (the boot command) when a start fails, and names the cause.
//
// Why that reading holds (D143, runsc release-20261214.0): `runsc create`
// returns before the sandbox has booted, and the sandbox only serves its
// control socket once its loader exists (runsc/boot/loader.go
// StartControlServer: "including those that might have been backlogged while
// the sandbox was booting"). `runsc start` connects, sends SetNetworkArgs and
// waits. "connection reset by peer" on a unix socket means the peer closed
// with the request still unread, so the sandbox never served it: it died
// before or without reaching the control server. A crash inside the call
// would read as EOF. The network settings the call carries are therefore not
// what killed it, and neither is the namespace: the sandbox does nothing with
// it before that call is served. What decides which part of the boot failed
// is the boot check (check.go).

const (
	logDirName = "runsc-logs"
	// defaultLogCommands are the runsc commands of a start. Not the ones the
	// shim runs all the time (state, events, ps), which would fill the directory.
	defaultLogCommands = "boot,gofer,create,start,restore,checkpoint"
	defaultLogKeep     = 200
	defaultStartLines  = 30
	logHeadBytes       = 16 << 10 // where a log names its container (the Args line)
	logTailBytes       = 64 << 10 // read from a log's end, enough for any setting of startLogLines
)

// setup is what runtime() resolved, for the start hooks.
type setup struct {
	runsc    string   // absolute path
	flags    []string // what the wrapper passes
	logDir   string   // "" when runsc's logs are not kept
	noLogs   string   // why they are not kept
	keep     int
	lines    int
	stateDir string
	// The addresses runsc takes away (netns.go).
	network    string // sandbox | host | none
	keepNet    bool
	netTimeout time.Duration
	// The boot check (check.go).
	check       string // the script's path, "" when it could not be written
	mode        string // full | boot | off
	stepTimeout time.Duration
	cacheFor    time.Duration
	memMiB      int
	pids        uint32
}

type hooks struct{ s atomic.Pointer[setup] }

// debugFlags make runsc keep the logs of the commands of a start in dir.
func debugFlags(c Config, dir string) []string {
	if c.DebugLogs != nil && !*c.DebugLogs {
		return nil
	}
	return []string{"--debug-log=" + dir + "/", "--debug-command=" + firstOf(strings.TrimSpace(c.DebugLogCommands), defaultLogCommands)}
}

// starting is container.Flavor.Starting: it makes room for the logs of one
// more start (runsc's log names begin with their time, so name order is age
// order and the oldest go first) and puts back the addresses an earlier start
// took off the namespace's interface (netns.go).
func (h *hooks) starting(handle, netns string) []string {
	h.pruneLogs()
	return h.keepNetwork(handle, netns)
}

func (h *hooks) pruneLogs() {
	s := h.s.Load()
	if s == nil || s.logDir == "" {
		return
	}
	entries, err := os.ReadDir(s.logDir)
	if err != nil {
		return
	}
	var logs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "runsc.log.") {
			logs = append(logs, e.Name())
		}
	}
	for i := 0; i < len(logs)-s.keep; i++ {
		_ = os.Remove(filepath.Join(s.logDir, logs[i]))
	}
}

// startFailed is container.Flavor.StartFailed. check gives the boot check's
// verdict; it is only asked when the sandbox process died.
func (h *hooks) startFailed(handle string, since time.Time, err error, check func() *checkResult) ([]string, error) {
	s := h.s.Load()
	if s == nil {
		return nil, err
	}
	var boot, gofer []string
	if s.logDir != "" {
		boot = commandLog(s.logDir, handle, "boot", since, s.lines)
		gofer = commandLog(s.logDir, handle, "gofer", since, s.lines)
	}
	return explain(err, boot, gofer, s, check)
}

// commandLog returns the last lines of the newest log one runsc command
// (boot: the sandbox process) wrote about handle since a start began. A log
// names its container in its first lines ("Args: [… boot … <id>]"); when none
// does and only one was written since, that one is this start's.
func commandLog(dir, handle, command string, since time.Time, lines int) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var only string
	written := 0
	for i := len(entries) - 1; i >= 0; i-- {
		name := entries[i].Name()
		if !strings.HasPrefix(name, "runsc.log.") || !strings.HasSuffix(name, "."+command+".txt") {
			continue
		}
		info, err := entries[i].Info()
		if err != nil || info.ModTime().Before(since.Add(-time.Second)) { // written before this start: another boot's
			continue
		}
		head, tail := headTail(filepath.Join(dir, name), info.Size())
		if written++; !strings.Contains(head, handle) {
			only = tail
			continue
		}
		return lastLines(tail, info.Size() > logTailBytes, lines)
	}
	if written == 1 {
		return lastLines(only, len(only) >= logTailBytes, lines)
	}
	return nil
}

func lastLines(tail string, cut bool, lines int) []string {
	out := strings.Split(strings.TrimRight(tail, "\n"), "\n")
	if cut && len(out) > 1 {
		out = out[1:] // the first line is cut
	}
	return out[max(0, len(out)-lines):]
}

// headTail reads the start and the end of a log file.
func headTail(path string, size int64) (head, tail string) {
	f, err := os.Open(path) //nolint:gosec // a log file in this component's own state directory
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	hb := make([]byte, min(size, logHeadBytes))
	n, _ := io.ReadFull(f, hb)
	tb := make([]byte, min(size, logTailBytes))
	m, _ := f.ReadAt(tb, size-int64(len(tb)))
	return string(hb[:n]), string(tb[:m])
}

// runsc's text log lines: "W1218 15:04:05.000000   1234 file.go:12] message".
var logPrefix = regexp.MustCompile(`^[A-Z]\d{4} [\d:.]+\s+\d+ \S+\] `)

// fatal is the reason a runsc process gave for stopping: its FATAL ERROR line
// (util.Fatalf), else the first line of a Go panic.
func fatal(lines []string) string {
	for _, mark := range []string{"FATAL ERROR: ", "panic: ", "fatal error: "} {
		for _, l := range lines {
			if i := strings.Index(l, mark); i >= 0 {
				return strings.TrimSpace(logPrefix.ReplaceAllString(l, ""))
			}
		}
	}
	return ""
}

// died: runsc reports that the sandbox process is gone.
func died(msg string) bool {
	return strings.Contains(msg, "sandbox exited before the container started") || strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "connecting to control server")
}

// explain turns a start that failed because the sandbox process died into
// what happened, why and how to fix it, with the lines to add to the
// workload's log. Any other failure (a start command that does not exist, a
// restore into different settings) is returned as it is: it explains itself.
// The boot check (check, nil for none) says whether this host boots sandboxes
// at all, and with which of this instance's settings it stops.
func explain(err error, boot, gofer []string, s *setup, check func() *checkResult) ([]string, error) {
	cause := fatal(boot)
	if cause == "" {
		cause = fatal(gofer)
	}
	if !died(err.Error()) && cause == "" {
		return nil, err
	}
	var res *checkResult
	if check != nil {
		res = check()
	}
	why, fix := "", usualFixes
	switch { // what the boot check found replaces the general advice
	case res != nil && res.Status == "warn":
		fix = "Kild's boot check on this host stops at the same kind of failure: " + res.Value + ". " + res.Detail + ". " + res.Fix
	case res != nil && res.Status == "ok":
		fix = "Kild's boot check passes on this host (it " + res.Value + "), so the cause is in this workload and not in the host: compare its image, memory limit, volumes and files with a workload that starts, and read the sandbox's last log lines in this workload's log"
	}
	switch {
	case strings.Contains(cause, "pivot_root failed"):
		why = "It could not confine itself (" + cause + "): this host's root filesystem is the initial ramdisk (rootfs), where Linux refuses pivot_root. Live, PXE and Unraid-style systems boot that way (gVisor issue 18058)"
		fix = "Run c/gvisor on a host installed to a disk, or run these workloads on c/container here"
	case strings.Contains(cause, "filling address space failed"):
		// pkg/sentry/platform/kvm/physical_map.go: kvm maps the whole guest address space up front; the Warning line before the panic gives the last mmap errno.
		why = "It uses the kvm platform, which reserves its whole address space when it boots, and this host refused (" + cause + "). A virtual-memory limit (ulimit -v), vm.overcommit_memory=2 or the CPU's address sizes can cause it"
		fix = "Set Platform to systrap (or auto) in the c/gvisor settings and start this again: systrap needs no KVM and works on any host"
	case cause != "":
		why = "Its own log says: " + cause
	case s.logDir == "":
		why = "Why is not known, because runsc's logs are not kept: " + firstOf(s.noLogs, "debugLogs is off in the c/gvisor settings; turn it on and start this again")
	case len(boot) == 0:
		why = "It left no log in " + s.logDir + ", so it stopped before it could write one (the call that failed is only the first thing runsc asks the sandbox, not the cause)"
	default:
		why = "It logged no fatal error; its last lines are in this workload's log (the call that failed is only the first thing runsc asks the sandbox, not the cause)"
	}
	var lines []string
	if len(boot) > 0 {
		lines = append(append(lines, fmt.Sprintf("gVisor's sandbox process logged (last %d lines, from %s):", len(boot), s.logDir)), boot...)
	}
	if c := fatal(gofer); c != "" {
		lines = append(lines, "gVisor's gofer process logged: "+c)
	}
	run := ""
	if c := s.checkCommand(); c != "" {
		run = " To see every step on the host yourself, run `" + c + "` (it prints the host's details and the newest sandbox log, boots throwaway sandboxes one step at a time, says which step fails, and removes what it made)."
	}
	return lines, fmt.Errorf("gVisor's sandbox process died while it booted, so this never started. %s. %s.%s runsc said: %w", why, fix, run, err)
}

// usualFixes are the host causes of a sandbox that cannot boot, each with its fix.
var usualFixes = "The usual causes: the host is itself a container (LXC, OpenVZ, Docker) or forbids user namespaces, so run Kild's agent on a VM or a real machine; " +
	"its kernel does not support the platform, so set platform to ptrace in the c/gvisor settings; " +
	"or this runsc release is faulty or its helper programs come from another release, so install the latest one (" + hostreq.Runsc.DocsURL + ")"

var plainArg = regexp.MustCompile(`^[A-Za-z0-9_./:=,@%+-]+$`)

// arg quotes s as one word of a command shown in a message.
func arg(s string) string {
	if plainArg.MatchString(s) {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(s) + `"`
}
