package wasm

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lu2000luk/kild/plugins/hostreq"
)

// The gVisor wrap: the runner process inside gVisor's own kernel (runsc), so
// that a hole in Wasmtime ends in a process that has almost no system calls and
// no files but its own. "auto" uses it where Wasmtime calls its own code
// generator less proven (tier 2: Linux on arm64, docs.wasmtime.dev/stability-tiers)
// and runsc is installed; everywhere else the sandbox setting is the second wall.

var (
	findRunsc = hostreq.Runsc.Find // tests have none, or one of their own
	hostOS    = runtime.GOOS
	hostArch  = runtime.GOARCH
)

// gvisorFor is the runsc that a process with this setting runs in; "": none.
func gvisorFor(mode string) (string, error) {
	want := mode == "on" || mode == "auto" && hostOS == "linux" && hostArch == "arm64"
	if !want {
		return "", nil
	}
	if hostOS != "linux" {
		return "", fmt.Errorf("gVisor runs on Linux only and this server is %s: set gvisor to auto or off in Settings → Components → %s", hostOS, ID)
	}
	p, err := findRunsc()
	switch {
	case err == nil:
		return p, nil
	case mode == "on":
		return "", fmt.Errorf("the setting gvisor is on and gVisor (runsc) cannot be used on this server: %w. Then save the settings again; or set gvisor to auto or off in Settings → Components → %s to run functions without it", err, ID)
	}
	return "", nil
}

// gvisorBinds are the host's files that the process may read inside: its
// libraries (a build from source is not static), what name resolution needs,
// and the certificate authorities.
var gvisorBinds = []string{"/lib", "/lib64", "/usr/lib", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/host.conf", "/etc/gai.conf",
	"/etc/ssl", "/etc/pki", "/usr/share/ca-certificates", "/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d"}

// wrap makes the command that runs the process h in runsc, and changes h to
// what works there. dir is for the bundle: outside the state directory, which
// the process may write to, or code that broke out could change the bundle of
// the next one.
func wrap(runsc, bin, dir string, h *hello) (cmd *exec.Cmd, cleanup func(), err error) {
	cleanup = func() { _ = os.RemoveAll(dir) }
	for _, d := range []string{"rootfs", "state"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, cleanup, fmt.Errorf("the files for gVisor cannot be written: %w. Make %s writable for Kild's user", err, filepath.Dir(dir))
		}
	}
	// A socket file made inside is not one outside; calls are signed either way.
	h.Listen = listen{"tcp", "127.0.0.1:0"}
	// gVisor's kernel has no Landlock, and is the wall that Landlock would be.
	h.Sandbox = "best-effort"

	type mount struct {
		Destination string   `json:"destination"`
		Type        string   `json:"type"`
		Source      string   `json:"source"`
		Options     []string `json:"options,omitempty"`
	}
	bind := func(from, to, how string) mount {
		return mount{to, "bind", from, []string{"rbind", how, "nosuid", "nodev"}}
	}
	mounts := []mount{{"/proc", "proc", "proc", nil}, {"/tmp", "tmpfs", "tmpfs", []string{"nosuid", "nodev", "size=16m"}},
		bind(bin, "/f-wasm", "ro"), bind(h.StateDir, h.StateDir, "rw")}
	binds := gvisorBinds
	env := processEnv()
	for _, kv := range env { // an admin's own certificates
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "SSL_CERT_") {
			binds = append(binds[:len(binds):len(binds)], v)
		}
	}
	for _, p := range binds {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			mounts = append(mounts, bind(real, p, "ro"))
		}
	}
	spec := map[string]any{
		"ociVersion": "1.0.2",
		"process": map[string]any{"args": []string{"/f-wasm"}, "cwd": "/", "env": env, "user": map[string]int{"uid": 0, "gid": 0}, "noNewPrivileges": true,
			"capabilities": map[string]any{},
			"rlimits":      []map[string]any{{"type": "RLIMIT_NOFILE", "hard": 1 << 20, "soft": 1 << 20}}},
		"root":   map[string]any{"path": "rootfs", "readonly": true},
		"mounts": mounts,
		// No network namespace: with --network=host it uses this server's, where
		// the interfaces of the projects' egress policies are.
		"linux": map[string]any{"namespaces": []map[string]string{{"type": "pid"}, {"type": "ipc"}, {"type": "uts"}, {"type": "mount"}}},
	}
	b, err := json.Marshal(spec)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600)
	}
	if err != nil {
		return nil, cleanup, fmt.Errorf("the files for gVisor cannot be written: %w. Make %s writable for Kild's user", err, filepath.Dir(dir))
	}
	args := []string{"--root", filepath.Join(dir, "state"), "--network=host", "--ignore-cgroups"}
	if os.Geteuid() != 0 {
		args = append(args, "--rootless")
	}
	return exec.Command(runsc, append(args, "run", "--bundle", dir, "kild-f-wasm-"+filepath.Base(dir))...), cleanup, nil //nolint:gosec // the runsc of this server
}
