package bk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Builds with limits (builder.limits.*, D393). BuildKit cannot hold a build to
// a limit in a daemon that others share: rootless it drops every limit
// (util/rootless/specconv), and what a step may use is set per step and by the
// frontend. So such a build gets a daemon of its own, in the cgroup that has the
// limits, and everything the build runs is in there with it. Its state stays,
// one directory per build at the same time, so later builds have a cache.

// limitsProblem is why this builder cannot hold a build to limits, "" when it can.
func (c *Config) limitsProblem(goos string) string {
	switch {
	case goos != "linux":
		return errLimitsLinux
	case c.BuildkitAddress != "":
		return "this builder uses the BuildKit at " + c.BuildkitAddress + " (buildkitAddress), which is not Kild's to limit. Clear buildkitAddress in Settings, Components, so that Kild starts BuildKit itself"
	case !c.rootless() && slices.ContainsFunc(c.DaemonExtraArgs, ownConfig):
		return "daemonExtraArgs gives BuildKit a --config of its own, and Kild has to write the build's cgroup into that file. Remove --config from daemonExtraArgs in Settings, Components"
	}
	return ""
}

const errLimitsLinux = "limits need cgroups, which only Linux has. Run Kild on a Linux machine"

func ownConfig(a string) bool { return a == "--config" || strings.HasPrefix(a, "--config=") }

// Limited starts a daemon for one build under r's limits. hold asks for a
// process to be put into r's cgroup, and nothing runs before it is there.
func (d *Daemon) Limited(ctx context.Context, c *Config, stateDir string, r *builderv1.BuildResources, p *builderv1.CachePolicy, frontends []string, hold func(pid int)) (t Tools, release func(), err error) {
	work := c.workDir(stateDir)
	gc := gcTOML(p, c.keepBytes())
	if !c.rootless() { // BuildKit makes a cgroup for every step, at the top unless told where. Rootless its steps stay in its own
		gc = rootfulLimits(r.Cgroup, frontends) + gc
	}
	dir, unlock, err := freeSlot(work)
	if err != nil {
		return t, func() {}, err
	}
	return d.slot(ctx, c, stateDir, dir, unlock, gc, func(pid int) error {
		hold(pid)
		return awaitLimits(ctx, pid, r, c.daemonStart())
	})
}

// slot starts the daemon of a directory that freeSlot or tryLock gave. release
// is never nil: it stops the daemon and gives the directory back.
func (d *Daemon) slot(ctx context.Context, c *Config, stateDir, dir string, unlock func(), more string, hold func(pid int) error) (t Tools, release func(), err error) {
	sock, pidFile := filepath.Join(dir, "b.sock"), filepath.Join(dir, "buildkitd.pid")
	stop := func() {
		if pid := slotDaemon(pidFile, dir); pid > 0 {
			_ = stopDaemon(pid)
		}
		unlock()
	}
	fail := func(err error) (Tools, func(), error) {
		stop()
		return t, func() {}, err
	}
	helpers := filepath.Join(c.workDir(stateDir), "helpers")
	d.mu.Lock() // one download at a time, as in Ensure
	bin, err := ensureHelper(ctx, c, helpers, helperBuildKit)
	if err == nil && c.rootless() {
		_, err = ensureHelper(ctx, c, helpers, helperRootlessKit)
	}
	d.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	if len(sock) > 100 { // sun_path is 108 bytes on Linux
		return fail(fmt.Errorf("the BuildKit socket path %s is %d bytes, longer than a unix socket allows (about 100). Set workDir to a shorter path, such as /var/lib/kild/buildkit", sock, len(sock)))
	}
	if pid := slotDaemon(pidFile, dir); pid > 0 { // of a server that was killed
		_ = stopDaemon(pid)
	}
	t = Tools{Addr: "unix://" + sock, Buildctl: filepath.Join(bin, "buildctl"), Helpers: helpers, Log: filepath.Join(dir, "buildkitd.log"),
		AWSCreds: filepath.Join(dir, "aws", "credentials"), AWSProfile: awsProfile(), State: dir}
	_ = os.Remove(t.Log)      // of the build before
	_ = os.Remove(t.AWSCreds) // of a build that was cut off
	toml, _ := c.daemonSpec(more)
	if err := d.start(ctx, c, dir, bin, t, toml, hold); err != nil {
		return fail(err)
	}
	return t, stop, nil
}

