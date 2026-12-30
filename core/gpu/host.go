package gpu

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Problem is an error that says what helps.
type Problem struct{ What, Fix, Command string }

func (p *Problem) Error() string {
	s := p.What
	if p.Fix != "" {
		s += ". " + p.Fix
	}
	if p.Command != "" {
		s += ": " + p.Command
	}
	return s
}

// Host is the GPUs of this machine as one backend sees and gives them.
type Host struct {
	Settings Settings
	Vendor   Vendor
	// Dirs are the folders with device files, the last one first choice.
	Dirs []string
	// Backend is this instance's name among those of the machine.
	Backend string
	// Containers reads all of the backend's containers, by name.
	Containers func(ctx context.Context) (map[string]Container, error)
	// Check adds what else the backend needs to the checklist, once the driver is known.
	Check func(ctx context.Context, s *State)
	// NoParts is why the backend cannot give a part of a card (MIG), "" when it can.
	NoParts string

	// For tests: who may change a file, where the claims are, and the processes.
	Trust           func(name string) error
	ClaimsDir, Proc string

	mu    sync.Mutex
	last  *State
	busy  chan struct{}     // a look is under way
	known map[string]Device // every card nvidia-smi ever listed, to name one that is gone; only a look uses it
}

// starts has the containers between Take and Release. It belongs to the process
// and not to a Host: "Test connection" looks with a Host of its own, and must
// not take a start that is under way for one that is over.
var starts sync.Map // of start

type start struct{ dir, backend, container string }

func (h *Host) start(container string) start { return start{h.claimsDir(), h.Backend, container} }

func (h *Host) starting(container string) bool {
	_, ok := starts.Load(h.start(container))
	return ok
}

// State is what a look at the machine found.
type State struct {
	Steps   []*componentv1.TestStep // the checklist
	Driver  string                  // its version, "" without one
	Devices []Device
	file    string // the device file in use
	at      time.Time
}

// Add adds a line to the checklist: a good one that says msg, or err.
func (s *State) Add(id, name, msg string, err error) bool {
	step := &componentv1.TestStep{Id: id, Name: name, State: "ok", Ok: true, Message: msg}
	if err != nil {
		step.State, step.Ok, step.Message = "error", false, err.Error()
		if p := (*Problem)(nil); errors.As(err, &p) {
			step.Message, step.Fix, step.Command = p.What, p.Fix, p.Command
		}
	}
	s.Steps = append(s.Steps, step)
	return err == nil
}

// Skip adds a line that has to wait for one before it.
func (s *State) Skip(id, name, msg string) {
	s.Steps = append(s.Steps, &componentv1.TestStep{Id: id, Name: name, State: "skipped", Ok: true, Message: msg})
}

// Why is the first thing that keeps the machine from giving anybody a GPU, "" when it can.
func (s *State) Why() string {
	for _, x := range s.Steps {
		if x.State == "error" {
			return (&Problem{x.Message, x.Fix, x.Command}).Error()
		}
	}
	return ""
}

func (h *Host) trust(name string) error {
	if h.Trust != nil {
		return h.Trust(name)
	}
	return rootOnly(name)
}

func (h *Host) proc() string { return cmp.Or(h.Proc, "/proc") }

func (h *Host) claimsDir() string { return cmp.Or(h.ClaimsDir, claimsDir) }

// id is a device's name in the contract and for the runtimes.
func (h *Host) id(uuid string) string { return h.Vendor.Kind + "=" + uuid }

// Look waits for an answer that is not older than the settings allow.
func (h *Host) Look(ctx context.Context) *State {
	s, busy := h.now(ctx)
	if busy == nil {
		return s
	}
	select {
	case <-busy:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.last
	case <-ctx.Done():
		return s
	}
}

