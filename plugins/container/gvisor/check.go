package gvisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/plugins/hostreq"
)

// The boot check (D143). A sandbox that dies while it boots only shows as
// runsc's first call to it being reset (diagnose.go), and `runsc do true`
// passing proves little: `do` always uses a memory overlay and the host's
// root, joins no prepared network namespace and sets no cgroup limits. So
// c/gvisor writes a script that boots throwaway sandboxes the way this
// instance does, adding one thing per step, and says which step fails:
//
//	boot     runsc do true, no network
//	rootfs   an OCI bundle with this instance's root filesystem overlay
//	network  the same in a network namespace with an addressed interface
//	limits   the same in a cgroup with a memory and a process limit
//
// The component runs it when it starts (a warning in its log, never an
// error), the Doctor shows its result (the kild.selftest fingerprint
// attribute), a failed start quotes it, and its command is offered to the
// owner. Everything it makes is named kild-diag-* and removed again; the
// test interface is a veth pair with both ends inside the throwaway
// namespace, so the host's own interfaces, routes and firewall are untouched
// (`runsc do --network=sandbox` would add iptables rules and turn on
// forwarding, which is why it is not used).

const (
	checkName = "kild-gvisor-check"
	checkMark = "KILD-CHECK"
	// selfTestAttr is the fingerprint attribute the Doctor reads (core/doctor SelfTestAttr).
	selfTestAttr = "kild.selftest"

	defaultCheckTimeoutMs = 20000
	defaultCheckCacheSecs = 600
	defaultCheckMemoryMiB = 1024
	defaultNetTimeoutMs   = 5000
)

// checkSteps in the order they run; each adds one thing to the one before.
var checkSteps = []string{"boot", "rootfs", "network", "limits"}

