// Package gvisor is c/gvisor (docs/05-runtime-backends.md "c/gvisor", D11,
// D90): workloads in gVisor sandboxes, the recommended backend for untrusted
// code on hosts without /dev/kvm, and the runtime under Kild's sandboxes.
//
// It is c/container's runtime library (containerd 2, the host image service,
// logs, mounts, probes, exec, Watch, Recover) with runsc as the OCI runtime:
// containerd's runc v2 shim runs a small wrapper this component writes, which
// passes runsc its flags (platform, overlay, network). That is how Docker runs
// gVisor, and it is what gives checkpoint and restore: the runc shim
// implements containerd's Checkpoint by running `runsc checkpoint`, and a task
// created with a checkpoint path is started with `runsc restore`, while the
// dedicated io.containerd.runsc.v1 shim does not implement Checkpoint (gVisor
// issue #11810). Sandboxes use it for pause, resume and snapshots (core/sandbox).
//
// Platform: systrap by default (gVisor's own default), which needs no
// virtualisation and works on any VPS; kvm only when chosen. auto used to pick
// kvm whenever /dev/kvm opened, but kvm's sentry panics "filling address space
// failed" on hosts where it can't reserve its address space (an Ubuntu 26.04 /
// Linux 7.0 bare-metal host did, D145), so it is opt-in. Files go through tools inside the sandbox, since
// its root filesystem lives in the sentry, not on the host.
package gvisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/hostreq"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "c/gvisor"

func init() { sdk.Register(ID, New) }

// Config is c/gvisor's own part of the instance config; the rest is
// c/container's (container.Config), read from the same object.
type Config struct {
	Runsc          string   `json:"runsc"`
	Platform       string   `json:"platform"` // auto | systrap | kvm | ptrace
	Overlay        string   `json:"overlay"`  // runsc --overlay2
	Network        string   `json:"network"`  // sandbox | host | none
	RunscFlags     []string `json:"runscFlags"`
	VersionTimeout int      `json:"versionTimeoutMs"`
	// Why a start failed (diagnose.go, D139).
	DebugLogs        *bool  `json:"debugLogs"` // nil: on
	DebugLogCommands string `json:"debugLogCommands"`
	DebugLogKeep     int    `json:"debugLogKeep"`
	StartLogLines    int    `json:"startLogLines"`
	// The addresses runsc takes away (netns.go) and the boot check (check.go), D143.
	KeepNetwork        *bool  `json:"keepNetworkAddresses"` // nil: on
	NetworkTimeout     int    `json:"networkRestoreTimeoutMs"`
	BootCheck          string `json:"bootCheck"` // full | boot | off
	BootCheckTimeout   int    `json:"bootCheckTimeoutMs"`
	BootCheckCache     *int   `json:"bootCheckCacheSeconds"` // nil: the default; 0: never reuse a result
	BootCheckMemoryMiB int    `json:"bootCheckMemoryMiB"`
}

