//go:build linux

package microvm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

// What only this package runs.
const (
	cmdMonitor = "monitor"
	cmdJail    = "jail"
)

// stateFile is what the runtime remembers of a VM. An older release's VM is
// ended by a newer one, so fields are only ever added.
type stateFile struct {
	Pid     int    `json:"pid"`   // the monitor
	Start   uint64 `json:"start"` // when it started: a number alone may be another process by now
	Config  string `json:"config"`
	Bundle  string `json:"bundle"`
	Netns   string `json:"netns,omitempty"`
	Cgroup  string `json:"cgroup"`
	StopMs  int    `json:"stopMs"`
	GraceMs int    `json:"graceMs"`
	StartMs int    `json:"startMs,omitempty"` // how much longer its start may take: one that goes on from saved memory runs a hook
}

// RuntimeMain runs one command of the runtime (args without RuntimeArg) and
// returns the exit code.
func RuntimeMain(args []string) int {
	if len(args) == 2 && args[0] == cmdMonitor {
		return monitor(runDir(args[1]))
	}
	if len(args) == 2 && args[0] == cmdJail {
		fmt.Fprintln(os.Stderr, "kild:", jail(runDir(args[1]))) // the console: the monitor reads it
		return 1
	}
	c, err := parseCall(args)
	if err == nil {
		err = c.run()
	}
	if err != nil {
		c.report(err)
		return 1
	}
	return 0
}

func (c ociCall) run() error {
	if c.version || c.cmd == "" {
		fmt.Printf("kild microVM runtime, guest protocol %d\nspec: %s\n", protoVersion, specs.Version)
		return nil
	}
	want := map[string]int{"create": 1, "start": 1, "state": 1, "kill": 2, "delete": 1}[c.cmd]
	if want == 0 {
		return fmt.Errorf("a microVM has no `%s`: Kild pauses and saves a VM itself (Checkpoint), and cannot change a running one", c.cmd)
	}
	if c.cmd == "kill" && len(c.args) == 1 {
		c.args = append(c.args, strconv.Itoa(int(unix.SIGTERM)))
	}
	if len(c.args) != want {
		return fmt.Errorf("`%s` takes %d arguments, got %d", c.cmd, want, len(c.args))
	}
	id := c.args[0]
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\x00") {
		return fmt.Errorf("%q is not a container id", id)
	}
	dir := runDir(filepath.Join(c.root, id))
	switch c.cmd {
	case "create":
		return c.create(dir)
	case "start":
		return ask1(dir, request{Op: "start"})
	case "kill":
		return c.kill(dir)
	case "delete":
		return remove(dir, c.force)
	}
	return printState(dir, id)
}

func (c ociCall) create(dir runDir) (err error) {
	if c.consoleSocket {
		return errors.New("a microVM's terminal is inside the guest; it takes no console socket")
	}
	bundle := c.bundle
	if bundle == "" {
		bundle = "."
	}
	if bundle, err = filepath.Abs(bundle); err != nil {
		return err
	}
	var spec specs.Spec
	if err := readJSON(filepath.Join(bundle, "config.json"), &spec); err != nil {
		return fmt.Errorf("read the container's settings: %w", err)
	}
	st := stateFile{Config: spec.Annotations[annConfig], Bundle: bundle}
	if st.Config == "" {
		return fmt.Errorf("this container was not made by c/microvm (it has no annotation %s)", annConfig)
	}
	var v vmFile
	if err := readJSON(st.Config, &v); err != nil {
		return fmt.Errorf("read the VM's settings: %w", err)
	}
	st.Netns, st.Cgroup, st.StopMs, st.GraceMs = v.Netns, v.Cgroup, v.StopMs, v.GraceMs
	if v.Load != nil {
		st.StartMs = v.SaveMs + v.HookMs
	}
	var old stateFile
	if readJSON(dir.state(), &old) == nil && old.alive() {
		return fmt.Errorf("container with id %s exists already and runs", filepath.Base(string(dir)))
	}
	if err := remove(dir, true); err != nil { // of a start that was cut off
		return err
	}
	for _, d := range []string{string(dir), dir.jail(), dir.shared()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("make the VM's directory: %w", err)
		}
	}
	// Known before anything starts: whatever happens next, `delete` finds all of it.
	if err := writeJSON(dir.state(), st); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, remove(dir, true))
		}
	}()
	cg := cgroupOf(v.Cgroup)
	if err := cg.make(&v); err != nil {
		return err
	}
	pid, wait, err := startMonitor(dir, &v, cg)
	if err != nil {
		return err
	}
	st.Pid, st.Start = pid, startTime(pid)
	if err := writeJSON(dir.state(), st); err != nil {
		return err
	}
	if err := wait(); err != nil { // the guest is ready, or why it is not
		return err
	}
	if c.pidFile != "" {
		tmp := c.pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)), 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, c.pidFile)
	}
	return nil
}

