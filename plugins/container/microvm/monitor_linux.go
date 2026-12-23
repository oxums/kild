//go:build linux

package microvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// monitorOOMScore keeps the monitor when the VM's cgroup is out of memory:
// the kernel then ends Firecracker, and the monitor is there to say why.
const monitorOOMScore = "-998"

func monitor(dir runDir) int {
	status := os.NewFile(3, "status")
	tell := func(err error) error {
		var r reply
		if err != nil {
			r.Error = err.Error()
		}
		return errors.Join(json.NewEncoder(status).Encode(r), status.Close())
	}
	unix.CloseOnExec(3)
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT) // a log nobody reads ends nothing
	debug.SetGCPercent(25)                                         // small and idle: memory matters, not speed
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte(monitorOOMScore), 0)
	code, err := runMonitor(dir, tell)
	if err != nil {
		_ = tell(err)
		return 1
	}
	return code
}

func runMonitor(dir runDir, tell func(error) error) (int, error) {
	var st stateFile
	var v vmFile
	if err := readJSON(dir.state(), &st); err != nil {
		return 0, err
	}
	if err := readJSON(st.Config, &v); err != nil {
		return 0, err
	}
	if err := os.Chdir(string(dir)); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), ms(v.BootMs))
	defer cancel()
	var n *guestNet
	if v.Netns != "" {
		var err error
		if n, err = makeNet(ctx, v.UID); err != nil {
			return 0, err
		}
	}
	l, err := listenControl()
	if err != nil {
		return 0, fmt.Errorf("make the monitor's socket: %w", err)
	}
	vm, err := startVM(&v, dir)
	if err != nil {
		return 0, err
	}
	s := newSession(&v, dir, vm, os.Stdout, os.Stderr)
	s.config = st.Config
	boot, err := func() (*bootFile, error) {
		if v.Load != nil {
			ctx, cancel = context.WithTimeout(context.Background(), ms(v.BootMs)+ms(v.SaveMs))
			defer cancel()
		}
		if err := vm.boot(ctx, n); err != nil {
			return nil, s.explainBoot(err)
		}
		return s.boot(n)
	}()
	if err == nil {
		err = writeJSON(dir.boot(), boot)
	}
	if err == nil {
		err = tell(nil) // `create` was killed: nobody knows of this VM, so nobody would ever start or delete it
	}
	if err != nil {
		vm.Kill()
		<-vm.Gone()
		return 0, err
	}
	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	go func() { // the machine shuts down
		for range terms {
			r := request{Op: "kill", Signal: sigkill, All: true, reply: make(chan error, 1)}
			select {
			case s.requests <- r:
			case <-vm.Gone():
				return
			}
		}
	}()
	go serveControl(l, s)
	end := s.run()
	if err := writeJSON(dir.end(), end); err != nil {
		s.note("could not note how the VM ended: %v", err)
	}
	return end.Code, nil
}

// firecracker is a running Firecracker, in its jail.
type firecracker struct {
	v       *vmFile
	dir     runDir
	cmd     *exec.Cmd
	console *console
	gone    chan struct{}
	api     fcAPI
	cg      cgroupDir
	noted   sync.Once // notePages
	raised  bool      // its files may be as long as its memory (writeMemory)
}

func startVM(v *vmFile, dir runDir) (*firecracker, error) {
	f := &firecracker{v: v, dir: dir, console: &console{most: max(1, v.ConsoleKiB) << 10}, gone: make(chan struct{}), api: newFCAPI(dir.api()), cg: cgroupOf(v.Cgroup)}
	if v.ConsoleFile != "" {
		if file, err := consoleFile(v.ConsoleFile); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "kild: this VM's console is not kept (consoleDir in the c/microvm settings): %v\n", err)
		} else {
			f.console.file, f.console.left = file, v.ConsoleFileMiB<<20
		}
	}
	f.cmd = exec.Command("/proc/self/exe", RuntimeArg, cmdJail, string(dir))
	f.cmd.Env = []string{}
	f.cmd.Stdout, f.cmd.Stderr = f.console, f.console // the guest's console is Firecracker's output
	f.cmd.WaitDelay = time.Second
	f.cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
	if err := f.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the VM's jail: %w", err)
	}
	go func() { _ = f.cmd.Wait(); close(f.gone) }()
	return f, nil
}

// consoleFile is open until this process ends. What is in it comes from a guest: only root reads it.
func consoleFile(p string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0o600)
}

func (f *firecracker) Gone() <-chan struct{} { return f.gone }
func (f *firecracker) Kill()                 { _ = f.cmd.Process.Kill() } // by pidfd: never another process
func (f *firecracker) Console() []string     { return f.console.lines() }