// gvisorProps are added to c/container's schema.
const gvisorProps = `{
  "runsc": {"type": "string", "default": "runsc", "title": "runsc binary", "description": "Name on PATH or absolute path of gVisor's runsc. Install it with the command the add form shows for this host (gVisor's apt repository on Debian and Ubuntu, its release binary elsewhere): https://gvisor.dev/docs/user_guide/install/", "x-ui": {"group": "gVisor", "order": 1}},
  "platform": {"type": "string", "default": "auto", "enum": ["auto", "systrap", "kvm", "ptrace"], "title": "Platform",
    "description": "How the sandbox intercepts system calls. auto: systrap, which works on any VPS with no virtualisation. kvm can be faster on bare metal with /dev/kvm, but fails on some hosts (\"filling address space failed\"); choose it only after a sandbox starts with it. ptrace is the slow fallback for old kernels.", "x-ui": {"group": "gVisor", "order": 2}},
  "overlay": {"type": "string", "default": "root:self", "enum": ["root:self", "root:memory", "none"], "title": "Root filesystem overlay",
    "description": "Where writes to the root filesystem go (runsc --overlay2). root:self: a file next to the root filesystem (default, saved by checkpoints); root:memory: sandbox memory (counts against its memory limit); none: straight to the host (checkpoints then miss them).", "x-ui": {"group": "gVisor", "order": 3, "advanced": true}},
  "network": {"type": "string", "default": "sandbox", "enum": ["sandbox", "host", "none"], "title": "Network stack",
    "description": "sandbox: gVisor's own network stack (strongest isolation; HTTP health checks and port forwarding cannot reach it, use a command health check). host: the host kernel's stack inside the workload's network namespace. none: loopback only.", "x-ui": {"group": "gVisor", "order": 4}},
  "runscFlags": {"type": "array", "items": {"type": "string", "pattern": "^--[a-z0-9-]+(=.*)?$"}, "default": [], "title": "More runsc flags",
    "description": "Passed to every runsc command, e.g. --directfs=false or --debug. See runsc flags.", "x-ui": {"group": "gVisor", "order": 5, "advanced": true, "widget": "stringlist"}},
  "versionTimeoutMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 600000, "title": "runsc check timeout", "description": "How long runsc --version may take when the component starts.", "x-ui": {"group": "gVisor", "order": 6, "unit": "ms", "advanced": true}},
  "debugLogs": {"type": "boolean", "default": true, "title": "Keep runsc's logs",
    "description": "runsc writes its own log and its sandbox's into this instance's state directory (runsc --debug-log). When a workload does not start, the sandbox's last lines go into the workload's log and the error names the cause. Off: runsc discards them, and a sandbox that dies while it boots leaves no reason. For full detail add --debug under More runsc flags.", "x-ui": {"group": "Diagnostics", "order": 90}},
  "debugLogCommands": {"type": "string", "default": "boot,gofer,create,start,restore,checkpoint", "pattern": "^!?[a-z-]+(,[a-z-]+)*$", "title": "runsc commands logged",
    "description": "Which runsc commands keep a log (runsc --debug-command). The default is everything a start runs; state and events run all the time and would push those out. A leading ! means every command except the ones listed.", "x-ui": {"group": "Diagnostics", "order": 91, "advanced": true}},
  "debugLogKeep": {"type": "integer", "default": 200, "minimum": 10, "maximum": 100000, "title": "runsc log files kept",
    "description": "Each start writes about four small files; the oldest are deleted when a workload starts.", "x-ui": {"group": "Diagnostics", "order": 92, "advanced": true}},
  "startLogLines": {"type": "integer", "default": 30, "minimum": 1, "maximum": 500, "title": "Sandbox log lines on a failed start",
    "description": "How many of the sandbox's last log lines are copied into the workload's log when it does not start.", "x-ui": {"group": "Diagnostics", "order": 93, "advanced": true}},
  "bootCheck": {"type": "string", "default": "full", "enum": ["full", "boot", "off"], "title": "Boot check",
    "description": "When the component starts, and when the Doctor or a failed start asks, c/gvisor boots throwaway sandboxes on this host and reports which step fails: an empty sandbox; this instance's root filesystem overlay; a network namespace with an interface; a cgroup with limits. It only warns (the component's log, the Doctor), and removes everything it makes (named kild-diag-*). boot: the first step only. off: never.", "x-ui": {"group": "Diagnostics", "order": 94}},
  "bootCheckTimeoutMs": {"type": "integer", "default": 20000, "minimum": 1000, "maximum": 600000, "title": "Boot check step timeout", "description": "How long each step of the boot check may take before it counts as failed.", "x-ui": {"group": "Diagnostics", "order": 95, "unit": "ms", "advanced": true}},
  "bootCheckCacheSeconds": {"type": "integer", "default": 600, "minimum": 0, "maximum": 86400, "title": "Boot check result kept for", "description": "A failed start reuses a boot check result this recent instead of running it again; the Doctor reuses one that passed. 0: always run it.", "x-ui": {"group": "Diagnostics", "order": 96, "unit": "s", "advanced": true}},
  "bootCheckMemoryMiB": {"type": "integer", "default": 1024, "minimum": 64, "maximum": 1048576, "title": "Boot check memory limit", "description": "The memory limit of the boot check's last step (its process limit is the default process limit). Set it to what your smallest sandbox or service gets.", "x-ui": {"group": "Diagnostics", "order": 97, "unit": "MiB", "advanced": true}},
  "keepNetworkAddresses": {"type": "boolean", "default": true, "title": "Put network addresses back before each start",
    "description": "gVisor's network stack takes the addresses off the interface in a workload's network namespace every time it starts, and never returns them, so a second start in the same namespace (a retry, a resume from a pause, a restore) would have loopback only. On: c/gvisor remembers them and puts them back before each start. Needs the ip command (iproute2).", "x-ui": {"group": "gVisor", "order": 7, "advanced": true}},
  "networkRestoreTimeoutMs": {"type": "integer", "default": 5000, "minimum": 100, "maximum": 120000, "title": "Network restore timeout", "description": "How long reading and putting back a namespace's addresses may take before a start goes on without it.", "x-ui": {"group": "gVisor", "order": 8, "unit": "ms", "advanced": true}}
}`

