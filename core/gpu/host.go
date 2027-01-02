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

	specs "github.com/opencontainers/runtime-spec/specs-go"

	componentv1 "github.com/oxums/kild/gen/kild/component/v1"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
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
	return runnable(s)
}

// runnable are words with commands in them as the admin can run them here:
// small systems have no sudo, and whoever works on one is root.
func runnable(s string) string {
	if _, err := exec.LookPath("sudo"); err != nil {
		return strings.ReplaceAll(s, "sudo ", "")
	}
	return s
}

// Host is the GPUs of this machine as one backend sees and gives them.
type Host struct {
	Settings Settings
	Vendors  []Vendor
	// Dirs are the folders with device files, the last one first choice.
	Dirs []string
	// Backend is this instance's name among those of the machine.
	Backend string
	// Containers reads all of the backend's containers, by name.
	Containers func(ctx context.Context) (map[string]Container, error)
	// Cgroup is the path of the cgroup that a new container gets.
	Cgroup func(container string) string
	// Check adds what else the backend needs for NVIDIA's cards to the checklist, once the driver is known.
	Check func(ctx context.Context, s *State)
	// Refuse is why the backend cannot give such a device to anybody, "" when it can. nil: it can.
	Refuse func(d Device) string

	// For tests: who may change a file, where a node for a container comes from,
	// where the claims are, and the processes.
	Trust           func(name string) error
	Make            func(n Node) (from string, err error)
	ClaimsDir, Proc string

	mu    sync.Mutex
	last  *State
	busy  chan struct{}     // a look is under way
	since time.Time         // and began then
	known map[string]Device // every card that was ever listed, to name one that is gone; only a look uses it
}

// starts has the containers between Take and Release. It belongs to the process
// and not to a Host: "Test connection" looks with a Host of its own, and must
// not take a start that is under way for one that is over.
var starts sync.Map // of start

type start struct{ dir, backend, container string }

func (h *Host) start(container string) start { return start{h.claimsDir(), h.Backend, container} }

func (h *Host) starting(backend, container string) bool {
	_, ok := starts.Load(start{h.claimsDir(), backend, container})
	return ok
}

// State is what a look at the machine found.
type State struct {
	Steps   []*componentv1.TestStep // the checklist
	Driver  string                  // the version of NVIDIA's, for Check; "" without one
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
			step.Message, step.Fix, step.Command = p.What, runnable(p.Fix), runnable(p.Command)
		}
	}
	s.Steps = append(s.Steps, step)
	return err == nil
}

// Skip adds a line that has to wait for one before it.
func (s *State) Skip(id, name, msg string) {
	s.Steps = append(s.Steps, &componentv1.TestStep{Id: id, Name: name, State: "skipped", Ok: true, Message: msg})
}

// Why is the first thing on the checklist that is wrong, "" when it is all right.
func (s *State) Why() string {
	for _, x := range s.Steps {
		if x.State == "error" {
			return (&Problem{x.Message, x.Fix, x.Command}).Error()
		}
	}
	return ""
}

// none is why nobody can have any GPU of this machine, "" when there is one to give.
func (s *State) none() string {
	if slices.ContainsFunc(s.Devices, func(d Device) bool { return d.Reason == "" }) {
		return ""
	}
	return s.Why()
}

func (h *Host) trust(name string) error {
	if h.Trust != nil {
		return h.Trust(name)
	}
	return rootOnly(name)
}

func (h *Host) proc() string { return cmp.Or(h.Proc, "/proc") }

func (h *Host) claimsDir() string { return cmp.Or(h.ClaimsDir, claimsDir) }

// vendor is the maker of a device.
func (h *Host) vendor(d Device) Vendor {
	i := slices.IndexFunc(h.Vendors, func(v Vendor) bool { return v.Name == d.Vendor })
	if i < 0 { // a device came from one of them
		return Vendor{}
	}
	return h.Vendors[i]
}

// id is a device's name in the contract and for the runtimes.
func (h *Host) id(d Device) string { return h.vendor(d).Kind + "=" + d.UUID }

// Look waits for an answer that is not older than the settings allow.
func (h *Host) Look(ctx context.Context) *State {
	s, busy := h.now(ctx)
	if busy == nil {
		return s
	}
	h.mu.Lock()
	left := h.Settings.tooLong() - time.Since(h.since)
	h.mu.Unlock()
	select {
	case <-busy:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.last
	case <-ctx.Done():
	case <-time.After(left): // it hangs, and nobody waits for it again
		s, _ = h.now(ctx)
	}
	return s
}