// now is the last answer. If it is too old, a new look starts, and busy closes
// once that is done. Nothing but a start and a test waits for it: a driver that
// hangs must not hold up the services that have no GPU.
func (h *Host) now(ctx context.Context) (s *State, busy <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy == nil && (h.last == nil || time.Since(h.last.at) >= h.Settings.refresh()) {
		done := make(chan struct{})
		h.busy = done
		go func() {
			s := &State{}
			h.fill(context.WithoutCancel(ctx), s)
			s.at = time.Now()
			h.mu.Lock()
			h.last, h.busy = s, nil
			h.mu.Unlock()
			close(done)
		}()
	}
	if s = h.last; s == nil {
		s = &State{}
		s.Add("gpu-driver", "GPU driver", "", errNoAnswer)
	}
	if h.busy != nil {
		busy = h.busy
	}
	return s, busy
}

func (h *Host) fill(ctx context.Context, s *State) {
	lctx, cancel := context.WithTimeout(ctx, h.Settings.Timeout())
	l, err := h.Vendor.List(lctx)
	cancel()
	s.Driver = l.Driver
	names := map[string]int{}
	for _, d := range l.Devices {
		names[d.String()]++
	}
	found := "Driver " + l.Driver
	for _, n := range slices.Sorted(maps.Keys(names)) {
		found += fmt.Sprintf(", %d x %s", names[n], n)
	}
	driver := s.Add("gpu-driver", "GPU driver", found, err)
	var version string
	exe, err := exec.LookPath(h.Vendor.Hooks[len(h.Vendor.Hooks)-1])
	if err != nil {
		err = upgrade("NVIDIA's container toolkit is not installed. It describes the cards to containers")
	} else if err = h.trust(exe); err == nil {
		version, err = h.toolkit(ctx, exe)
	}
	toolkit := s.Add("gpu-toolkit", "Container toolkit", "Version "+version, err)
	if h.Check != nil {
		h.Check(ctx, s)
	}
	if !driver || !toolkit {
		s.Skip("gpu-file", "Device file", "Comes with the driver and the toolkit")
		return
	}
	files, err := h.files()
	if err != nil {
		s.Add("gpu-file", "Device file", "", err)
		return
	}
	s.file = files[0].path
	h.compare(ctx, s, l, files)
	if err := h.update(ctx, func(all []claim) ([]claim, error) { return all, nil }); err != nil {
		s.Add("gpu-claims", "GPUs in use", "", err)
	}
}

// missing explains a machine without a device file.
func (h *Host) missing() error {
	if len(h.Dirs) == 0 {
		return errors.New("no folder with device files is set, so Kild knows nothing about the GPUs. Set one, usually /etc/cdi")
	}
	p := &Problem{What: "no device file describes the GPUs. The toolkit writes one when it is installed, if the driver runs by then",
		Fix: "Write it now", Command: renew(h.Dirs[0] + "/nvidia.yaml")}
	for _, dir := range []string{"/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		if _, err := os.Stat(dir + "/nvidia-cdi-refresh.service"); err == nil && slices.Contains(h.Dirs, "/var/run/cdi") { // where it writes
			p.Command = "sudo systemctl restart nvidia-cdi-refresh.service"
		}
	}
	return p
}

// compare holds the cards the driver lists against those the device files describe.
func (h *Host) compare(ctx context.Context, s *State, l Listing, files []*file) {
	var first error
	good, seen, checked := 0, map[string]bool{}, map[string]error{}
	if h.known == nil {
		h.known = map[string]Device{}
	}
	add := func(d Device, err error) {
		if err == nil {
			good++
		} else {
			d.Reason, first = err.Error(), cmp.Or(first, err)
		}
		seen[d.UUID] = true
		s.Devices = append(s.Devices, d)
	}
	for _, d := range l.Devices {
		h.known[d.UUID] = d
		if slices.Contains(h.Settings.GPUExclude, d.UUID) || slices.Contains(h.Settings.GPUExclude, h.id(d.UUID)) {
			d.Reason, seen[d.UUID] = "an admin took it out of use, in the settings of this backend (gpuExclude)", true
			s.Devices = append(s.Devices, d)
			continue
		}
		var err error
		if d.Reason != "" {
			err = errors.New(d.Reason)
		} else if d.Part() && h.NoParts != "" {
			err = errors.New(h.NoParts)
		} else {
			_, err = h.edits(ctx, files, []Device{d}, checked)
		}
		add(d, err)
	}
	for _, f := range files { // what the driver does not list any more
		for _, x := range f.Devices {
			if seen[x.Name] || !strings.HasPrefix(x.Name, "GPU-") && !strings.HasPrefix(x.Name, "MIG-") { // "all", or the number of a card
				continue
			}
			d := h.known[x.Name]
			d.UUID, d.Nodes = x.Name, nil // they may be another card's by now
			what := fmt.Sprintf("the driver does not list %s any more. Either it was removed or split, or it stopped answering (\"fallen off the bus\", Xid 79), mostly from heat or too little power", d)
			if l.Trouble != "" {
				what += ". nvidia-smi says: " + l.Trouble
			}
			add(d, &Problem{What: what, Fix: "If it is still built in, restart the machine and look at the kernel's log. If it was removed or split, write the device file again", Command: renew(f.path)})
		}
	}
	s.Add("gpu-file", "Device file", s.file+" is up to date", first)
	if step := s.Steps[len(s.Steps)-1]; first != nil && good > 0 { // the others work
		step.State, step.Ok = "warn", true
	}
}