// dropped are c/container settings that mean nothing here.
var dropped = []string{"runtime", "allowedRuntimes", "emulation", "emulatedArchitectures", "binfmtDir"}

// instanceSchema is c/container's with gVisor's settings, its own defaults
// (namespace, no user namespaces: the sandbox is the boundary) and without
// the runtime and emulation settings.
var instanceSchema = func() []byte {
	var sc map[string]any
	if err := json.Unmarshal(container.InstanceSchema(), &sc); err != nil {
		panic(err)
	}
	sc["title"] = "gVisor sandboxes (containerd + runsc)"
	props := sc["properties"].(map[string]any)
	for _, k := range dropped {
		delete(props, k)
	}
	props["namespace"].(map[string]any)["default"] = "kild-gvisor"
	ns := props["userNamespaces"].(map[string]any)
	ns["default"] = false
	ns["description"] = "Off by default: the gVisor sandbox is the isolation boundary, and its sentry already runs unprivileged."
	var extra map[string]any
	if err := json.Unmarshal([]byte(gvisorProps), &extra); err != nil {
		panic(err)
	}
	for k, v := range extra {
		props[k] = v
	}
	out, err := json.Marshal(sc)
	if err != nil {
		panic(err)
	}
	return out
}()

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	g := &gv{log: env.Logger, auto: true}
	return container.NewFlavor(container.Flavor{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "gVisor sandboxes", Icon: "shield",
			Description:    "Runs workloads inside gVisor sandboxes (runsc): a user-space kernel between them and the host, no KVM needed. Pause, resume and snapshots through checkpoints. For untrusted code and Kild's sandboxes.",
			DocsURL:        "https://gvisor.dev/docs/",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides:     []string{"netns", "exec.tty", "restart-survival", "volume.dir", "checkpoint", "sandbox"},
			Requirements: []require.Requirement{hostreq.Runsc, hostreq.Containerd},
		},
		Runtime:      g.runtime,
		Capabilities: g.capabilities,
		Validate:     g.validate,
		ExecFiles:    true,
		Checkpoints:  true,
		Starting:     g.starting,
		StartFailed:  g.startFailed,
		Fingerprint:  g.fingerprint,
		GPU:          g.gpuCheck,
		NoGPUParts:   "gVisor cannot give a part of a card (MIG) to a sandbox. Run the service on c/container, or give the card out as a whole",
	})(env)
}

