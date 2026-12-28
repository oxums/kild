package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/emulation"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/helpers"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// Emulation (D391): this machine runs images of other processors after one
// click. What is downloaded, its checksum and how it is registered are fixed
// here; a caller only names the processor.

var (
	setEmulationMirror = config.NewString("node.emulation.mirror", "",
		config.Desc("Mirror for the emulator", "Where this machine downloads QEMU from when emulation is turned on, for one that does not reach GitHub: an http(s) address or a folder, with the file at <mirror>/github.com/tonistiigi/binfmt/…. Its checksum is checked all the same. Set it in the machine's agent.yaml. Empty: helpers.mirror, else GitHub."))
	setEmulationCheck = config.NewDuration("agent.emulation.check_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Look after emulation", "How often the agent checks that what was turned on is still registered with the kernel, and registers it again. A restart of systemd-binfmt, which some packages do when they are installed, takes every handler away."))
	setEmulationRetry = config.NewDuration("agent.emulation.retry", 15*time.Minute, config.UnitOf("ms"), config.Range(1000, 86_400_000), config.IsAdvanced(),
		config.Desc("Try emulation again", "How long the agent waits after it could not download or start the emulator of a new version, before it tries again by itself. The one that is on the disk already is used meanwhile."))
)

// emulator turns emulation on and off. The functions are the machine's; tests have their own.
type emulator struct {
	a  *Agent
	mu sync.Mutex // held while the kernel's list and the file change, never during a download

	look       func() map[string]emulation.Handler
	blocked    func() *emulation.Problem
	register   func(arch, interpreter string) error
	unregister func(arch string) error
	works      func(ctx context.Context, arch string) error
	version    func(ctx context.Context, interpreter string) string
	allow      func(ctx context.Context, arch string) error // containers may use it
	allowed    func(ctx context.Context, arch string) bool
	helpers    *helpers.Manager

	troubleMu sync.Mutex
	trouble   map[string]trouble // by processor: why what was turned on does not work, or an update of it
}

type trouble struct {
	err   error
	again time.Time
}

func newEmulator(a *Agent) *emulator {
	state := StateDir(a.cfg)
	return &emulator{a: a, trouble: map[string]trouble{},
		look:       func() map[string]emulation.Handler { return emulation.Here(emulation.Dir) },
		blocked:    func() *emulation.Problem { return emulation.Blocked(emulation.Dir) },
		register:   func(arch, path string) error { return emulation.Register(emulation.Dir, arch, path) },
		unregister: func(arch string) error { return emulation.Unregister(emulation.Dir, arch) },
		works:      func(ctx context.Context, arch string) error { return emulation.Works(ctx, state, arch) },
		version:    emulatorVersion, allow: a.allowEmulation, allowed: a.emulationAllowed,
		helpers: helpers.New(helpers.Options{Config: a.cfg, Dir: filepath.Join(state, "emulation"), Mirror: func() string { return setEmulationMirror.Get(a.cfg, config.Instance) }}),
	}
}

// wantedPath is the list of processors that were turned on here.
func (e *emulator) wantedPath() string { return filepath.Join(StateDir(e.a.cfg), "emulation.json") }

func (e *emulator) wanted() (archs []string) {
	raw, err := os.ReadFile(e.wantedPath())
	if err == nil {
		err = json.Unmarshal(raw, &archs)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.failed("list", fmt.Errorf("%s cannot be read, so nothing is turned on again: %w. Turn emulation on again on the machine's page", e.wantedPath(), err))
	}
	return slices.DeleteFunc(archs, func(a string) bool { return !slices.Contains(emulation.Others(), a) })
}

func (e *emulator) want(arch string, on bool) error {
	list := slices.DeleteFunc(e.wanted(), func(a string) bool { return a == arch })
	if on {
		list = append(list, arch)
	}
	raw, err := json.Marshal(list)
	if err == nil {
		if err = os.WriteFile(e.wantedPath()+".new", raw, 0o600); err == nil { // whole or not at all
			err = os.Rename(e.wantedPath()+".new", e.wantedPath())
		}
	}
	if err != nil {
		return fmt.Errorf("remember that emulation is on or off: %w. Check the free space and the permissions of %s", err, StateDir(e.a.cfg))
	}
	return nil
}

// path is where the pinned emulator for arch is, or would be.
func (e *emulator) path(arch string) string {
	return filepath.Join(filepath.Dir(e.helpers.Status(emulation.Helper).Path), emulation.Binary(arch))
}

// files are the emulators for arch on the disk: the pinned one first, then what
// an older Kild pinned, which goes on until the new one is here and works.
func (e *emulator) files(arch string) (out []string) {
	if e.helpers.Status(emulation.Helper).Cached {
		out = append(out, e.path(arch))
	}
	for _, v := range e.helpers.Installed(emulation.Helper) {
		p := filepath.Join(filepath.Dir(v.Path), emulation.Binary(arch))
		if _, err := os.Stat(p); err == nil && p != e.path(arch) {
			out = append(out, p)
		}
	}
	return out
}

