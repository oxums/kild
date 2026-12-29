package buildhost

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// users is how many users a place has, as many as images use.
const users = 65536

// isolated starts a place's builder as root of namespaces of its own. On this
// machine that root is a user without rights and without files: no program with
// setuid, no /etc/subuid and no setting of the kernel is needed, as this process
// may do it. With component "" it only tries whether that works.
func (h *Host) isolated(p *place, component, token string) (*tree, error) {
	uid := int(h.o.FirstUID()) + p.n*users
	argv := append(slices.Clone(h.o.Init), "")
	env := []string{"PATH=" + searchPath(), "USER=root", "LANG=C.UTF-8"}
	if component != "" {
		if err := own(p.dir, uid); err != nil {
			return nil, err
		}
		argv[len(argv)-1] = p.dir
		argv = append(append(argv, h.o.Builder...), component)
		env = append(env, "HOME="+filepath.Join(p.dir, "home"), "TMPDIR="+filepath.Join(p.dir, "tmp"),
			sdk.EnvMagic+"="+sdk.MagicValue, sdk.EnvProtocol+"="+strconv.Itoa(sdk.ProtocolVersion), sdk.EnvTransport+"=unix", sdk.EnvSocket+"="+socketOf(p),
			sdk.EnvToken+"="+token, sdk.EnvInstance+"=buildhost", sdk.EnvStateDir+"="+filepath.Join(p.dir, "state"), sdk.EnvLogLevel+"=info")
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} { // base images come through it
			if v := os.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	cg, err := os.Open(filepath.Join(cgroup.Root, h.cgroup(p)))
	if err != nil {
		return nil, fmt.Errorf("open the cgroup of builds: %w", err)
	}
	defer func() { _ = cg.Close() }()

	ids := []syscall.SysProcIDMap{{HostID: uid, Size: users}}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = "/", env, time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS,
		UidMappings: ids, GidMappings: ids, GidMappingsEnableSetgroups: true,
		Credential: &syscall.Credential{}, // root in there, and none of this process's groups
		Setsid:     true, Pdeathsig: syscall.SIGKILL,
		UseCgroupFD: true, CgroupFD: int(cg.Fd()), // never outside of its limits
	}
	t := &tree{hello: make(chan struct{}), done: make(chan struct{})}
	t.Client = h.client(p, token, uid)
	t.last.each = func(l string) { h.o.Log.Debug("builder", "place", p.n, "line", l) }
	cmd.Stderr = &t.last
	greeted := false
	cmd.Stdout = &lines{each: func(l string) {
		if !greeted && strings.HasPrefix(l, "kild|") { // where it listens was not its choice
			greeted = true
			close(t.hello)
		}
	}}
	stdin, err := cmd.StdinPipe() // the builder ends when it is closed, so also with this process
	if err != nil {
		return nil, err
	}
	t.end = func(limit time.Duration) error {
		_ = cmd.Process.Signal(syscall.SIGTERM) // Init tells everything in there, so BuildKit writes down what it has
		select {
		case <-t.done:
		case <-time.After(limit):
		}
		err := cgroup.End(h.cgroup(p), limit)
		_ = stdin.Close()
		return err
	}
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // the kernel ends the tree with the thread that started it (prctl(2), PR_SET_PDEATHSIG)
		defer runtime.UnlockOSThread()
		err := cmd.Start()
		started <- err
		if err != nil {
			return
		}
		if err := cmd.Wait(); err != nil {
			_, _ = t.last.Write([]byte(err.Error() + "\n"))
		}
		close(t.done)
	}()
	if err := <-started; err != nil {
		return nil, fmt.Errorf("start a process in namespaces of its own: %w", err)
	}
	return t, nil
}

func searchPath() string {
	if p := os.Getenv("PATH"); p != "" {
		return p
	}
	return "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
}

// makeDir makes the folder of all places, which is this process's own: only it
// makes and deletes places.
func makeDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		return fmt.Errorf("the folder for builds %s is not a folder. Remove it, or set agent.builds.dir to another one", dir)
	}
	err := os.MkdirAll(dir, 0o711)
	if err == nil {
		err = os.Lchown(dir, os.Geteuid(), os.Getegid())
	}
	if err == nil {
		err = os.Chmod(dir, 0o711) //nolint:gosec // the builders' users have to get to their own places
	}
	if err != nil {
		return fmt.Errorf("make the folder for builds: %w", err)
	}
	return nil
}

// own makes the folder of a place. One of another user is from before somebody
// changed agent.builds.first_uid, and nothing in it can be used.
func own(dir string, uid int) error {
	if fi, err := os.Lstat(dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); fi.IsDir() && ok && int(st.Uid) == uid {
			return nil
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("delete an old build cache: %w", err)
		}
	}
	err := os.Mkdir(dir, 0o700)
	if err == nil {
		err = os.Lchown(dir, uid, uid)
	}
	if err != nil {
		return fmt.Errorf("make the folder of a build: %w", err)
	}
	return nil
}