type gv struct {
	cfg sdk.Config[Config]
	hooks
	log  *slog.Logger
	auto bool // run the boot check when the runtime is resolved (New sets it)

	checkMu sync.Mutex
	checked *checkResult // the boot check's last verdict
}

func (g *gv) logger() *slog.Logger {
	if g.log != nil {
		return g.log
	}
	return slog.Default()
}

// startFailed is container.Flavor.StartFailed, with the boot check's verdict.
func (g *gv) startFailed(handle string, since time.Time, err error) ([]string, error) {
	return g.hooks.startFailed(handle, since, err, func() *checkResult { return g.bootCheck(context.Background(), false) })
}

// runtime checks runsc and writes the wrapper the runc shim executes.
func (g *gv) runtime(ctx context.Context, cc container.Config, raw json.RawMessage, stateDir string) (string, error) {
	c, err := g.cfg.Set(raw)
	if err != nil {
		return "", err
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return "", fmt.Errorf("gVisor runs on amd64 and arm64 hosts only, and this one is %s. Use c/container here", runtime.GOARCH)
	}
	runsc, err := exec.LookPath(firstOf(c.Runsc, "runsc"))
	if err != nil {
		return "", fmt.Errorf("runsc (gVisor) is not installed or not on PATH (%w). %s; or set runsc to its absolute path", err, hostreq.Runsc.Fix())
	}
	if runsc, err = filepath.Abs(runsc); err != nil {
		return "", err
	}
	vctx, cancel := context.WithTimeout(ctx, time.Duration(max(100, c.VersionTimeout))*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(vctx, runsc, "--version").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%s --version failed (%v: %s). Is it built for this machine's architecture (%s)? Reinstall runsc", runsc, err, strings.TrimSpace(string(out)), runtime.GOARCH)
	}
	if stateDir == "" {
		return "", errors.New("c/gvisor needs a state directory for its runsc wrapper, logs and checkpoints; the host gave none")
	}
	dir := filepath.Join(stateDir, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// runsc keeps its logs when this release takes the flags; every flag is checked now, not by the first workload.
	set := &setup{runsc: runsc, keep: firstInt(c.DebugLogKeep, defaultLogKeep), lines: firstInt(c.StartLogLines, defaultStartLines), stateDir: stateDir,
		network: firstOf(c.Network, "sandbox"), keepNet: c.KeepNetwork == nil || *c.KeepNetwork, netTimeout: time.Duration(firstInt(c.NetworkTimeout, defaultNetTimeoutMs)) * time.Millisecond,
		mode: firstOf(c.BootCheck, "full"), stepTimeout: time.Duration(firstInt(c.BootCheckTimeout, defaultCheckTimeoutMs)) * time.Millisecond,
		cacheFor: defaultCheckCacheSecs * time.Second, memMiB: firstInt(c.BootCheckMemoryMiB, defaultCheckMemoryMiB), pids: cc.DefaultPids}
	if c.BootCheckCache != nil {
		set.cacheFor = time.Duration(max(0, *c.BootCheckCache)) * time.Second
	}
	base := flags(*c)
	check := func(fl []string) (string, error) {
		out, err := exec.CommandContext(vctx, runsc, append(slices.Clone(fl), "--version")...).CombinedOutput() //nolint:gosec // the configured runsc and its configured flags
		return strings.TrimSpace(string(out)), err
	}
	logDir := filepath.Join(stateDir, logDirName)
	if dbg := debugFlags(*c, logDir); dbg == nil {
		set.flags = base
	} else if err := os.MkdirAll(logDir, 0o700); err != nil {
		set.flags, set.noLogs = base, fmt.Sprintf("%s could not be created (%v)", logDir, err)
	} else if out, err := check(append(dbg, base...)); err != nil {
		set.flags, set.noLogs = base, fmt.Sprintf("this runsc does not take --debug-log and --debug-command (%s); update runsc, or correct debugLogCommands in the c/gvisor settings", firstLine(out))
	} else {
		set.flags, set.logDir = append(dbg, base...), logDir
	}
	if set.logDir == "" {
		if out, err := check(base); err != nil {
			return "", fmt.Errorf("%s does not accept the flags c/gvisor passes it (%s): %s. Correct platform, overlay, network and More runsc flags in the c/gvisor settings (%s --help lists the flags of this release), or update runsc",
				runsc, strings.Join(base, " "), firstLine(out), runsc)
		}
	}
	set.check = writeCheck(set, dir)
	g.s.Store(set)
	g.checkMu.Lock()
	g.checked = nil // the settings may have changed
	g.checkMu.Unlock()
	if g.auto && set.mode != "off" {
		go g.autoCheck()
	}
	wrapper := filepath.Join(dir, "runsc-kild")
	tmp := wrapper + ".tmp"
	if err := os.WriteFile(tmp, []byte(wrapperScript(runsc, set.flags)), 0o755); err != nil { //nolint:gosec // an executable the shim runs
		return "", err
	}
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // as above
		return "", err
	}
	if err := os.Rename(tmp, wrapper); err != nil {
		return "", err
	}
	return wrapper, nil
}