// current reports a handler that needs nothing: somebody else's, or Kild's with the pinned emulator.
func (e *emulator) current(h emulation.Handler, arch string) bool {
	return h.Usable() && (!h.Ours() || h.Interpreter == e.path(arch))
}

// on makes sure containers can start programs of arch: with the handler that is
// there, whoever registered it, else with Kild's own. offline: with what is on
// the disk. An error does not mean that it is off: an older emulator can be in use.
func (e *emulator) on(ctx context.Context, arch string, offline bool) error {
	if e.current(e.look()[arch], arch) && e.works(ctx, arch) == nil {
		return nil
	}
	if p := e.blocked(); p != nil {
		return p
	}
	var failed error
	if !offline {
		if _, err := e.helpers.Ensure(ctx, emulation.Helper); err != nil {
			var h *helpers.Error
			if errors.As(err, &h) { // its fix is about another command; the server has the one for this
				err = errors.New(h.What + ": " + h.Why)
			}
			failed = &emulation.Problem{Code: emulation.Download, Err: err}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	files := e.files(arch)
	if len(files) == 0 && failed == nil {
		return &emulation.Problem{Code: emulation.Download, Err: errors.New("QEMU is not on the disk")}
	}
	for _, path := range files {
		h := e.look()[arch]
		if !h.Ours() || !h.Usable() || h.Interpreter != path {
			if err := e.register(arch, path); err != nil {
				return errors.Join(failed, err)
			}
		}
		err := e.works(ctx, arch)
		if err == nil {
			if path == e.path(arch) {
				_, _ = e.helpers.Prune(false) // what an older Kild pinned; the kernel keeps what runs
			}
			return failed
		}
		failed = errors.Join(failed, err, e.unregister(arch))
	}
	return failed
}

// set is what the button does.
func (e *emulator) set(ctx context.Context, arch string, on bool) error {
	if on {
		if err := e.on(ctx, arch, false); err != nil && (!e.look()[arch].Usable() || e.works(ctx, arch) != nil) {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.want(arch, on); err != nil { // off: first, so that nothing registers it again
		return err
	}
	if on {
		return e.allow(ctx, arch)
	}
	e.fine(arch)
	if err := e.unregister(arch); err != nil {
		return err
	}
	if len(e.wanted()) == 0 {
		_, _ = e.helpers.Remove(emulation.Helper)
	}
	return nil
}

// keep registers again what the kernel forgot: at the agent's start, after a
// reboot, and whenever something took every handler away. offline: only with
// what is on the disk, so that the agent's start never waits for a network.
func (e *emulator) keep(ctx context.Context, offline bool) {
	for _, arch := range e.wanted() {
		h := e.look()[arch]
		if e.current(h, arch) {
			e.fine(arch)
			continue
		}
		t := e.troubled(arch)
		wait := offline || time.Now().Before(t.again)
		if wait && h.Usable() {
			continue // the older one works on
		}
		err := e.on(ctx, arch, wait)
		if !slices.Contains(e.wanted(), arch) { // it was turned off meanwhile
			e.mu.Lock()
			_ = e.unregister(arch)
			e.mu.Unlock()
			continue
		}
		if now := e.look()[arch]; now.Usable() && now != h {
			e.a.log.Info("registered the emulator with the kernel again", "architecture", arch, "emulator", now.Interpreter)
		}
		switch {
		case err == nil:
			e.fine(arch)
		case !wait:
			e.failed(arch, err)
		}
	}
}

func (e *emulator) troubled(about string) trouble {
	e.troubleMu.Lock()
	defer e.troubleMu.Unlock()
	return e.trouble[about]
}

func (e *emulator) fine(about string) {
	e.troubleMu.Lock()
	defer e.troubleMu.Unlock()
	delete(e.trouble, about)
}

// failed keeps an error for the machine's page, and logs it once.
func (e *emulator) failed(about string, err error) {
	e.troubleMu.Lock()
	defer e.troubleMu.Unlock()
	if was := e.trouble[about].err; was == nil || was.Error() != err.Error() {
		e.a.log.Warn("emulation was turned on, and something is wrong with it", "about", about, "err", err)
	}
	e.trouble[about] = trouble{err, time.Now().Add(setEmulationRetry.Get(e.a.cfg, config.Instance))}
}

func (e *emulator) run(ctx context.Context) {
	for {
		e.keep(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-time.After(setEmulationCheck.Get(e.a.cfg, config.Instance)):
		}
	}
}

// state is what the machine can do now, which the test program decides.
func (e *emulator) state(ctx context.Context, name string, failed error) *agentv1.Emulator {
	h := e.look()[name]
	out := &agentv1.Emulator{Architecture: arch(name), Wanted: slices.Contains(e.wanted(), name), Ours: h.Ours(), Handler: h.Name}
	err := failed
	if err == nil && h.Usable() {
		if err = e.works(ctx, name); err == nil {
			out.On = e.allowed(ctx, name)
			if !h.Ours() {
				out.Version = e.version(ctx, h.Interpreter)
			}
		}
	}
	for _, v := range e.helpers.Installed(emulation.Helper) {
		if h.Ours() && filepath.Dir(v.Path) == filepath.Dir(h.Interpreter) {
			out.Version = v.Version
		}
	}
	if err == nil && !h.Usable() {
		if p := e.blocked(); p != nil { // said before anybody clicks
			err = p
		} else if out.Wanted {
			err = e.troubled(name).err
		}
	}
	if err != nil {
		out.Problem, out.Detail = emulation.Refused, err.Error()
		var p *emulation.Problem
		if errors.As(err, &p) {
			out.Problem = p.Code
		}
	}
	return out
}

var versionRE = regexp.MustCompile(`version (\d[\w.+~-]*)`)

// emulatorVersion asks an emulator that somebody else installed, as nobody. Inside
// an image or a virtual machine's folder it is not there to be asked.
func emulatorVersion(ctx context.Context, interpreter string) string {
	if !filepath.IsAbs(interpreter) {
		return ""
	}
	if _, err := os.Stat(interpreter); err != nil {
		return ""
	}
	r := runPrograms(ctx, []fixes.Program{{Argv: []string{interpreter, "--version"}}}, 5*time.Second, 4096, false, func(p string) string { return p }, func() {})
	if m := versionRE.FindSubmatch(r.Output); m != nil {
		return string(m[1])
	}
	return ""
}

type emulationConfig struct {
	On    bool     `json:"emulation"`
	Archs []string `json:"emulatedArchitectures"`
}

// emulationOf reads the settings of this machine's c/container instances, by name.
func (a *Agent) emulationOf(ctx context.Context) map[string]emulationConfig {
	out := map[string]emulationConfig{}
	for _, s := range a.host.List() {
		if s.Component != "c/container" {
			continue
		}
		if rc, err := a.host.Config(ctx, s.ID); err == nil {
			var c emulationConfig
			if json.Unmarshal(rc.Config, &c) == nil {
				out[s.Name] = c
			}
		}
	}
	return out
}

func (a *Agent) emulationAllowed(ctx context.Context, arch string) bool {
	for _, c := range a.emulationOf(ctx) {
		if !c.On || !slices.Contains(c.Archs, arch) {
			return false
		}
	}
	return true
}

// allowEmulation turns on "Allow emulation" in c/container, which runs services.
func (a *Agent) allowEmulation(ctx context.Context, arch string) error {
	for name, c := range a.emulationOf(ctx) {
		if c.On && slices.Contains(c.Archs, arch) {
			continue
		}
		if !c.On { // the list is every processor by default, and only one was asked for
			c.Archs = nil
		}
		raw, err := json.Marshal(emulationConfig{true, append(c.Archs, arch)})
		if err != nil {
			return err
		}
		s, _ := a.instanceByName(name)
		full, err := a.host.Config(ctx, s.ID)
		if err != nil {
			return err
		}
		if raw, err = mergeConfig(full.Config, raw); err != nil {
			return err
		}
		if _, err := a.put(ctx, name, s.Component, raw); err != nil {
			return fmt.Errorf("the emulator works, and %s could not be told to use it: %w", name, err)
		}
	}
	return nil
}

func (s *service) GetEmulation(ctx context.Context, _ *connect.Request[agentv1.GetEmulationRequest]) (*connect.Response[agentv1.GetEmulationResponse], error) {
	res := &agentv1.GetEmulationResponse{}
	for _, a := range emulation.Others() {
		res.Emulators = append(res.Emulators, s.a.emul.state(ctx, a, nil))
	}
	return connect.NewResponse(res), nil
}

func (s *service) SetEmulation(ctx context.Context, req *connect.Request[agentv1.SetEmulationRequest]) (*connect.Response[agentv1.SetEmulationResponse], error) {
	a := archName(req.Msg.Architecture)
	if !slices.Contains(emulation.Others(), a) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("this machine is %s and can emulate %v, not %q", runtime.GOARCH, emulation.Others(), a))
	}
	err := s.a.emul.set(ctx, a, req.Msg.On)
	if err != nil {
		s.a.log.Warn("emulation could not be changed", "architecture", a, "on", req.Msg.On, "err", err)
	} else {
		s.a.log.Info("emulation was changed", "architecture", a, "on", req.Msg.On)
	}
	return connect.NewResponse(&agentv1.SetEmulationResponse{Emulator: s.a.emul.state(ctx, a, err)}), nil
}

// Emulation is what the client's machine can run beside its own processor's programs.
func (c *Client) Emulation(ctx context.Context) ([]*agentv1.Emulator, error) {
	res, err := c.Agent.GetEmulation(ctx, connect.NewRequest(&agentv1.GetEmulationRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Emulators, nil
}

// SetEmulation turns one processor on or off. What went wrong there is in the answer.
func (c *Client) SetEmulation(ctx context.Context, architecture string, on bool) (*agentv1.Emulator, error) {
	res, err := c.Agent.SetEmulation(ctx, connect.NewRequest(&agentv1.SetEmulationRequest{Architecture: arch(architecture), On: on}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Emulator, nil
}
