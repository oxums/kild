package bk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	Log       *slog.Logger
	emulators sync.Mutex // held while an old installation gets them (Emulators)
	mu        sync.Mutex
}

// Tools are the resolved paths a build needs.
type Tools struct {
	Addr     string // buildctl --addr
	Buildctl string
	Helpers  string // the helpers directory, for other pinned tools
	Log      string // the daemon's log when Kild runs it ("" for buildkitAddress): errors there explain failed builds
	// AWSCreds is the AWS shared-credentials file the daemon reads for every S3 cache
	// import and export: how cache keys reach it without a command line. Empty for a
	// daemon Kild did not start with one (buildkitAddress, or one waiting to restart).
	AWSCreds   string
	AWSProfile string
	Note       string // for the build log: the daemon still runs with older settings
	// Isolated: the daemon is in a microVM of this build's own (D359). CacheKeys:
	// it has the keys of the S3 cache in it. Without them the build is of code
	// nobody trusts, so it gets no login of a registry either.
	Isolated, CacheKeys bool
	// State is where what is known of the daemon's layers is kept (layers.json).
	// Empty: the daemon is not Kild's, or its layers end with the build.
	State string
}

// Isolated is a daemon the core started for one build: Kild's own one is not
// touched, and neither its settings nor its restarts matter.
func (d *Daemon) Isolated(ctx context.Context, c *Config, stateDir string, iso *builderv1.Isolation) (Tools, error) {
	helpers := filepath.Join(c.workDir(stateDir), "helpers")
	d.mu.Lock() // one download of buildctl at a time, as in Ensure
	bin, err := ensureHelper(ctx, c, helpers, helperBuildKit)
	d.mu.Unlock()
	if err != nil {
		return Tools{}, err
	}
	t := Tools{Addr: iso.Address, Buildctl: filepath.Join(bin, "buildctl"), Helpers: helpers, Note: iso.Note, Isolated: true, CacheKeys: iso.CacheKeys}
	if err := probe(ctx, t); err != nil {
		return t, fmt.Errorf("BuildKit in the build's microVM does not answer: %w", err)
	}
	return t, nil
}

// Ensure returns a reachable daemon, starting one if this host has none, and
// marks a build in flight until release is called. A daemon Kild started with
// other settings (mirrors, rules for layers) is restarted, but only while no
// build runs on it. build is nil when it is for something else than a build.
func (d *Daemon) Ensure(ctx context.Context, c *Config, stateDir string, p *builderv1.CachePolicy, build *layers.Build) (t Tools, release func(), err error) {
	release = func() {}
	t, err = d.ensure(ctx, c, stateDir, p, build, &release)
	return t, release, err
}