// platform resolves auto to systrap; kvm is opt-in (see the package comment).
func platform(want string) string {
	switch want {
	case "systrap", "kvm", "ptrace":
		return want
	}
	return "systrap"
}

// flags are the runsc global flags every command gets.
func flags(c Config) []string {
	out := []string{"--platform=" + platform(c.Platform), "--overlay2=" + firstOf(c.Overlay, "root:self"), "--network=" + firstOf(c.Network, "sandbox")}
	for _, f := range c.RunscFlags {
		if f = strings.TrimSpace(f); strings.HasPrefix(f, "--") && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// wrapperScript execs runsc with flags before the shim's own arguments.
func wrapperScript(runsc string, flags []string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Written by Kild's c/gvisor (D90). containerd's runc v2 shim runs this as its OCI runtime;\n# it adds runsc's flags. Rewritten on every start of the component.\nexec ")
	b.WriteString(shellQuote(runsc))
	for _, f := range flags {
		b.WriteString(" " + shellQuote(f))
	}
	b.WriteString(" \"$@\"\n")
	return b.String()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstInt(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return l
}

func (g *gv) capabilities(caps *containerv1.Capabilities) {
	caps.Isolation = containerv1.Isolation_ISOLATION_SANDBOX
	caps.EmulatedArchitectures = nil // gVisor does not run under user-mode emulation (D12)
	caps.PortForward = caps.PortForward && g.cfg.Get().Network == "host"
	caps.LiveFileReload = false // the sentry caches file mounts; a rewrite needs a restart
}

func (g *gv) validate(spec *containerv1.WorkloadSpec, d *componentv1.Diagnostics) {
	errs := d.Errors[:0]
	for _, e := range d.Errors {
		if e.Path != "/architecture" { // c/container's message would offer emulation, which gVisor has not
			errs = append(errs, e)
		}
	}
	d.Errors = errs
	if a := spec.Architecture; a != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED && a.String() != hostArch() {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/architecture", Code: "unsupported",
			Message: fmt.Sprintf("gVisor runs this node's own architecture (%s) only, without emulation. Set the service's architecture to %s, or run it on c/container with emulation", runtime.GOARCH, runtime.GOARCH)})
	}
	if spec.GetHealth().GetHttp() != nil && g.cfg.Get().Network != "host" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/health/http", Code: "unreachable",
			Message: "HTTP health checks dial the workload's network namespace, which gVisor's own network stack does not serve: use a command health check (healthcheckCommand), or set network to host in the c/gvisor settings"})
	}
}

// hostArch is this node's architecture as the contract's enum name.
func hostArch() string {
	if runtime.GOARCH == "arm64" {
		return containerv1.Architecture_ARCHITECTURE_ARM64.String()
	}
	return containerv1.Architecture_ARCHITECTURE_AMD64.String()
}
