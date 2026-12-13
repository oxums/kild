package bk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Daemon finds or starts the BuildKit daemon this host's builders share.
// A daemon Kild starts runs detached in its own session, so it keeps serving
// (and keeps its cache) when a builder component restarts; a lock file stops
// two builders from starting two daemons.
type Daemon struct {
	Log *slog.Logger
	mu  sync.Mutex
}

// Tools are the resolved paths a build needs.
type Tools struct {
	Addr     string // buildctl --addr
	Buildctl string
	Helpers  string // the helpers directory, for other pinned tools
	Log      string // the daemon's log when Kild runs it ("" for buildkitAddress): errors there explain failed builds
}

// Ensure returns a reachable daemon, starting one if this host has none.
func (d *Daemon) Ensure(ctx context.Context, c *Config, stateDir string) (Tools, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	work := c.workDir(stateDir)
	helpers := filepath.Join(work, "helpers")
	bin, err := ensureHelper(ctx, c, helpers, helperBuildKit)
	if err != nil {
		return Tools{}, err
	}
	t := Tools{Buildctl: filepath.Join(bin, "buildctl"), Helpers: helpers}
	if c.BuildkitAddress != "" {
		t.Addr = c.BuildkitAddress
		if err := probe(ctx, t); err != nil {
			return t, fmt.Errorf("the BuildKit daemon at %s (buildkitAddress) does not answer: %w. Start it, fix the address, or clear buildkitAddress so Kild runs its own", t.Addr, err)
		}
		return t, nil
	}
	run := filepath.Join(work, "run")
	if err := os.MkdirAll(run, 0o750); err != nil {
		return t, fmt.Errorf("create %s: %w. Check that the user running kild can write there, or set workDir", run, diskHint(err))
	}
	sock := filepath.Join(run, "buildkitd.sock")
	if len(sock) > 100 { // sun_path is 108 bytes on Linux
		return t, fmt.Errorf("the BuildKit socket path %s is %d bytes, longer than a unix socket allows (about 100). Set workDir to a shorter path, such as /var/lib/kild/buildkit", sock, len(sock))
	}
	t.Addr, t.Log = "unix://"+sock, filepath.Join(work, "buildkitd.log")
	unlock, err := lockFile(filepath.Join(work, "daemon.lock"))
	if err != nil {
		return t, err
	}
	defer unlock()
	if probe(ctx, t) == nil {
		return t, nil
	}
	// Our daemon may still run, busy or slow to answer (a restarted component, a cold first build):
	// wait for it. Treating its socket as stale would unlink it and orphan the daemon for good.
	if b, err := os.ReadFile(filepath.Join(work, "buildkitd.pid")); err == nil {
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); daemonAlive(pid) {
			return t, d.wait(ctx, c, t, pid, filepath.Join(work, "buildkitd.log"))
		}
	}
	if err := d.start(ctx, c, work, bin, t); err != nil {
		return t, err
	}
	return t, nil
}

func (d *Daemon) start(ctx context.Context, c *Config, work, bin string, t Tools) error {
	_ = os.Remove(strings.TrimPrefix(t.Addr, "unix://")) // a stale socket from a dead daemon
	args := []string{filepath.Join(bin, "buildkitd"), "--addr", t.Addr, "--root", filepath.Join(work, "root"),
		"--containerd-worker=false", "--oci-worker=true", "--oci-worker-gc=true",
		"--oci-worker-gc-keepstorage=" + strconv.Itoa(max(512, c.DaemonKeepStorageMB))}
	rootless := c.Rootless == "always" || (c.Rootless != "never" && !isRoot())
	if rootless {
		if err := rootlessReady(); err != nil {
			return err
		}
		rk, err := ensureHelper(ctx, c, t.Helpers, helperRootlessKit)
		if err != nil {
			return err
		}
		args = append([]string{filepath.Join(rk, "rootlesskit"), "--state-dir=" + filepath.Join(work, "rootlesskit"),
			"--net=host", "--copy-up=/etc", "--copy-up=/run"}, append(args, "--rootless")...)
	} else if c.Rootless == "never" && !isRoot() {
		return errors.New("rootless is \"never\" but kild is not running as root, and a rootful BuildKit daemon needs root. Run kild as root, or set rootless to auto")
	}
	args = append(args, c.DaemonExtraArgs...)
	logPath := filepath.Join(work, "buildkitd.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open %s: %w", logPath, diskHint(err))
	}
	defer func() { _ = logf.Close() }()       // the child keeps its own descriptor
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // pinned, verified binaries
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdout, cmd.Stderr = logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start buildkitd: %w", err)
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(filepath.Join(work, "buildkitd.pid"), []byte(strconv.Itoa(pid)), 0o640) // for operators and cleanup
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	if d.Log != nil {
		d.Log.Info("started BuildKit daemon", "pid", pid, "addr", t.Addr, "rootless", rootless, "version", helperBuildKit.Version)
	}
	deadline := time.Now().Add(time.Duration(max(1, c.DaemonStartSeconds)) * time.Second)
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("buildkitd exited while starting (%v). Its last log lines (%s):\n%s%s", err, logPath, tail(logPath, 15), daemonHint(tail(logPath, 40), rootless))
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if probe(ctx, t) == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("buildkitd (pid %d) did not answer on %s within %ds (daemonStartSeconds). Its last log lines (%s):\n%s", pid, t.Addr, c.DaemonStartSeconds, logPath, tail(logPath, 15))
		}
	}
}