// rootfulLimits is what the toml of a rootful daemon needs. Every step may name
// a cgroup of its own, which only a frontend can do: one that the repository
// chose ("# syntax=") could put its steps outside of the limits, so only known
// ones run. Docker's never do that.
func rootfulLimits(cgroup string, frontends []string) string {
	allowed, _ := json.Marshal(append([]string{"docker/dockerfile", "docker/dockerfile-upstream"}, frontends...)) // a list of strings is the same in TOML
	return fmt.Sprintf("\n[worker.oci]\n  defaultCgroupParent = %q\n\n[frontend.\"gateway.v0\"]\n  allowedRepositories = %s\n", cgroup, allowed)
}

// freeSlot is the first state directory no build has now. One that is only
// being cleaned up is waited for.
func freeSlot(work string) (dir string, release func(), err error) {
	for n := 0; ; n++ {
		dir = filepath.Join(work, "l"+strconv.Itoa(n)) // short: a socket is in there
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", nil, fmt.Errorf("create %s: %w. Check that the user running kild can write there, or set workDir", dir, diskHint(err))
		}
		lock := filepath.Join(dir, "lock")
		release, err = tryLock(lock)
		if err == nil && release == nil && cleaning(dir) { // soon free, and the next directory has an empty cache
			release, err = lockFile(lock)
		}
		if err != nil {
			return "", nil, err
		}
		if release != nil {
			_ = os.Remove(cleaningMark(dir)) // of a Kild that was killed
			return dir, release, nil
		}
	}
}

// slotDaemon is the daemon that runs in a slot, 0 without one. A number that
// went to another program is not taken for it.
func slotDaemon(pidFile, dir string) int {
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if !daemonAlive(pid) {
		return 0
	}
	if cmd, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); !strings.Contains(string(cmd), dir+string(filepath.Separator)) {
		return 0
	}
	return pid
}

// awaitLimits waits until pid is in the build's cgroup and that one has the
// limits. It looks for itself, so no build runs without the limit it should have.
func awaitLimits(ctx context.Context, pid int, r *builderv1.BuildResources, limit time.Duration) error {
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return strings.TrimSpace(string(b))
	}
	for end := time.Now().Add(limit); ; {
		if strings.HasSuffix("\n"+read("/proc/"+strconv.Itoa(pid)+"/cgroup"), "\n0::"+r.Cgroup+"/daemon") {
			root := "/sys/fs/cgroup" + r.Cgroup
			return checkLimits(r, read(root+"/memory.max"), read(root+"/cpu.max"))
		}
		if time.Now().After(end) {
			return fmt.Errorf("this build was not put under its limits within %s (daemonStartSeconds), so nothing was built. Is the kild agent running? kild doctor says", limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// checkLimits compares what the cgroup has with what was asked for. The kernel
// rounds memory down to whole pages.
func checkLimits(r *builderv1.BuildResources, memoryMax, cpuMax string) error {
	if r.MemoryBytes > 0 {
		if n, err := strconv.ParseUint(memoryMax, 10, 64); err != nil || n > r.MemoryBytes {
			return fmt.Errorf("the build's cgroup %s has memory.max %q and not %d, so nothing was built", r.Cgroup, memoryMax, r.MemoryBytes)
		}
	}
	if r.CpuMillis > 0 {
		if want := fmt.Sprintf("%d 100000", uint64(r.CpuMillis)*100); cpuMax != want {
			return fmt.Errorf("the build's cgroup %s has cpu.max %q and not %q, so nothing was built", r.Cgroup, cpuMax, want)
		}
	}
	return nil
}