func (d *Daemon) ensure(ctx context.Context, c *Config, stateDir string, p *builderv1.CachePolicy, build *layers.Build, release *func()) (Tools, error) {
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
	t.Addr, t.Log, t.State = "unix://"+sock, filepath.Join(work, "buildkitd.log"), work
	unlock, err := lockFile(filepath.Join(work, "daemon.lock"))
	if err != nil {
		return t, err
	}
	defer unlock()
	toml, spec := c.daemonSpec(gcTOML(p, c.keepBytes()))
	pidFile := filepath.Join(work, "buildkitd.pid")
	pid := 0
	if b, err := os.ReadFile(pidFile); err == nil {
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	running := probe(ctx, t) == nil
	if !running && daemonAlive(pid) {
		// Our daemon may still run, busy or slow to answer (a restarted component, a cold first build):
		// wait for it. Treating its socket as stale would unlink it and orphan the daemon for good.
		if err := d.wait(ctx, c, t, pid, filepath.Join(work, "buildkitd.log")); err != nil {
			return t, err
		}
		running = true
	}
	if running {
		old, _ := os.ReadFile(filepath.Join(work, "buildkitd.spec"))
		switch {
		case string(old) == spec:
		case daemonAlive(pid) && idle(work):
			if d.Log != nil {
				d.Log.Info("restarting the BuildKit daemon with new settings", "pid", pid)
			}
			if err := stopDaemon(pid); err != nil {
				return t, fmt.Errorf("stop the BuildKit daemon (pid %d) to apply new settings: %w. Stop it by hand (sudo kill %d); the next build starts a new one", pid, err, pid)
			}
			running = false
		default:
			t.Note = "BuildKit keeps its current settings (pull-through cache, rules for layers, S3 cache credentials file) until no build runs; it restarts with the new ones then"
			if strings.HasPrefix(string(old), specVersion+":") { // started with the credentials file already
				t.AWSCreds, t.AWSProfile = filepath.Join(work, "aws", "credentials"), awsProfile()
			}
			*release = inflight(work, build)
			return t, nil
		}
	}
	if !running {
		if err := d.start(ctx, c, work, bin, t, toml, nil); err != nil {
			return t, err
		}
		if err := os.WriteFile(filepath.Join(work, "buildkitd.spec"), []byte(spec), 0o640); err != nil {
			return t, fmt.Errorf("write %s: %w", filepath.Join(work, "buildkitd.spec"), diskHint(err))
		}
	}
	t.AWSCreds, t.AWSProfile = filepath.Join(work, "aws", "credentials"), awsProfile()
	*release = inflight(work, build)
	return t, nil
}

// start starts a daemon that keeps its state in work. With hold it is one for a
// single build: it runs nothing before hold returned and ends with this process.
func (d *Daemon) start(ctx context.Context, c *Config, work, bin string, t Tools, toml string, hold func(pid int) error) error {
	_ = os.Remove(strings.TrimPrefix(t.Addr, "unix://")) // a stale socket from a dead daemon
	// BuildKit reads the device files of the machine's GPUs (CDI) by itself. It refuses a RUN --device that its client did
	// not allow, but gives those of a maker whose installer it has built in (its contrib/cdisetup) to every build that asks.
	// No build asks Kild's switch for GPUs, so none gets one (D448).
	args := []string{filepath.Join(bin, "buildkitd"), "--addr", t.Addr, "--root", filepath.Join(work, "root"), "--cdi-disabled",
		"--containerd-worker=false", "--oci-worker=true", "--oci-worker-gc=true",
		"--oci-worker-gc-keepstorage=" + strconv.Itoa(max(512, c.DaemonKeepStorageMB))}
	rootless := c.rootless()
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
	if toml != "" {
		cf := filepath.Join(work, "buildkitd.toml")
		if err := os.WriteFile(cf, []byte(toml), 0o640); err != nil {
			return fmt.Errorf("write %s: %w", cf, diskHint(err))
		}
		args = append(args, "--config", cf)
	}
	args = append(args, c.DaemonExtraArgs...)
	// S3 cache keys reach the daemon through this file (written per build, 0600), never argv.
	aws := filepath.Join(work, "aws")
	if err := os.MkdirAll(aws, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", aws, diskHint(err))
	}
	logPath := filepath.Join(work, "buildkitd.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open %s: %w", logPath, diskHint(err))
	}
	defer func() { _ = logf.Close() }() // the child keeps its own descriptor
	if hold != nil {
		args = append([]string{"/bin/sh", "-c", `read -r _ && exec "$@"`, "kild-build"}, args...) // waits for a line, or ends when there is none
	}
	cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // pinned, verified binaries
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "AWS_SHARED_CREDENTIALS_FILE="+filepath.Join(aws, "credentials"))
	cmd.Stdout, cmd.Stderr = logf, logf
	exited := make(chan error, 1)
	var gate io.WriteCloser
	if hold == nil {
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start buildkitd: %w", err)
		}
		go func() { exited <- cmd.Wait() }()
	} else {
		if gate, err = cmd.StdinPipe(); err != nil {
			return fmt.Errorf("start buildkitd: %w", err)
		}
		attach(cmd)
		started := make(chan error, 1)
		go func() {
			runtime.LockOSThread() // its end is the thread's that started it (prctl(2), PR_SET_PDEATHSIG)
			defer runtime.UnlockOSThread()
			err := cmd.Start()
			started <- err
			if err == nil {
				exited <- cmd.Wait()
			}
		}()
		if err := <-started; err != nil {
			return fmt.Errorf("start buildkitd: %w", err)
		}
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(filepath.Join(work, "buildkitd.pid"), []byte(strconv.Itoa(pid)), 0o640) // for operators and cleanup
	if hold != nil {
		if err = hold(pid); err == nil {
			_, err = gate.Write([]byte("\n"))
		}
		_ = gate.Close() // without the line it ends here
		if err != nil {
			return err
		}
	}
	if d.Log != nil {
		d.Log.Info("started BuildKit daemon", "pid", pid, "addr", t.Addr, "rootless", rootless, "version", helperBuildKit.Version)
	}
	limit := c.daemonStart()
	deadline := time.Now().Add(limit)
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
			return fmt.Errorf("buildkitd (pid %d) did not answer on %s within %s (daemonStartSeconds). Its last log lines (%s):\n%s", pid, t.Addr, limit, logPath, tail(logPath, 15))
		}
	}
}

// wait probes the running daemon pid until it answers or daemonStartSeconds pass.
func (d *Daemon) wait(ctx context.Context, c *Config, t Tools, pid int, logPath string) error {
	limit := c.daemonStart()
	deadline := time.Now().Add(limit)
	for {
		if probe(ctx, t) == nil {
			return nil
		}
		if !daemonAlive(pid) {
			return fmt.Errorf("the BuildKit daemon (pid %d) exited; the next build starts a new one. Its last log lines (%s):\n%s", pid, logPath, tail(logPath, 15))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the BuildKit daemon (pid %d) is running but did not answer on %s within %s (daemonStartSeconds). "+
				"Stop it (sudo kill %d) so the next build starts a fresh one, or raise daemonStartSeconds. Its last log lines (%s):\n%s", pid, t.Addr, limit, pid, logPath, tail(logPath, 15))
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
			return fmt.Errorf("rootless BuildKit needs %s, which is not installed. %s; or run kild as root", b, hostreq.UIDMap.Fix())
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