// checkTemplate is the script; @NAME@ marks are filled in by checkScript.
const checkTemplate = `#!/bin/sh
# Written by Kild's c/gvisor (D143); rewritten on every start of the component.
# Boots throwaway gVisor sandboxes the way this instance does, one step at a
# time, and prints which step fails with what the sandbox logged. Everything it
# makes is named kild-diag-* and removed when it ends; the host's interfaces,
# routes and firewall are not touched.
#   sudo sh @SELF@ [boot] [rootfs] [network] [limits]      no argument: every step
#   boot     an empty sandbox without network (runsc do true)
#   rootfs   an OCI bundle with this instance's root filesystem overlay
#   network  the same inside a network namespace with an addressed interface
#   limits   the same inside a cgroup with a memory and a process limit
set -u
runsc=@RUNSC@
state=@STATE@
logs=@LOGS@
tmo=${KILD_CHECK_TIMEOUT:-@TIMEOUT@}
steps=${*:-@STEPS@}
id="kild-diag-$$"
failed=''
say() { echo "@MARK@ $*"; }
t() { if command -v timeout >/dev/null 2>&1; then timeout -k 5 "$tmo" "$@"; else "$@"; fi; }

[ "$(id -u)" = 0 ] || { say setup FAIL "this needs root: run it as sudo sh $0"; exit 1; }
d=$(mktemp -d "$state/kild-diag.XXXXXX") || { say setup FAIL "no directory could be made in $state: is the disk full or read-only?"; exit 1; }
cleanup() {
  ip netns del "$id" 2>/dev/null
  rmdir "/sys/fs/cgroup/$id" 2>/dev/null
  rm -rf "$d"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
# What a run that was killed left behind.
for n in $(ip netns list 2>/dev/null | grep -o '^kild-diag-[0-9]*'); do kill -0 "${n#kild-diag-}" 2>/dev/null || ip netns del "$n" 2>/dev/null; done
for o in "$state"/kild-diag.*; do [ "$o" = "$d" ] || [ ! -d "$o" ] || [ -n "$(find "$o" -maxdepth 0 -mmin -60 2>/dev/null)" ] || rm -rf "$o"; done

echo "== host =="
"$runsc" --version 2>&1 | head -n 3
uname -srm
grep PRETTY_NAME /etc/os-release 2>/dev/null
echo "virtualization: $(systemd-detect-virt 2>&1)"
echo "filesystems: / is $(findmnt -no FSTYPE / 2>&1), $state is on $(findmnt -no FSTYPE -T "$state" 2>&1)"
echo "cpus: $(nproc 2>&1); $(grep -E 'MemTotal|MemAvailable' /proc/meminfo | tr -s ' \n' ' ')"
echo "cgroup controllers: $(cat /sys/fs/cgroup/cgroup.controllers 2>&1)"
sysctl user.max_user_namespaces kernel.unprivileged_userns_clone kernel.apparmor_restrict_unprivileged_userns 2>/dev/null
echo 'runsc flags of this instance:' @FLAGS@
if [ -n "$logs" ]; then
  last=$(ls -t "$logs"/*.boot.txt 2>/dev/null | head -n 1)
  if [ -n "$last" ]; then
    echo "== the newest sandbox log Kild kept: $last =="
    grep -E 'FATAL|panic:|fatal error:' "$last" | tail -n 5
    tail -n @LINES@ "$last"
  fi
fi
echo "== steps =="

# on STEP: whether to run it.
on() {
  case " $steps " in *" $1 "*) ;; *) return 1 ;; esac
  [ -z "$failed" ] && return 0
  say "$1" SKIP "the $failed step failed"
  return 1
}
# report STEP EXIT DIR: DIR holds the command's output and its logs/.
report() {
  if [ "$2" -eq 0 ]; then say "$1" PASS; return; fi
  failed=$1
  if [ "$2" -eq 124 ] || [ "$2" -eq 137 ]; then say "$1" FAIL "no answer within ${tmo}s"; else say "$1" FAIL "runsc exit code $2"; fi
  {
    grep -hE 'FATAL|panic:|fatal error:' "$3"/logs/*.txt 2>/dev/null | tail -n 5
    tail -n 5 "$3/out" 2>/dev/null
    f=$(ls -t "$3"/logs/*.boot.txt 2>/dev/null | head -n 1)
    [ -n "$f" ] && tail -n @LINES@ "$f"
  } | while IFS= read -r l; do say "$1" LOG "$l"; done
}
# bundle STEP NETWORK-FLAG NAMESPACE-JSON LINUX-JSON: run /bin/true from an OCI bundle.
bundle() {
  b="$d/$1"; mkdir -p "$b/rootfs" "$b/logs"; m=''
  for p in usr bin sbin lib lib64; do
    if [ -L "/$p" ]; then cp -P "/$p" "$b/rootfs/$p"
    elif [ -d "/$p" ]; then mkdir "$b/rootfs/$p"; m="$m{\"destination\":\"/$p\",\"type\":\"bind\",\"source\":\"/$p\",\"options\":[\"rbind\",\"ro\"]},"; fi
  done
  cat >"$b/config.json" <<EOF
{"ociVersion":"1.0.2","process":{"args":["/bin/true"],"cwd":"/","env":["PATH=/usr/sbin:/usr/bin:/sbin:/bin"],"user":{"uid":0,"gid":0}},
"root":{"path":"rootfs"},"hostname":"kild-diag","mounts":[${m%,}],
"linux":{"namespaces":[{"type":"pid"},{"type":"ipc"},{"type":"uts"},{"type":"mount"},$3]$4}}
EOF
  t "$runsc" --root "$b/state" @BASE@ @OVERLAY@ "$2" --debug --debug-log="$b/logs/" run --bundle "$b" "$id-$1" >"$b/out" 2>&1
  report "$1" $? "$b"
}
# net: make or refresh the test namespace. runsc takes the interface's address away each time it starts.
net() {
  [ -e "/run/netns/$id" ] || ip netns add "$id" || return
  ip -n "$id" link show eth0 >/dev/null 2>&1 || ip -n "$id" link add eth0 type veth peer name kild-diag-peer || return
  ip -n "$id" link set lo up && ip -n "$id" link set eth0 up && ip -n "$id" addr replace 192.0.2.2/24 dev eth0 && ip -n "$id" route replace default via 192.0.2.1
}

if on boot; then
  mkdir -p "$d/boot/logs"
  t "$runsc" --root "$d/boot/state" @BASE@ --network=none --debug --debug-log="$d/boot/logs/" do true >"$d/boot/out" 2>&1
  report boot $? "$d/boot"
fi
if on rootfs; then
  bundle rootfs --network=none '{"type":"network"}' ''
fi
ns='{"type":"network"}'; nf=--network=none
if on network; then
  if [ @NETWORK@ = none ]; then say network SKIP "network is none in the c/gvisor settings"
  elif ! command -v ip >/dev/null 2>&1; then say network SKIP "the ip command is not installed: apt-get install iproute2"
  elif ! e=$(net 2>&1); then say network SKIP "the test network namespace could not be made: $e"
  else
    ns="{\"type\":\"network\",\"path\":\"/run/netns/$id\"}"; nf=@NETFLAG@
    bundle network "$nf" "$ns" ''
  fi
fi
if on limits; then
  [ "$nf" = --network=none ] || net >/dev/null 2>&1
  bundle limits "$nf" "$ns" ",\"cgroupsPath\":\"/$id\",\"resources\":{\"memory\":{\"limit\":@MEMORY@,\"swap\":@MEMORY@},\"pids\":{\"limit\":@PIDS@}}"
fi
if [ -z "$failed" ]; then say done PASS; else say done FAIL "$failed"; exit 1; fi
`