func (f *firecracker) Grow(ctx context.Context, i int) error {
	if err := f.limitFiles(); err != nil {
		return err
	}
	return f.api.call(ctx, "PATCH", "/drives/"+driveID(i), map[string]any{"drive_id": driveID(i), "path_on_host": jailVolume(i)})
}

// boot configures the VM and starts it. One with saved memory is loaded, and stands still.
func (f *firecracker) boot(ctx context.Context, n *guestNet) error {
	for { // until it listens
		c, err := dialUnix(ctx, f.dir.api())
		if err == nil {
			_ = c.Close()
			break
		}
		select {
		case <-f.gone:
			return errGone
		case <-ctx.Done():
			return errSilent
		case <-time.After(attemptPause):
		}
	}
	calls := f.v.apiCalls(runtime.GOARCH, n)
	if f.v.Load != nil {
		calls = f.v.loadCalls()
		f.readAhead()
	}
	for i, c := range calls {
		if i == len(calls)-1 && f.v.Load == nil {
			// The last one starts the guest. From here on the directory with the
			// sockets is root's: a Firecracker that a guest took over cannot put
			// a link to another socket of this machine in their place.
			if err := errors.Join(f.seal(), f.limitFiles()); err != nil {
				return err
			}
		}
		if err := f.api.call(ctx, "PUT", c.path, c.body); err != nil {
			select {
			case <-f.gone:
				return errGone
			default:
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return errSilent
			}
			return fmt.Errorf("start the VM: %w", err)
		}
	}
	if f.v.Load != nil {
		return errors.Join(f.seal(), f.limitFiles()) // loading made the vsock's socket; no guest has run yet
	}
	return nil
}

// largest is the size of the VM's largest disk now.
func (v *vmFile) largest() uint64 {
	n := fileSize(v.Disk)
	for _, d := range v.Volumes {
		n = max(n, fileSize(d.Path))
	}
	return uint64(max(0, n)) //nolint:gosec // not negative
}

// limitFiles keeps Firecracker from making a file longer than its largest disk
// is now. The disks belong to its user: one that a guest took over could
// otherwise fill this machine's disk through them.
func (f *firecracker) limitFiles() error {
	n := f.v.largest()
	if err := unix.Prlimit(f.cmd.Process.Pid, unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: n, Max: n}, nil); err != nil {
		return fmt.Errorf("limit how long Firecracker's files may be: %w", err)
	}
	f.raised = false
	return nil
}

func (f *firecracker) seal() error {
	fd, err := unix.Open(f.dir.shared(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fchown(fd, 0, 0); err != nil {
		return err
	}
	return unix.Fchmod(fd, 0o711) // Firecracker looks its sockets up there; it can add and remove none
}

// Why says what this side knows of a VM that ended by itself.
func (f *firecracker) Why() string {
	select {
	case <-f.gone:
	default:
		return ""
	}
	if f.cg.count("memory.events", "oom_kill") > 0 {
		return hostMemoryShort(f.v)
	}
	ws, ok := f.cmd.ProcessState.Sys().(syscall.WaitStatus)
	switch {
	case !ok || ws.Exited() && ws.ExitStatus() == 0: // the guest turned itself off
		return ""
	case ws.Exited() && ws.ExitStatus() == 148 || ws.Signaled() && ws.Signal() == syscall.SIGSYS: // FcExitCode::BadSyscall
		return "Firecracker made a system call that its own filter forbids, and was ended by it. That is a fault in Firecracker or a guest that tries to break out. Please report it with this machine's kernel version (uname -r)"
	case ws.Exited():
		if l := f.Console(); len(l) > 0 {
			return fmt.Sprintf("Firecracker ended with an error (exit code %d): %s", ws.ExitStatus(), l[len(l)-1])
		}
		return fmt.Sprintf("Firecracker ended with an error (exit code %d)", ws.ExitStatus())
	}
	return fmt.Sprintf("Firecracker was ended by a signal (%s) that did not come from Kild. Look at `dmesg` and at who has root on this machine", ws.Signal())
}

// fcAPI is Firecracker's API (firecracker.go).
type fcAPI struct{ c *http.Client }

func newFCAPI(sock string) fcAPI {
	return fcAPI{&http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return dialUnix(ctx, sock) },
		DisableKeepAlives: true,
	}}}
}

// call sends one request. An error is Firecracker's own words for what it refused.
func (a fcAPI) call(ctx context.Context, method, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if body == nil {
		b = nil
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode/100 == 2 {
		return nil
	}
	var e struct {
		Fault string `json:"fault_message"`
	}
	if json.Unmarshal(out, &e) != nil || e.Fault == "" {
		e.Fault = string(out)
	}
	return fmt.Errorf("firecracker refused %s %s: %s", method, path, printable(e.Fault, 600))
}