// update runs change on the claims of the whole machine, which know this
// backend's containers by then.
func (h *Host) update(ctx context.Context, change func([]claim) ([]claim, error)) error {
	c := &claims{dir: h.claimsDir(), proc: h.proc(), trust: h.trust, grace: h.Settings.Timeout()}
	return c.update(ctx, h.Settings.Timeout(), func(all []claim) ([]claim, error) {
		own, err := h.Containers(ctx)
		if err != nil {
			return nil, fmt.Errorf("this backend's containers cannot be listed, so nobody knows which GPUs they have: %w", err)
		}
		if all, err = c.live(c.mine(all, h.Backend, own, h.starting)); err != nil {
			return nil, err
		}
		return change(all)
	})
}

// Given are the devices a container got.
type Given struct {
	IDs     []string // their qualified names, for Label
	Devices []Device
	Edits   *Edits
}

func (g *Given) String() string {
	var s []string
	for _, d := range g.Devices {
		s = append(s, fmt.Sprintf("%s [%s]", d, d.UUID))
	}
	return strings.Join(s, ", ")
}

// errLeft is said when a container is gone and a process of it is not. A new
// one of the same name would hide that process, and its card would count as free.
var errLeft = &Problem{What: "a process of this service's last start is still there, so the GPU it had is not free yet. One that does not even end when it is killed waits for a card that failed",
	Fix: "If this stays, restart the machine", Command: "sudo reboot"}

// Take gives free devices to a container that is about to start. The caller
// writes g.IDs on it (Label), and calls Release when the start ended, however
// it did.
func (h *Host) Take(ctx context.Context, container, workload string, r Request) (*Given, error) {
	s := h.Look(ctx)
	if why := s.Why(); why != "" {
		return nil, fmt.Errorf("this machine cannot give a GPU to a service: %s", why)
	}
	files, err := h.files() // read again: the driver may have been updated since the look
	if err != nil {
		return nil, err
	}
	g := &Given{}
	take := func(all []claim) ([]claim, error) {
		own := func(x claim) bool { return x.Backend == h.Backend && x.Container == container }
		if slices.ContainsFunc(all, func(x claim) bool { return own(x) && !x.Starting }) {
			return nil, errLeft
		}
		all = slices.DeleteFunc(all, own) // a start that was cut off
		held := map[string]bool{}
		for _, d := range s.Devices {
			held[d.UUID] = slices.ContainsFunc(all, func(x claim) bool { return x.reaches(d) })
		}
		var err error
		if g.Devices, err = Choose(h.Vendor.Name, s.Devices, held, r); err != nil {
			return nil, err
		}
		x := claim{Backend: h.Backend, Container: container, Workload: workload, Starting: true, PID: os.Getpid(), Since: time.Now().UnixMilli()}
		x.Began = began(h.proc(), x.PID)
		for _, d := range g.Devices {
			x.GPUs, x.Nodes, g.IDs = append(x.GPUs, d.UUID), append(x.Nodes, d.Nodes...), append(g.IDs, h.id(d.UUID))
		}
		if g.Edits, err = h.edits(ctx, files, g.Devices, map[string]error{}); err != nil {
			return nil, err
		}
		starts.Store(h.start(container), true)
		return append(all, x), nil
	}
	for begun := time.Now(); ; time.Sleep(200 * time.Millisecond) { // the last process may just be ending
		if err = h.update(ctx, take); !errors.Is(err, errLeft) || ctx.Err() != nil || time.Since(begun) > h.Settings.Timeout() {
			break
		}
	}
	if err != nil {
		h.Release(ctx, container)
		return nil, err
	}
	return g, nil
}