// checkScript is the boot check for one resolved setup.
func checkScript(s *setup, self string) string {
	var base []string
	overlay, network := "--overlay2=root:self", "--network=sandbox"
	for _, f := range s.flags {
		switch {
		case strings.HasPrefix(f, "--overlay2="):
			overlay = f
		case strings.HasPrefix(f, "--network="):
			network = f
		case strings.HasPrefix(f, "--debug"): // the script keeps its own logs
		default:
			base = append(base, shellQuote(f))
		}
	}
	return strings.NewReplacer(
		"@SELF@", self, "@MARK@", checkMark,
		"@RUNSC@", shellQuote(s.runsc), "@STATE@", shellQuote(s.stateDir), "@LOGS@", shellQuote(s.logDir),
		"@TIMEOUT@", strconv.Itoa(max(1, int(s.stepTimeout/time.Second))), "@STEPS@", shellQuote(strings.Join(checkSteps, " ")),
		"@FLAGS@", shellQuote(strings.Join(s.flags, " ")), "@LINES@", strconv.Itoa(max(1, s.lines)),
		"@BASE@", strings.Join(base, " "), "@OVERLAY@", shellQuote(overlay),
		"@NETFLAG@", shellQuote(network), "@NETWORK@", shellQuote(strings.TrimPrefix(network, "--network=")),
		"@MEMORY@", strconv.FormatInt(int64(max(64, s.memMiB))<<20, 10), "@PIDS@", strconv.FormatUint(uint64(max(16, s.pids)), 10),
	).Replace(checkTemplate)
}

// checkStep is one step's outcome as the script printed it.
type checkStep struct {
	name, state, note string // state: PASS | FAIL | SKIP
	log               []string
}

// parseCheck reads the script's marked lines; everything else is for people.
func parseCheck(out string) []checkStep {
	var steps []checkStep
	for _, l := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(l, "\r"), checkMark+" ")
		if !ok {
			continue
		}
		f := strings.SplitN(rest, " ", 3)
		if len(f) < 2 {
			continue
		}
		note := ""
		if len(f) == 3 {
			note = f[2]
		}
		if f[1] == "LOG" {
			if n := len(steps); n > 0 && steps[n-1].name == f[0] {
				steps[n-1].log = append(steps[n-1].log, note)
			}
			continue
		}
		if f[0] != "done" && slices.Contains([]string{"PASS", "FAIL", "SKIP"}, f[1]) {
			steps = append(steps, checkStep{name: f[0], state: f[1], note: note})
		}
	}
	return steps
}