// wait probes the running daemon pid until it answers or daemonStartSeconds pass.
func (d *Daemon) wait(ctx context.Context, c *Config, t Tools, pid int, logPath string) error {
	deadline := time.Now().Add(time.Duration(max(1, c.DaemonStartSeconds)) * time.Second)
	for {
		if probe(ctx, t) == nil {
			return nil
		}
		if !daemonAlive(pid) {
			return fmt.Errorf("the BuildKit daemon (pid %d) exited; the next build starts a new one. Its last log lines (%s):\n%s", pid, logPath, tail(logPath, 15))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the BuildKit daemon (pid %d) is running but did not answer on %s within %ds (daemonStartSeconds). "+
				"Stop it (sudo kill %d) so the next build starts a fresh one, or raise daemonStartSeconds. Its last log lines (%s):\n%s", pid, t.Addr, c.DaemonStartSeconds, pid, logPath, tail(logPath, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// daemonHint turns well-known buildkitd start failures into a fix.
func daemonHint(log string, rootless bool) string {
	switch {
	case strings.Contains(log, "address already in use"):
		return "\nAnother process holds the socket: stop it or set workDir."
	case rootless && strings.Contains(log, "newuidmap"):
		return "\nRootless BuildKit needs newuidmap/newgidmap: apt-get install -y uidmap (or dnf install shadow-utils)."
	case rootless && (strings.Contains(log, "operation not permitted") || strings.Contains(log, "permission denied")):
		return "\nUser namespaces look blocked. On Ubuntu 23.10+: sysctl -w kernel.apparmor_restrict_unprivileged_userns=0, or run kild as root. If /proc cannot be mounted, add --oci-worker-no-process-sandbox to daemonExtraArgs."
	case strings.Contains(log, "no space left"):
		return "\nThe disk is full: free space or set workDir to a larger disk."
	}
	return ""
}

func probe(ctx context.Context, t Tools) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, t.Buildctl, "--addr", t.Addr, "debug", "workers").CombinedOutput() //nolint:gosec // pinned binary
	if err != nil {
		return fmt.Errorf("%w: %s", err, lastLine(string(out)))
	}
	return nil
}

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return "  " + strings.Join(lines, "\n  ")
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// rootlessReady checks what a rootless daemon needs before trying.
func rootlessReady() error {
	for _, b := range []string{"newuidmap", "newgidmap"} {
		if _, err := exec.LookPath(b); err != nil {
			return fmt.Errorf("rootless BuildKit needs %s, which is not installed. Install it (Debian/Ubuntu: apt-get install -y uidmap; Fedora: dnf install shadow-utils), or run kild as root", b)
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil && bytes.Equal(bytes.TrimSpace(b), []byte("1")) {
		return errors.New("this host blocks unprivileged user namespaces (kernel.apparmor_restrict_unprivileged_userns=1), which rootless BuildKit needs. Run kild as root, or allow them: sysctl -w kernel.apparmor_restrict_unprivileged_userns=0")
	}
	user := os.Getenv("USER")
	if user == "" {
		user = strconv.Itoa(os.Getuid())
	}
	sub, _ := os.ReadFile("/etc/subuid")
	if !hasSubID(string(sub), user, os.Getuid()) {
		return fmt.Errorf("user %s has no subordinate UID range in /etc/subuid, which rootless BuildKit needs. Add one (as root): usermod --add-subuids 100000-165535 --add-subgids 100000-165535 %s", user, user)
	}
	return nil
}

func hasSubID(file, user string, uid int) bool {
	for _, l := range strings.Split(file, "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && (name == user || name == strconv.Itoa(uid)) {
			return true
		}
	}
	return false
}