// now is the last answer. If it is too old, a new look starts, and busy closes
// once that is done. Nothing but a start and a test waits for it: a driver that
// hangs must not hold up the services that have no GPU.
func (h *Host) now(ctx context.Context) (s *State, busy <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy == nil && (h.last == nil || time.Since(h.last.at) >= h.Settings.refresh()) {
		done := make(chan struct{})
		h.busy, h.since = done, time.Now()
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
	if s = h.last; s == nil || h.busy != nil && time.Since(h.since) > h.Settings.tooLong() { // it hangs, and what it found before is worth nothing
		s = &State{}
		s.Add("gpu-driver", "GPU driver", "", errNoAnswer)
	}
	if h.busy != nil {
		busy = h.busy
	}
	return s, busy
}

func (h *Host) fill(ctx context.Context, s *State) {
	if h.known == nil {
		h.known = map[string]Device{}
	}
	for _, v := range h.Vendors {
		lctx, cancel := context.WithTimeout(ctx, h.Settings.Timeout())
		l, err := v.List(lctx)
		cancel()
		for i := range l.Devices {
			l.Devices[i].Vendor = v.Name
		}
		m := &State{}
		if v.Own != nil {
			h.open(v, m, l.Devices)
		} else if !errors.Is(err, errNoCard) {
			h.described(ctx, v, m, l, err)
		}
		s.Steps, s.Devices, s.file = append(s.Steps, m.Steps...), append(s.Devices, m.Devices...), cmp.Or(s.file, m.file)
	}
	switch {
	case len(s.Steps) == 0:
		s.Add("gpu-driver", "GPU driver", "", &Problem{What: "this machine has no GPU of NVIDIA, AMD or Intel that Linux can see",
			Fix: "Check that the card is plugged in and has its own power cable. In a virtual machine, its host has to hand the card over", Command: "lspci -nn | grep -iE 'vga|3d|display|accelerator'"})
		return
	case slices.ContainsFunc(s.Devices, func(d Device) bool { return d.Reason == "" && !d.ByName() }): // graphics of the processor make up for no card
		for _, x := range s.Steps {
			if x.State == "error" { // of one card or one maker, and another one works
				x.State, x.Ok = "warn", true
			}
		}
	case s.Why() == "" && !slices.ContainsFunc(s.Devices, func(d Device) bool { return d.Reason == "" }): // every card is kept
		s.Add("gpu-kept", "GPUs for services", "", errors.New("no GPU of this machine can be given to a service: "+s.Devices[0].Reason))
	}
	if err := h.update(ctx, func(all []claim) ([]claim, error) { return all, nil }); err != nil {
		s.Add("gpu-claims", "GPUs in use", "", err)
		for i := range s.Devices {
			s.Devices[i].Reason = cmp.Or(s.Devices[i].Reason, err.Error())
		}
	}
}

// TakenOut is why nobody gets a card that an admin named in gpuExclude.
const TakenOut = "an admin took it out of use, in the settings of this backend (gpuExclude)"

// kept is why nobody gets a card, however well it runs: an admin wants that, or
// this backend cannot give one like it. "" when somebody may get it.
func (h *Host) kept(d Device) string {
	for _, x := range h.Settings.GPUExclude {
		if x = strings.TrimPrefix(x, h.vendor(d).Kind+"="); x == d.UUID || address(x) == d.bus || x != "" && x == d.card {
			return TakenOut
		}
	}
	if h.Refuse != nil {
		return h.Refuse(d)
	}
	return ""
}

// open looks at the cards of a maker whose driver is part of Linux. Each has a
// line of its own, since each may need something else.
func (h *Host) open(v Vendor, s *State, devices []Device) {
	for _, id := range slices.Sorted(maps.Keys(h.known)) { // what Linux does not list any more
		d := h.known[id]
		if d.Vendor == v.Name && !slices.ContainsFunc(devices, func(x Device) bool { return x.UUID == id || x.bus == d.bus }) { // a card that lost its driver goes by its place
			d.Nodes = nil // it may be another card's by now
			d.problem = &Problem{What: "Linux does not see it any more: it was taken out, or it stopped answering, mostly from heat or too little power", Fix: "If it is still built in, look at the kernel's log and restart the machine", Command: kernelLog}
			devices = append(devices, d)
		}
	}
	for _, d := range devices {
		h.known[d.UUID] = d
		id, name := "gpu-"+d.UUID, fmt.Sprintf("%s %s [%s]", v.Title, d, d.UUID)
		if d.Reason = h.kept(d); d.Reason != "" {
			s.Skip(id, name, d.Reason)
		} else {
			says := "It is " + strings.Join(d.Nodes, " ") + ", run by the driver " + d.Driver
			if d.ByName() {
				says += ". It is part of the processor, so only a service that asks for it by its name gets it"
			}
			if strings.HasPrefix(d.Model, noName) {
				says += ". The packages libdrm-common and pci.ids know what it is called (libdrm and hwdata on other systems than Debian and Ubuntu), if they are new enough"
			}
			if !s.Add(id, name, says, d.problem) {
				d.Reason = d.problem.Error()
			} else if d.warning != nil {
				x := s.Steps[len(s.Steps)-1]
				x.State, x.Message, x.Fix, x.Command = "warn", says+". "+d.warning.What, runnable(d.warning.Fix), runnable(d.warning.Command)
			}
		}
		s.Devices = append(s.Devices, d)
	}
}

// described looks at the cards of a maker whose toolkit describes them in
// device files.
func (h *Host) described(ctx context.Context, v Vendor, s *State, l Listing, err error) {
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
	exe, err := exec.LookPath(v.Hooks[len(v.Hooks)-1])
	if err != nil {
		err = upgrade("NVIDIA's container toolkit is not installed. It describes the cards to containers")
	} else if err = h.trust(exe); err == nil {
		version, err = h.toolkit(ctx, exe)
	}
	toolkit := s.Add("gpu-toolkit", "Container toolkit", "Version "+version, err)
	if h.Check != nil {
		h.Check(ctx, s)
	}
	why := s.Why() // it keeps all of them away from everybody
	if !driver || !toolkit {
		s.Skip("gpu-file", "Device file", "Comes with the driver and the toolkit")
	} else if files, err := h.files(v); err != nil {
		s.Add("gpu-file", "Device file", "", err)
		why = err.Error()
	} else {
		s.file = files[0].path
		h.compare(ctx, v, s, &l, files)
	}
	for _, d := range l.Devices {
		d.Driver, d.Reason = l.Driver, cmp.Or(h.kept(d), why, d.Reason)
		s.Devices = append(s.Devices, d)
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

// compare holds the cards the driver lists against those the device files
// describe, and says about each what keeps it from being given away.
func (h *Host) compare(ctx context.Context, v Vendor, s *State, l *Listing, files []*file) {
	var first error
	seen, checked := map[string]bool{}, map[string]error{}
	for i := range l.Devices {
		d := &l.Devices[i]
		h.known[d.UUID], seen[d.UUID] = *d, true
		if h.kept(*d) != "" {
			continue
		}
		var err error
		if d.Reason != "" {
			err = errors.New(d.Reason)
		} else {
			_, err = h.fromFiles(ctx, v, files, []Device{*d}, checked)
		}
		if err != nil {
			d.Reason, first = err.Error(), cmp.Or(first, err)
		}
	}
	for _, f := range files { // what the driver does not list any more
		for _, x := range f.Devices {
			if seen[x.Name] || !strings.HasPrefix(x.Name, "GPU-") && !strings.HasPrefix(x.Name, "MIG-") { // "all", or the number of a card
				continue
			}
			d := h.known[x.Name]
			d.Vendor, d.UUID, d.Nodes, seen[x.Name] = v.Name, x.Name, nil, true // its nodes may be another card's by now
			if h.kept(d) != "" {
				continue
			}
			what := fmt.Sprintf("the driver does not list %s any more. Either it was removed or split, or it stopped answering (\"fallen off the bus\", Xid 79), mostly from heat or too little power", d)
			if l.Trouble != "" {
				what += ". nvidia-smi says: " + l.Trouble
			}
			err := &Problem{What: what, Fix: "If it is still built in, restart the machine and look at the kernel's log. If it was removed or split, write the device file again", Command: renew(f.path)}
			d.Reason, first = err.Error(), cmp.Or(first, error(err))
			l.Devices = append(l.Devices, d)
		}
	}
	s.Add("gpu-file", "Device file", s.file+" is up to date", first)
}

// edits are what the chosen devices, all of one maker, bring to a container now.
func (h *Host) edits(ctx context.Context, devices []Device) (*Edits, error) {
	v := h.vendor(devices[0])
	if v.Own == nil {
		files, err := h.files(v) // read again: the driver may have been updated since the look
		if err != nil {
			return nil, err
		}
		return h.fromFiles(ctx, v, files, devices, map[string]error{})
	}
	e := &Edits{}
	for _, d := range devices {
		nodes, err := v.Own(d)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if slices.ContainsFunc(e.Mounts, func(m specs.Mount) bool { return m.Destination == n.Path }) {
				continue // one that cards share
			}
			from, err := h.make(n)
			if err != nil {
				return nil, fmt.Errorf("the device %s cannot be given to the container, because Kild could not make a node of its own for it: %w. Kild's agent has to run as root on the machine itself, not in a container there", n.Path, err)
			}
			e.Mounts = append(e.Mounts, specs.Mount{Destination: n.Path, Type: "bind", Source: from, Options: []string{"bind", "rprivate"}})
			e.Rules = append(e.Rules, rule(n.Major, n.Minor))
		}
	}
	return e, nil
}

func (h *Host) make(n Node) (string, error) {
	if h.Make != nil {
		return h.Make(n)
	}
	return makeNode(n)
}

// rule lets a container open a device. Making new nodes is left out.
func rule(major, minor int64) specs.LinuxDeviceCgroup {
	return specs.LinuxDeviceCgroup{Allow: true, Type: "c", Major: &major, Minor: &minor, Access: "rw"}
}

// update runs change on the claims of the whole machine, which know this
// backend's containers by then.
func (h *Host) update(ctx context.Context, change func([]claim) ([]claim, error)) error {
	c := &claims{dir: h.claimsDir(), proc: h.proc(), trust: h.trust, grace: h.Settings.Timeout()}
	return c.update(ctx, h.Settings.Timeout(), func(all []claim) ([]claim, error) {
		cctx, cancel := context.WithTimeout(ctx, h.Settings.Timeout()) // every backend of the machine waits for this one meanwhile
		own, err := h.Containers(cctx)
		cancel()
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
	if !h.Settings.GPU { // a start that was asked for before the switch was turned off
		return nil, errors.New(Off)
	}
	s := h.Look(ctx)
	if why := s.none(); why != "" {
		return nil, fmt.Errorf("this machine cannot give a GPU to a service: %s", why)
	}
	g := &Given{}
	var err error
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
		if g.Devices, err = Choose(s.Devices, held, r); err != nil {
			return nil, err
		}
		x := claim{Backend: h.Backend, Container: container, Cgroup: h.Cgroup(container), Workload: workload, Starting: true, PID: os.Getpid(), Since: time.Now().UnixMilli()}
		x.Began = began(h.proc(), x.PID)
		for _, d := range g.Devices {
			x.GPUs, x.Nodes, g.IDs = append(x.GPUs, d.UUID), append(x.Nodes, d.Nodes...), append(g.IDs, h.id(d))
		}
		if g.Edits, err = h.edits(ctx, g.Devices); err != nil {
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
		i := slices.IndexFunc(all, func(x claim) bool { return x.Backend == h.Backend && x.Container == container && x.Starting })
		if i < 0 {
			return nil, fmt.Errorf("the list of GPUs in use (%s) was removed while this container was on its way, so its GPU may be another one's by now. Deploy again", h.claimsDir())
		}
		all[i].Since = time.Now().UnixMilli()
		return all, nil
	})
}

// Seen reports whether a started process is where the claims look for it. If it
// were not, its card would count as free while it runs.
func (h *Host) Seen(pid int, container string) error {
	if want := h.Cgroup(container); !inside(h.proc(), pid, want) {
		return fmt.Errorf("the container's process %d is not in the cgroup %s but in %q, so Kild could not tell when its GPU is free again. "+
			"The runtime has to put each container into the cgroup that Kild names, on the machine that Kild's agent runs on", pid, want, line(h.proc(), fmt.Sprint(pid), "cgroup"))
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
	if why := s.none(); why != "" {
		return &containerv1.GpuSupport{Reason: why}
	}
	sup := &containerv1.GpuSupport{Ready: true}
	for _, d := range s.Devices {
		if d.Reason == "" && !slices.Contains(sup.Vendors, d.Vendor) {
			sup.Vendors = append(sup.Vendors, d.Vendor)
		}
	}
	return sup
}

// List is the machine's GPUs, each with the workload that has it.
func (h *Host) List(ctx context.Context) []*containerv1.Gpu {
	if !h.Settings.GPU {
		return nil
	}
	s, _ := h.now(ctx)
	holder, why := map[string]string{}, ""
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
			why = err.Error()
		}
	}
	var out []*containerv1.Gpu
	for _, d := range s.Devices {
		reason := cmp.Or(d.Reason, why)
		out = append(out, &containerv1.Gpu{Id: h.id(d), Uuid: d.UUID, Vendor: d.Vendor, Model: d.Model, MemoryBytes: d.Memory, Driver: d.Driver,
			Holder: holder[d.UUID], Healthy: reason == "", Reason: reason, ByName: d.ByName()})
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