// Starts notes that the runtime starts the container now: from here on it may
// go on with that when this process is gone.
func (h *Host) Starts(ctx context.Context, container string) error {
	return h.update(ctx, func(all []claim) ([]claim, error) {
		for i := range all {
			if x := &all[i]; x.Backend == h.Backend && x.Container == container && x.Starting {
				x.Since = time.Now().UnixMilli()
			}
		}
		return all, nil
	})
}

// Seen reports whether a started process is where the claims look for it. If it
// were not, its card would count as free while it runs.
func (h *Host) Seen(pid int, container string) error {
	data, err := os.ReadFile(fmt.Sprintf("%s/%d/cgroup", h.proc(), pid))
	names := map[string]bool{}
	addCgroups(names, string(data))
	if err != nil || !names[container] {
		return fmt.Errorf("the container's process %d is not in a cgroup named %s but in %q, so Kild could not tell when its GPU is free again. "+
			"The runtime has to give each container a cgroup of its own, on the machine that Kild's agent runs on", pid, container, strings.TrimSpace(string(data)))
	}
	return nil
}

// Release ends what Take began. From here on the container has its devices as
// long as it runs.
func (h *Host) Release(ctx context.Context, container string) {
	if _, had := starts.LoadAndDelete(h.start(container)); had { // when this fails, the next one does it (mine)
		_ = h.update(context.WithoutCancel(ctx), func(all []claim) ([]claim, error) { return all, nil })
	}
}

// Off is why nobody gets a GPU before an admin turned it on.
const Off = "GPUs are off for this backend. An admin can turn them on in Settings, Components, this backend, under GPUs"

// Support says whether this machine can give GPUs to services now.
func (h *Host) Support(ctx context.Context) *containerv1.GpuSupport {
	if !h.Settings.GPU {
		return &containerv1.GpuSupport{Reason: Off}
	}
	s, _ := h.now(ctx)
	if why := s.Why(); why != "" {
		return &containerv1.GpuSupport{Reason: why}
	}
	return &containerv1.GpuSupport{Ready: true, Vendors: []string{h.Vendor.Name}}
}

// List is the machine's GPUs, each with the workload that has it.
func (h *Host) List(ctx context.Context) []*containerv1.Gpu {
	if !h.Settings.GPU {
		return nil
	}
	s, _ := h.now(ctx)
	holder, why := map[string]string{}, s.Why()
	if len(s.Devices) > 0 {
		err := h.update(ctx, func(all []claim) ([]claim, error) {
			for _, d := range s.Devices {
				if i := slices.IndexFunc(all, func(x claim) bool { return x.reaches(d) }); i >= 0 {
					holder[d.UUID] = all[i].Workload
				}
			}
			return all, nil
		})
		if err != nil {
			why = cmp.Or(why, err.Error())
		}
	}
	var out []*containerv1.Gpu
	for _, d := range s.Devices {
		reason := cmp.Or(d.Reason, why)
		out = append(out, &containerv1.Gpu{Id: h.id(d.UUID), Uuid: d.UUID, Vendor: h.Vendor.Name, Model: d.Model, MemoryBytes: d.Memory, Driver: s.Driver,
			Holder: holder[d.UUID], Healthy: reason == "", Reason: reason})
	}
	return out
}

// Labelled are the UUIDs in Label.
func Labelled(value string) []string {
	var out []string
	for id := range strings.SplitSeq(value, ",") {
		if _, uuid, ok := strings.Cut(id, "="); ok {
			out = append(out, uuid)
		}
	}
	return out
}