// sweep ends what an agent that was killed left, and deletes its sources. The
// kernel ended the processes with it (Pdeathsig); this is for the ones it could not.
func (h *Host) sweep() {
	if err := cgroup.End(h.o.Cgroup, h.o.Stop()); err != nil {
		h.o.Log.Warn("builds of the agent before this one could not be ended", "err", err)
	}
	places, _ := os.ReadDir(h.o.Dir)
	for _, d := range places {
		h.clean(filepath.Join(h.o.Dir, d.Name()))
	}
}

// clean deletes what a build that was cut short left in its place: the source.
// A build made what is in there, so a link in it leads nowhere.
func (h *Host) clean(dir string) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	for _, x := range []string{"work/builds", "work/detect", "tmp"} {
		if err := root.RemoveAll(x); err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.o.Log.Warn("could not delete what is left of a build", "folder", filepath.Join(dir, x), "err", err)
		}
	}
}

// Check is why nothing can be built on this machine, one of the codes above and
// the system's words, "" when it can. It tries.
func (h *Host) Check() (code, detail string) {
	if os.Geteuid() != 0 {
		return NoRoot, ""
	}
	p := &place{n: checkPlace} // of its own: builds may run
	defer func() { _ = cgroup.End(h.cgroup(p), h.o.Stop()) }()
	if err := cgroup.Make(h.cgroup(p), []cgroup.Limit{{File: "memory.max", Value: "max", Must: true}, {File: "cpu.max", Value: cgroup.CPUMax(0), Must: true}}); err != nil {
		return NoCgroups, err.Error()
	}
	t, err := h.isolated(p, "", "")
	if err != nil {
		return NoNamespaces, err.Error()
	}
	select {
	case <-t.done:
	case <-time.After(h.o.Start()):
	}
	if !t.over() || !strings.Contains(t.said(), works) {
		return NoNamespaces, strings.TrimPrefix(t.said(), ": ")
	}
	return "", ""
}

// works is what Init says when it was only to try.
const works = "builds work here"

// Init is the first process of a builder's namespaces. args are the folder of
// its place and the command line of the builder; an empty folder only tries. It
// gives them what they need of a machine, starts the builder, and ends with it.
func Init(args []string) error {
	if os.Getpid() != 1 || len(args) == 0 {
		return errors.New("this is started by the kild agent, and not by hand")
	}
	names := nameservers()
	const flags = unix.MS_NOSUID | unix.MS_NODEV
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make the mounts private: %w", err)
	}
	for _, m := range []struct {
		typ, at, opts string
		flags         uintptr
	}{
		{"proc", "/proc", "", flags | unix.MS_NOEXEC}, // of these processes: BuildKit's containers mount one too
		{"tmpfs", "/tmp", "mode=1777", flags},
		{"tmpfs", "/run", "mode=755", flags}, // without the sockets of this machine's services, which any user may talk to
	} {
		if err := unix.Mount(m.typ, m.at, m.typ, m.flags, m.opts); err != nil {
			return fmt.Errorf("mount %s: %w", m.at, err)
		}
	}
	for file, text := range names {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err == nil {
			_ = os.WriteFile(file, text, 0o644) //nolint:gosec // everybody reads it
		}
	}
	// When memory runs out, a build goes before any service, and before the agent this comes from.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("500"), 0)
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{})
	dir, argv := args[0], args[1:]
	if dir == "" {
		_, err := fmt.Fprintln(os.Stderr, works)
		return err
	}
	_ = os.RemoveAll(filepath.Join(dir, "tmp"))
	for _, d := range []string{"tmp", "home", "work", "state"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("builds run as a user without rights, who cannot get to %s: every folder above it has to let others through (chmod o+x). Or set agent.builds.dir to another folder", dir)
		} else if err != nil {
			return fmt.Errorf("make the folders of a build: %w", err)
		}
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		return err
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	builder, err := os.StartProcess(argv[0], argv, &os.ProcAttr{Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}})
	if err != nil {
		return fmt.Errorf("start the builder: %w", err)
	}
	ending := make(chan struct{})
	go func() {
		<-term
		close(ending)
		_ = syscall.Kill(-1, syscall.SIGTERM) // everybody in here but this process
	}()
	for { // whoever loses its parent in here is this process's child
		var how syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &how, 0, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil: // nobody is left
			return nil
		case pid == builder.Pid:
			select {
			case <-ending: // BuildKit may need a moment longer
			default:
				if how.Exited() && how.ExitStatus() == 0 {
					return nil
				}
				return fmt.Errorf("the builder ended by itself: %s", ended(how))
			}
		}
	}
}

func ended(s syscall.WaitStatus) string {
	if s.Signaled() {
		return "signal " + s.Signal().String()
	}
	return "exit status " + strconv.Itoa(s.ExitStatus())
}

// nameservers are the files below /run that /etc/resolv.conf and BuildKit read.
func nameservers() map[string][]byte {
	out := map[string][]byte{}
	files := []string{"/run/systemd/resolve/resolv.conf", "/run/systemd/resolve/stub-resolv.conf"}
	if f, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && strings.HasPrefix(f, "/run/") {
		files = append(files, f)
	}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			out[f] = b
		}
	}
	return out
}