// startMonitor starts the VM's monitor: in the VM's cgroup from its first
// instruction on, in the workload's network namespace, and as the first
// process of a process namespace, so that the kernel ends Firecracker with it
// however it ends. It keeps this process's output, which is the workload's log.
func startMonitor(dir runDir, v *vmFile, cg cgroupDir) (pid int, wait func() error, err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = w.Close() }()
	group, err := os.Open(string(cg))
	if err != nil {
		_ = r.Close()
		return 0, nil, err
	}
	defer func() { _ = group.Close() }()
	cmd := exec.Command("/proc/self/exe", RuntimeArg, cmdMonitor, string(dir))
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = os.Stdout, os.Stderr, []*os.File{w}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GOMAXPROCS=2"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, UseCgroupFD: true, CgroupFD: int(group.Fd()), Cloneflags: unix.CLONE_NEWPID}
	start := cmd.Start
	if v.Netns == "" {
		cmd.SysProcAttr.Cloneflags |= unix.CLONE_NEWNET // no network: not the host's either
	} else {
		start = func() error { return inNetns(v.Netns, cmd.Start) }
	}
	if err := start(); err != nil {
		_ = r.Close()
		return 0, nil, fmt.Errorf("start the VM's monitor: %w. c/microvm needs Linux 5.10 or newer", err)
	}
	return cmd.Process.Pid, func() error {
		defer func() { _ = r.Close() }()
		b, err := io.ReadAll(r)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			return lineErr(b)
		}
		why := cmd.Wait()
		if cg.count("memory.events", "oom_kill") > 0 {
			return errors.New(hostMemoryShort(v))
		}
		return fmt.Errorf("the VM's monitor ended without a word (%v). Look at `dmesg` on this machine", why)
	}, nil
}

// hostMemoryShort explains a VM whose host side ran out of memory.
func hostMemoryShort(v *vmFile) string {
	return fmt.Sprintf("the VM needed more memory on this machine than it may use: %d MiB for the guest and %d MiB for Firecracker. Raise Host memory per VM (hostMemoryMiB) in %s", v.MemoryMiB, v.HostMiB, settingsAt)
}

func (s stateFile) alive() bool { return s.Pid > 0 && s.Start != 0 && startTime(s.Pid) == s.Start }

// ask1 sends the monitor one request that is answered soon.
func ask1(dir runDir, r request) error {
	var st stateFile
	if err := readJSON(dir.state(), &st); err != nil {
		if isMissing(err) {
			return errors.New("container does not exist")
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), ms(st.StopMs)+2*ms(st.GraceMs)+ms(st.StartMs))
	defer cancel()
	return askMonitor(ctx, dir, r)
}

// askMonitor sends the monitor one request and waits for the answer until ctx ends.
func askMonitor(ctx context.Context, dir runDir, r request) error {
	c, err := dialUnix(ctx, dir.control())
	if err != nil {
		return fmt.Errorf("%w (its monitor does not answer: %v)", errNotRunning, err)
	}
	defer func() { _ = c.Close() }()
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(d)
	}
	if err := json.NewEncoder(c).Encode(r); err != nil {
		return fmt.Errorf("%w (%v)", errNotRunning, err)
	}
	line, err := bufio.NewReader(io.LimitReader(c, 64<<10)).ReadBytes('\n')
	if err != nil {
		if r.Op == "save" && errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("its monitor has not answered yet: %w", err)
		}
		if r.Op == "start" {
			return errors.New("the VM ended before its workload started")
		}
		return fmt.Errorf("%w (%v)", errNotRunning, err)
	}
	return lineErr(line)
}

func (c ociCall) kill(dir runDir) error {
	n, err := signalNumber(c.args[1])
	if err != nil {
		return err
	}
	err = ask1(dir, request{Op: "kill", Signal: n, All: c.all})
	if err != nil && n == sigkill && strings.Contains(err.Error(), errNotRunning.Error()) {
		// No monitor to ask: whatever is left of the VM goes now.
		var st stateFile
		if readJSON(dir.state(), &st) == nil && st.Cgroup != "" {
			_ = cgroupOf(st.Cgroup).end(ms(st.StopMs))
		}
	}
	return err
}

// remove deletes all a VM leaves on the host besides its files in the state
// directory: its processes, cgroup, network device and run directory.
func remove(dir runDir, force bool) error {
	var st stateFile
	if err := readJSON(dir.state(), &st); err != nil && !isMissing(err) && !force {
		return err
	}
	if st.alive() && !force {
		return errors.New("the VM is running: kill it first")
	}
	var errs []error
	if st.Cgroup != "" {
		errs = append(errs, cgroupOf(st.Cgroup).end(ms(st.StopMs)+ms(st.GraceMs)))
	}
	if st.Netns != "" {
		err := inNetns(st.Netns, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), ms(st.GraceMs))
			defer cancel()
			dropTap(ctx)
			return nil
		})
		if err != nil && !isMissing(err) && !errors.Is(err, unix.EINVAL) { // gone, or a file that is not a namespace any more: nothing left in it
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err // the state stays, for the next try
	}
	return os.RemoveAll(string(dir))
}

func printState(dir runDir, id string) error {
	var st stateFile
	if err := readJSON(dir.state(), &st); err != nil {
		if isMissing(err) {
			return errors.New("container does not exist")
		}
		return err
	}
	out := specs.State{Version: specs.Version, ID: id, Bundle: st.Bundle, Status: specs.StateStopped}
	if st.alive() {
		out.Pid, out.Status = st.Pid, specs.StateCreated
		var end endFile
		if ask1(dir, request{Op: "state"}) == nil {
			out.Status = specs.StateRunning
		} else if readJSON(dir.end(), &end) == nil {
			out.Pid, out.Status = 0, specs.StateStopped
		}
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func listenControl() (net.Listener, error) {
	_ = os.Remove("ctl.sock")
	l, err := net.Listen("unix", "ctl.sock") // relative: the full path may be longer than a socket's address
	if err == nil {
		err = os.Chmod("ctl.sock", 0o600)
	}
	return l, err
}

func serveControl(l net.Listener, s *session) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(ms(s.v.GraceMs)))
			var r request
			if json.NewDecoder(io.LimitReader(c, 4096)).Decode(&r) != nil {
				return
			}
			r.reply = make(chan error, 1)
			var out reply
			select {
			case s.requests <- r:
				if err := <-r.reply; err != nil {
					out.Error = err.Error()
				}
			case <-s.vm.Gone():
				out.Error = errNotRunning.Error()
			}
			_ = json.NewEncoder(c).Encode(out)
		}()
	}
}
