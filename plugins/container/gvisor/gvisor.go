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
// Platform: systrap by default, which needs no virtualisation and works on
// any VPS; kvm when /dev/kvm opens and the platform is auto (faster
// syscalls on bare metal). Files go through tools inside the sandbox, since
// its root filesystem lives in the sentry, not on the host.
package gvisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	sdk "github.com/lu2000luk/kild/sdk/go"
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
}

// gvisorProps are added to c/container's schema.
const gvisorProps = `{
  "runsc": {"type": "string", "default": "runsc", "title": "runsc binary", "description": "Name on PATH or absolute path of gVisor's runsc. Install: https://gvisor.dev/docs/user_guide/install/ (apt-get install -y runsc from gVisor's apt repository).", "x-ui": {"group": "gVisor", "order": 1}},
  "platform": {"type": "string", "default": "auto", "enum": ["auto", "systrap", "kvm", "ptrace"], "title": "Platform",
    "description": "How the sandbox intercepts system calls. auto: kvm when /dev/kvm can be opened, else systrap (works on any VPS, no virtualisation needed). ptrace is the slow fallback for old kernels.", "x-ui": {"group": "gVisor", "order": 2}},
  "overlay": {"type": "string", "default": "root:self", "enum": ["root:self", "root:memory", "none"], "title": "Root filesystem overlay",
    "description": "Where writes to the root filesystem go (runsc --overlay2). root:self: a file next to the root filesystem (default, saved by checkpoints); root:memory: sandbox memory (counts against its memory limit); none: straight to the host (checkpoints then miss them).", "x-ui": {"group": "gVisor", "order": 3, "advanced": true}},
  "network": {"type": "string", "default": "sandbox", "enum": ["sandbox", "host", "none"], "title": "Network stack",
    "description": "sandbox: gVisor's own network stack (strongest isolation; HTTP health checks and port forwarding cannot reach it, use a command health check). host: the host kernel's stack inside the workload's network namespace. none: loopback only.", "x-ui": {"group": "gVisor", "order": 4}},
  "runscFlags": {"type": "array", "items": {"type": "string", "pattern": "^--[a-z0-9-]+(=.*)?$"}, "default": [], "title": "More runsc flags",
    "description": "Passed to every runsc command, e.g. --directfs=false or --debug. See runsc flags.", "x-ui": {"group": "gVisor", "order": 5, "advanced": true, "widget": "stringlist"}},
  "versionTimeoutMs": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 600000, "title": "runsc check timeout", "description": "How long runsc --version may take when the component starts.", "x-ui": {"group": "gVisor", "order": 6, "unit": "ms", "advanced": true}}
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
	g := &gv{}
	return container.NewFlavor(container.Flavor{
		Info: sdk.Info{
			ID: ID, Kind: "container", Version: "0.1.0", DisplayName: "gVisor sandboxes", Icon: "shield",
			Description:    "Runs workloads inside gVisor sandboxes (runsc): a user-space kernel between them and the host, no KVM needed. Pause, resume and snapshots through checkpoints. For untrusted code and Kild's sandboxes.",
			DocsURL:        "https://gvisor.dev/docs/",
			Contracts:      map[string][]string{"container": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: false,
			Provides: []string{"netns", "exec.tty", "restart-survival", "volume.dir", "checkpoint", "sandbox"},
		},
		Runtime:      g.runtime,
		Capabilities: g.capabilities,
		Validate:     g.validate,
		ExecFiles:    true,
		Checkpoints:  true,
	})(env)
}

type gv struct {
	cfg sdk.Config[Config]
}

// runtime checks runsc and writes the wrapper the runc shim executes.
func (g *gv) runtime(ctx context.Context, _ container.Config, raw json.RawMessage, stateDir string) (string, error) {
	c, err := g.cfg.Set(raw)
	if err != nil {
		return "", err
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return "", fmt.Errorf("gVisor runs on amd64 and arm64 hosts only, and this one is %s. Use c/container here", runtime.GOARCH)
	}
	runsc, err := exec.LookPath(firstOf(c.Runsc, "runsc"))
	if err != nil {
		return "", fmt.Errorf("runsc (gVisor) is not installed or not on PATH (%w). Install it from gVisor's apt repository: "+
			"curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor -o /usr/share/keyrings/gvisor-archive-keyring.gpg && "+
			"echo \"deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main\" | sudo tee /etc/apt/sources.list.d/gvisor.list && "+
			"sudo apt-get update && sudo apt-get install -y runsc (other systems: https://gvisor.dev/docs/user_guide/install/), or set runsc to its absolute path", err)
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
	wrapper := filepath.Join(dir, "runsc-kild")
	tmp := wrapper + ".tmp"
	if err := os.WriteFile(tmp, []byte(wrapperScript(runsc, flags(*c, kvmUsable()))), 0o755); err != nil { //nolint:gosec // an executable the shim runs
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

// platform resolves auto: kvm when it can be used, else systrap.
func platform(want string, kvm bool) string {
	switch want {
	case "systrap", "kvm", "ptrace":
		return want
	}
	if kvm {
		return "kvm"
	}
	return "systrap"
}

// flags are the runsc global flags every command gets.
func flags(c Config, kvm bool) []string {
	out := []string{"--platform=" + platform(c.Platform, kvm), "--overlay2=" + firstOf(c.Overlay, "root:self"), "--network=" + firstOf(c.Network, "sandbox")}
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

// kvmUsable: /dev/kvm exists and this process may open it.
func kvmUsable() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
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