// checkResult is the boot check's verdict, in the shape of a Doctor check
// (the kild.selftest fingerprint attribute).
type checkResult struct {
	Status  string `json:"status"` // ok | warn | skip
	Value   string `json:"value"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Command string `json:"command,omitempty"`
	Step    string `json:"step,omitempty"` // the step that failed
	at      time.Time
}

// verdict turns the script's steps into what happened, why and how to fix it.
func verdict(steps []checkStep, runErr error, s *setup) *checkResult {
	r := &checkResult{Status: "warn", Command: s.checkCommand(), at: time.Now()}
	var passed, skipped []string
	for _, st := range steps {
		switch st.state {
		case "PASS":
			passed = append(passed, st.name)
		case "SKIP":
			skipped = append(skipped, st.name+" ("+st.note+")")
		case "FAIL":
			cause := fatal(st.log)
			if cause == "" {
				cause = st.note
				if n := len(st.log); n > 0 {
					cause += "; its last line: " + strings.TrimSpace(logPrefix.ReplaceAllString(st.log[n-1], ""))
				}
			}
			r.Step = st.name
			r.Value, r.Detail, r.Fix = explainStep(st.name, cause, s)
			return r
		}
	}
	if len(passed) == 0 {
		r.Value = "the boot check did not run"
		r.Detail = "The script that boots a throwaway sandbox gave no result"
		if runErr != nil {
			r.Detail += " (" + runErr.Error() + ")"
		}
		r.Fix = "Run it on the host to see why. It needs a POSIX sh, and root"
		return r
	}
	r.Status, r.Value = "ok", "boots a sandbox ("+strings.Join(passed, ", ")+")"
	if len(skipped) > 0 {
		r.Detail = "Not checked: " + strings.Join(skipped, "; ") + "."
	}
	return r
}

// explainStep is the what, why and fix of the first step that failed. Each
// step adds one thing to the one before, so that thing is the cause.
func explainStep(step, cause string, s *setup) (what, why, fix string) {
	overlay, network := "root:self", "sandbox"
	for _, f := range s.flags {
		if v, ok := strings.CutPrefix(f, "--overlay2="); ok {
			overlay = v
		}
		if v, ok := strings.CutPrefix(f, "--network="); ok {
			network = v
		}
	}
	switch step {
	case "setup":
		return "the boot check could not start", "The check needs root and a writable state directory: " + cause, "Run Kild's agent as root (the systemd unit does), and free space in " + s.stateDir
	case "boot":
		return "gVisor cannot boot a sandbox on this host", "An empty sandbox without network did not start (runsc do true): " + cause, usualFixes
	case "rootfs":
		return "gVisor does not boot with this instance's root filesystem overlay", fmt.Sprintf("An empty sandbox boots, but a container with overlay %s whose files are under %s does not: %s", overlay, s.stateDir, cause),
			"Set overlay to root:memory in the c/gvisor settings (writes to the root filesystem then count against the workload's memory limit), or keep Kild's data directory on ext4 or XFS, then restart the component"
	case "network":
		return "gVisor does not boot with a network interface on this host", fmt.Sprintf("A container without network boots, but one inside a network namespace with an addressed interface (network %s) does not: %s", network, cause),
			"Add --gso=false, then also --software-gso=false, under More runsc flags in the c/gvisor settings and restart the component (they turn off the packet offloads gVisor asks the interface for). " +
				"If neither helps, set network to host (the host kernel's network stack inside the workload's own namespace: weaker isolation, and HTTP health checks work), or install another runsc release (" + hostreq.Runsc.DocsURL + ")"
	case "limits":
		return "gVisor does not boot inside a cgroup with limits on this host", fmt.Sprintf("A container with a network boots, but one in a cgroup limited to %d MiB of memory and %d processes does not: %s", max(64, s.memMiB), max(16, s.pids), cause),
			"Check that the memory and pids controllers are on (`cat /sys/fs/cgroup/cgroup.controllers`) and whether the kernel killed it for memory (`journalctl -k --since -10min | grep -i -E 'oom|killed process'`); " +
				"then raise defaultPids in the c/gvisor settings or the workload's memory limit"
	}
	return "gVisor's boot check failed at " + step, cause, usualFixes
}

// checkCommand is what the owner runs on the host to see every step.
func (s *setup) checkCommand() string {
	if s.check == "" {
		return ""
	}
	return "sudo sh " + arg(s.check)
}

// writeCheck writes the script next to the wrapper; "" when it cannot.
func writeCheck(s *setup, dir string) string {
	p := filepath.Join(dir, checkName)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(checkScript(s, p)), 0o700); err != nil { //nolint:gosec // a script for root, in this component's own state directory
		return ""
	}
	if err := os.Rename(tmp, p); err != nil {
		return ""
	}
	return p
}

// bootCheck returns the boot check's verdict: the cached one while it is
// newer than bootCheckCacheSeconds (fresh: only when it passed), else it runs
// the script. One run at a time.
func (g *gv) bootCheck(ctx context.Context, fresh bool) *checkResult {
	s := g.s.Load()
	switch {
	case s == nil:
		return &checkResult{Status: "skip", Value: "not started", Detail: "c/gvisor has not finished starting."}
	case s.mode == "off":
		return &checkResult{Status: "skip", Value: "off", Detail: "bootCheck is off in the c/gvisor settings."}
	case runtime.GOOS != "linux" || s.check == "":
		return &checkResult{Status: "skip", Value: "not available", Detail: "The boot check's script could not be written to " + s.stateDir + "."}
	}
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	if c := g.checked; c != nil && time.Since(c.at) < s.cacheFor && (!fresh || c.Status == "ok") {
		return c
	}
	args := []string{s.check}
	n := len(checkSteps)
	if s.mode == "boot" {
		args, n = append(args, "boot"), 1
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(n)*(s.stepTimeout+10*time.Second))
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", args...)                           //nolint:gosec // the script this component wrote
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // its trap removes what it made
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = append(os.Environ(), "KILD_CHECK_TIMEOUT="+strconv.Itoa(max(1, int(s.stepTimeout/time.Second))))
	out, err := cmd.Output()
	if ctx.Err() != nil { // stopped by the caller or the overall limit: the steps that passed are no verdict, so none is kept
		return &checkResult{Status: "warn", Value: "the boot check did not finish", Detail: "It was stopped before its last step answered (" + ctx.Err().Error() + ")",
			Fix: "Run it on the host to see at which step it stops", Command: s.checkCommand()}
	}
	g.checked = verdict(parseCheck(string(out)), err, s)
	return g.checked
}

// autoCheck runs the boot check once the component has started and writes
// the outcome to its log. It never fails the component.
func (g *gv) autoCheck() {
	r := g.bootCheck(context.Background(), true)
	switch r.Status {
	case "ok":
		g.logger().Info("gVisor boot check passed", "result", r.Value, "notChecked", r.Detail)
	case "warn":
		g.logger().Warn("gVisor boot check failed: workloads on this instance will probably not start", "what", r.Value, "why", r.Detail, "fix", r.Fix, "run", r.Command)
	}
}

// fingerprint adds the verdict for the Doctor.
func (g *gv) fingerprint(ctx context.Context, attrs map[string]string) {
	if data, err := json.Marshal(g.bootCheck(ctx, true)); err == nil {
		attrs[selfTestAttr] = string(data)
	}
}
