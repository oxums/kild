package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/emulation"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Machines that run images of other processors (D391): what each can, and the
// button that turns it on. The agent of the machine does it (core/agent
// emulation.go); it is told a processor and nothing else. It answers with a
// code, and the words, the fix and the command for that code are from here.

var setEmulationTimeout = config.NewDuration("node.emulation.timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(10_000, 3_600_000), config.IsAdvanced(),
	config.Desc("Turning emulation on", "How long a machine may take to download the emulator (about 30 MB), register it and prove that it works."))

// Emulator is one processor whose images a machine does not run by itself.
type Emulator struct {
	Architecture string            `json:"architecture" enum:"amd64,arm64,riscv64"`
	State        string            `json:"state" enum:"off,installing,on,problem,blocked" doc:"problem: it did not work, and trying again may help. blocked: Kild cannot turn it on there until somebody runs the command."`
	By           string            `json:"by,omitempty" enum:"kild,system" doc:"Who registered the emulator: Kild, or somebody else on that machine, such as a package or Docker. Kild uses that one and never changes or removes it."`
	Handler      string            `json:"handler,omitempty" doc:"Its name in /proc/sys/fs/binfmt_misc."`
	Version      string            `json:"version,omitempty" doc:"QEMU's version, when it is known."`
	Detail       string            `json:"detail,omitempty" doc:"What is wrong, as the machine says it."`
	Fix          string            `json:"fix,omitempty" doc:"What to do about it."`
	Command      string            `json:"command,omitempty" doc:"The command to run on that machine."`
	Services     []EmulatedService `json:"services" nullable:"false" doc:"What runs emulated there now and would stop working without it."`

	wanted bool // it was turned on here, also when somebody else's emulator does it now
}

// EmulatedService is a service that runs emulated.
type EmulatedService struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
}

// MachineEmulation is what one machine runs.
type MachineEmulation struct {
	Node         string     `json:"node" doc:"server, or a node's id."`
	Name         string     `json:"name"`
	Architecture string     `json:"architecture,omitempty" doc:"Its own processor."`
	Emulators    []Emulator `json:"emulators" nullable:"false" doc:"Every other processor."`
	Stale        bool       `json:"stale,omitempty" doc:"The machine does not answer now, and this is its last answer."`
	Detail       string     `json:"detail,omitempty" doc:"Why the machine did not answer."`
}

// agentEmulation is the agent connection's part that emulates (*agent.Client).
type agentEmulation interface {
	Emulation(ctx context.Context) ([]*agentv1.Emulator, error)
	SetEmulation(ctx context.Context, architecture string, on bool) (*agentv1.Emulator, error)
}

type emulatorKey struct{ node, arch string }

// emulations is what the server remembers: what is being turned on, what failed last, and each node's last answer.
type emulations struct {
	s    *Server
	mu   sync.Mutex
	runs map[emulatorKey]bool
	last map[emulatorKey]Emulator // the failure, until the next try or until it works
	kept answers[[]*agentv1.Emulator]
}

// words are the detail, the fix and the command for what an agent reported.
// code is compared with a fixed list: an unknown one gets the machine's own words and no command.
func (e *emulations) words(facts hostFacts, arch, code, said string) Emulator {
	out := Emulator{Architecture: arch, State: "blocked", Detail: said}
	qemu := func() {
		facts, ok := facts()
		if !ok {
			return
		}
		if st := require.Explain(hostreq.Qemu, facts, require.Found{}); st.Recipe != "" && len(st.Recipes) > 0 {
			out.Command = st.Recipes[0].Command
		}
	}
	switch code {
	case emulation.Container:
		out.Detail = "This machine is a container (LXC, Docker or similar), and its kernel belongs to the machine around it."
		out.Fix = "Install QEMU on the machine around it, such as the Proxmox host. This is the command for Debian, Ubuntu and Proxmox. Then check again here."
		out.Command = "sudo apt-get update && { sudo apt-get install -y qemu-user-static || sudo apt-get install -y qemu-user-binfmt; }"
	case emulation.NotRoot:
		out.Detail = "The kild agent does not run as root there, and only root may register an emulator."
		out.Fix = "Install QEMU there with this command, then check again."
		qemu()
	case emulation.NotLinux:
		out.Detail, out.Fix = "Emulation needs Linux.", "Add a Linux machine in Settings, Nodes, and turn it on there."
	case emulation.NoKernel:
		out.Detail = "The kernel there has no binfmt_misc, which starts the emulator."
		out.Fix = "Load it with this command, then check again. If the module is missing, the kernel was built without it: install the kernel of your distribution."
		out.Command = "sudo modprobe binfmt_misc && sudo mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc"
	case emulation.ReadOnly:
		out.Detail = "The kernel's list of emulators (/proc/sys/fs/binfmt_misc) is read-only there."
		out.Fix, out.Command = "Make it writable with this command, then check again.", "sudo mount -o remount,rw /proc/sys/fs/binfmt_misc"
	case emulation.OldKernel:
		out.Detail, out.Fix = "The kernel there is older than 4.8, so containers would not find the emulator.", "Update the system there to a newer kernel and restart it, then check again."
	case emulation.Download:
		out.State = "problem"
		out.Fix = "Try again. If that machine does not reach GitHub, set node.emulation.mirror in its agent.yaml to a mirror or a folder."
	case emulation.Proof:
		out.State = "problem"
		out.Fix, out.Command = "The emulator is there, and a test program does not run with it. Look at the agent's log there, then try again.", nodeLog
	default:
		out.State = "problem"
		out.Fix, out.Command = "Look at the agent's log there, then try again.", nodeLog
	}
	return out
}

// hostFacts are what is known of a machine's system, for the command that fits it.
type hostFacts func() (require.HostFacts, bool)

// factsOf asks a machine once, and only when a command is needed.
func (s *Server) factsOf(ctx context.Context, node string) hostFacts {
	return sync.OnceValues(func() (require.HostFacts, bool) {
		if node == nodes.ServerID {
			return s.host.HostFacts(false), true
		}
		c, ok := s.agentOf(node).(agentRequirements)
		if !ok {
			return require.HostFacts{}, false
		}
		ctx, cancel := context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		res, err := c.CheckRequirements(ctx, []string{"c/container"}, false)
		if err != nil {
			return require.HostFacts{}, false
		}
		return agent.FactsFromProto(res.GetFacts()), true
	})
}

func archOfEmulator(x *agentv1.Emulator) string {
	return strings.ToLower(strings.TrimPrefix(x.GetArchitecture().String(), "ARCHITECTURE_"))
}

// said is an agent's answer in the words of this server.
func (e *emulations) said(facts hostFacts, x *agentv1.Emulator) Emulator {
	arch := archOfEmulator(x)
	out := Emulator{Architecture: arch, State: "off"}
	switch code := nodes.Clean(x.GetProblem(), 32); {
	case x.GetOn():
		out.State = "on"
	case code != "":
		out = e.words(facts, arch, code, nodes.Clean(x.GetDetail(), 600))
	}
	out.wanted = x.GetWanted()
	if x.GetHandler() != "" {
		out.Handler, out.By = nodes.Clean(x.GetHandler(), 64), "system"
	}
	if x.GetOurs() || x.GetWanted() && x.GetHandler() == "" { // also when it was turned on and cannot work now
		out.By = "kild"
	}
	if x.GetOn() && out.By == "" { // inside LXC: the handler of the machine around it
		out.By = "system"
	}
	out.Version = nodes.Clean(x.GetVersion(), 32)
	return out
}

// view is what to show: the answer, or that it is being turned on, or why that failed last.
func (e *emulations) view(facts hostFacts, node string, x *agentv1.Emulator, services []deploy.EmulatedWork) Emulator {
	out := e.said(facts, x)
	key := emulatorKey{node, out.Architecture}
	e.mu.Lock()
	switch last, failed := e.last[key]; {
	case e.runs[key]:
		out = Emulator{Architecture: out.Architecture, State: "installing"}
	case out.State == "on":
		delete(e.last, key)
	case failed && out.State == "off":
		last.By, last.wanted = out.By, out.wanted // as it is now
		out = last
	}
	e.mu.Unlock()
	return withServices(out, services)
}

func withServices(x Emulator, all []deploy.EmulatedWork) Emulator {
	x.Services = []EmulatedService{}
	for _, w := range all {
		if w.Architecture == x.Architecture {
			x.Services = append(x.Services, EmulatedService{w.ResourceID, cmp.Or(w.Name, w.ResourceID), w.ProjectID, w.EnvironmentID})
		}
	}
	return x
}

// withoutAgent is the server's own machine without an agent: its container
// backend says what it runs, and what is missing a person installs.
func (e *emulations) withoutAgent(ctx context.Context, services []deploy.EmulatedWork) MachineEmulation {
	out := MachineEmulation{Node: nodes.ServerID, Name: nodes.ServerID, Architecture: runtime.GOARCH, Emulators: []Emulator{}}
	can, facts := e.s.deploy.Emulates(ctx, config.Instance, nil, ""), e.s.factsOf(ctx, nodes.ServerID)
	for _, a := range emulation.Others() {
		x := Emulator{Architecture: a, State: "on", By: "system"}
		if !slices.Contains(can, a) {
			if x = e.words(facts, a, emulation.NotRoot, ""); x.Command != "" {
				x.Detail = "This Kild runs without the kild agent, which would turn it on."
			} else {
				x.Detail, x.Fix = "This Kild runs without the kild agent, which would turn it on, and it knows no command for this system.", "How to install QEMU: "+hostreq.Qemu.DocsURL
			}
		}
		out.Emulators = append(out.Emulators, withServices(x, services))
	}
	return out
}

// of are the machines with these ids ("server" too), asked at the same time.
func (e *emulations) of(ctx context.Context, ids []string) ([]MachineEmulation, error) {
	work, err := e.s.deploy.EmulatedOn(ctx)
	if err != nil {
		return nil, err
	}
	var others []string
	for _, id := range ids {
		if id != nodes.ServerID {
			others = append(others, id)
		}
	}
	var got map[string]answer[[]*agentv1.Emulator]
	var wg sync.WaitGroup
	wg.Go(func() {
		got = askNodes(ctx, e.s, &e.kept, others, func(ctx context.Context, id string) ([]*agentv1.Emulator, error) {
			return e.s.agentOf(id).(agentEmulation).Emulation(ctx)
		})
	})
	out := make([]MachineEmulation, len(ids))
	ask := func(id string) (list []*agentv1.Emulator, err error) {
		cctx, cancel := context.WithTimeout(ctx, deploy.SetAskTimeout.Get(e.s.cfg, config.Instance))
		defer cancel()
		return e.s.agentOf("").(agentEmulation).Emulation(cctx)
	}
	if i := slices.Index(ids, nodes.ServerID); i >= 0 {
		wg.Go(func() {
			if _, ok := e.s.agentOf("").(agentEmulation); !ok {
				out[i] = e.withoutAgent(ctx, work[nodes.ServerID])
				return
			}
			list, err := ask(nodes.ServerID)
			out[i] = e.machine(ctx, nodes.ServerID, nodes.ServerID, runtime.GOARCH, list, err, work[nodes.ServerID])
		})
	}
	wg.Wait()
	for i, id := range ids {
		if id == nodes.ServerID {
			continue
		}
		a := got[id]
		wg.Go(func() {
			out[i] = e.machine(ctx, id, e.s.nodes.Name(id), e.s.nodes.Arch(id), a.Value, a.Err, work[id])
			out[i].Stale = a.Stale && a.OK
		})
	}
	wg.Wait()
	return out, nil
}

func (e *emulations) machine(ctx context.Context, id, name, arch string, list []*agentv1.Emulator, err error, services []deploy.EmulatedWork) MachineEmulation {
	out := MachineEmulation{Node: id, Name: name, Architecture: arch, Emulators: []Emulator{}}
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		fix, command := "Update it, then turn emulation on.", "kild nodes update "+name
		if id == nodes.ServerID {
			fix, command = "Restart it, so that it runs this server's version.", initsys.Host().Restart("kild-agent")
		}
		for _, a := range emulation.Archs {
			if a != arch {
				out.Emulators = append(out.Emulators, withServices(Emulator{Architecture: a, State: "blocked", Detail: "The kild agent there is older and does not know emulation yet.", Fix: fix, Command: command}, services))
			}
		}
		return out
	}
	if err != nil {
		out.Detail = nodes.Clean(cmp.Or(problemDetail(err), connectMsg(err)), 600)
	}
	seen, facts := map[string]bool{arch: true}, e.s.factsOf(ctx, id)
	for _, x := range list {
		if a := archOfEmulator(x); slices.Contains(emulation.Archs, a) && !seen[a] { // a node can say anything, and as much as it likes
			seen[a] = true
			out.Emulators = append(out.Emulators, e.view(facts, id, x, services))
		}
	}
	return out
}

func problemDetail(err error) string {
	var p interface {
		Problem() (int, string, string, string)
	}
	if errors.As(err, &p) {
		_, _, _, detail := p.Problem()
		return detail
	}
	return ""
}

func (e *emulations) changed(node string) {
	e.s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicNodes, Kind: "node.changed", SubjectID: node, Time: time.Now().UTC()})
}

// set asks a machine to turn one processor on or off, and keeps what went wrong.
func (e *emulations) set(ctx context.Context, m MachineEmulation, arch string, on bool) (Emulator, error) {
	ctx, cancel := context.WithTimeout(ctx, setEmulationTimeout.Get(e.s.cfg, config.Instance))
	defer cancel()
	node := m.Node
	if node == nodes.ServerID {
		node = ""
	}
	x, err := e.s.agentOf(node).(agentEmulation).SetEmulation(ctx, arch, on)
	if err != nil {
		return Emulator{}, err
	}
	if x.GetArchitecture().String() != "ARCHITECTURE_"+strings.ToUpper(arch) { // a node's words are its own
		return Emulator{}, fmt.Errorf("%s answered for another processor than it was asked for", m.Name)
	}
	return withServices(e.said(e.s.factsOf(ctx, m.Node), x), nil), nil // not view: while this runs, that says installing
}

// turnOn starts it and returns: the download takes a while, and node.changed says when to look again.
func (e *emulations) turnOn(ctx context.Context, m MachineEmulation, arch string) {
	key := emulatorKey{m.Node, arch}
	e.mu.Lock()
	if e.runs[key] {
		e.mu.Unlock()
		return
	}
	e.runs[key] = true
	delete(e.last, key)
	e.mu.Unlock()
	ctx = context.WithoutCancel(ctx) // a closed page does not stop it
	go func() {
		x, err := e.set(ctx, m, arch, true)
		if err != nil {
			said := nodes.Clean(cmp.Or(problemDetail(err), connectMsg(err)), 600)
			if errors.Is(err, context.DeadlineExceeded) {
				said = "It was not done after " + setEmulationTimeout.Get(e.s.cfg, config.Instance).String() + " (node.emulation.timeout)."
			}
			x = Emulator{Architecture: arch, State: "problem", Detail: said, Fix: "See that " + m.Name + " is connected, then try again."}
		} else if x.State == "off" {
			x = e.words(e.s.factsOf(ctx, m.Node), arch, "", "The machine did not say why it is still off.")
		}
		e.mu.Lock()
		delete(e.runs, key)
		if x.State == "problem" {
			e.last[key] = x
		}
		e.mu.Unlock()
		e.changed(m.Node)
	}()
}

// recordFirst notes what an admin is about to do to a machine. Without that it is not done.
func (s *Server) recordFirst(ctx context.Context, e audit.Entry) error {
	if err := audit.RecordWith(ctx, s.cfg, s.st, e); err != nil {
		s.log.Error("audit", "action", e.Action, "err", err)
		return problem(http.StatusServiceUnavailable, "not_recorded", "Nothing was changed", "Kild notes this in the audit log first, and that failed. Look at Kild's own log for the reason, then try again.")
	}
	return nil
}

func (s *Server) registerEmulation() {
	e := &emulations{s: s, runs: map[emulatorKey]bool{}, last: map[emulatorKey]Emulator{}}
	tags := []string{"Nodes"}
	type listOut struct {
		Body struct {
			Machines []MachineEmulation `json:"machines" nullable:"false" doc:"The server's own machine first."`
		}
	}
	type machineOut struct{ Body MachineEmulation }
	type emulationList struct {
		Node string `query:"node" doc:"Only this machine: a node's id or name, or server."`
	}
	type emulationOn struct {
		ID           string `path:"id" doc:"A node's id or name, or server."`
		Architecture string `path:"architecture" enum:"amd64,arm64,riscv64"`
	}
	type emulationOff struct {
		ID           string `path:"id" doc:"A node's id or name, or server."`
		Architecture string `path:"architecture" enum:"amd64,arm64,riscv64"`
		Confirm      bool   `query:"confirm" doc:"Required while services run emulated there."`
	}
	one := func(ctx context.Context, ref string) (MachineEmulation, error) {
		id := nodes.ServerID
		if ref != id {
			n, err := s.nodes.Get(ctx, ref)
			if err != nil {
				return MachineEmulation{}, err
			}
			id = n.ID
		}
		list, err := e.of(ctx, []string{id})
		if err != nil {
			return MachineEmulation{}, err
		}
		return list[0], nil
	}
	// find is one processor of a machine that answers now.
	find := func(ctx context.Context, ref, arch string) (m MachineEmulation, x Emulator, err error) {
		if m, err = one(ctx, ref); err != nil {
			return m, x, err
		}
		if m.Architecture == arch {
			return m, x, problem(http.StatusUnprocessableEntity, "own_processor", "Nothing to emulate", archTitle(arch)+" is "+m.Name+"'s own processor, so it runs those images already.")
		}
		i := slices.IndexFunc(m.Emulators, func(x Emulator) bool { return x.Architecture == arch })
		if m.Detail != "" || i < 0 {
			return m, x, problem(http.StatusServiceUnavailable, "node_unreachable", "The machine does not answer",
				strings.TrimSuffix(cmp.Or(m.Detail, m.Name+" did not say what it can emulate"), ".")+". Emulation can be changed once it is back (Settings, Nodes).")
		}
		return m, m.Emulators[i], nil
	}
	record := func(ctx context.Context, action string, m MachineEmulation, arch string) error {
		return s.recordFirst(ctx, audit.Entry{Action: action, TargetKind: "node", TargetID: m.Node, TargetName: m.Name, Meta: map[string]any{"architecture": arch}})
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-emulation", Method: http.MethodGet, Path: "/v1/nodes/emulation", Tags: tags,
		Summary: "Which processors the machines can run (instance admins)",
		Description: "For every machine, the server's own first: its processor, and for each other one whether its images run there under emulation (QEMU), what is in the way, and what runs that way now. " +
			"Live: node.changed on the nodes topic says when to read it again. Each machine is asked, and tries its emulators with a tiny program, so this is also Check again after running a command there. A node that does not answer in time is shown with its last answer."},
		func(ctx context.Context, in *emulationList) (*listOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			if in.Node != "" {
				var m MachineEmulation
				m, err = one(ctx, in.Node)
				out.Body.Machines = []MachineEmulation{m}
			} else {
				out.Body.Machines, err = e.of(ctx, append([]string{nodes.ServerID}, s.nodeIDs()...))
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "turn-on-emulation", Method: http.MethodPost, Path: "/v1/nodes/{id}/emulation/{architecture}", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Let a machine run images of another processor",
		Description: "The machine's agent downloads a pinned QEMU, checks it, registers it with the kernel, and proves with a tiny program that it works. An emulator that is there already is used as it is. " +
			"Answers at once with the state installing; read it again after node.changed. It stays on after a restart of the machine. Programs run several times slower than on their own processor. In the audit log: node.emulation.on."},
		func(ctx context.Context, in *emulationOn) (*machineOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			m, x, err := find(ctx, in.ID, in.Architecture)
			if err != nil {
				return nil, s.fail(err)
			}
			switch x.State {
			case "blocked":
				return nil, s.fail(problem(http.StatusConflict, "emulation_blocked", "Kild cannot turn emulation on there", strings.TrimSpace(x.Detail+" "+x.Fix+" "+x.Command)))
			case "off", "problem":
				if err := record(ctx, "node.emulation.on", m, in.Architecture); err != nil {
					return nil, s.fail(err)
				}
				e.turnOn(ctx, m, in.Architecture)
				e.changed(m.Node)
				i := slices.IndexFunc(m.Emulators, func(y Emulator) bool { return y.Architecture == in.Architecture })
				m.Emulators[i] = Emulator{Architecture: in.Architecture, State: "installing", Services: x.Services}
			}
			return &machineOut{m}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "turn-off-emulation", Method: http.MethodDelete, Path: "/v1/nodes/{id}/emulation/{architecture}", Tags: tags,
		Summary:     "Turn emulation off on a machine",
		Description: "Removes Kild's own emulator there. Services that run emulated on the machine stop working, so it needs confirm=true while there are any. One that somebody else registered stays, and Kild only forgets that it was turned on here. In the audit log: node.emulation.off."},
		func(ctx context.Context, in *emulationOff) (*machineOut, error) {
			ctx, err := s.nodesAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			m, x, err := find(ctx, in.ID, in.Architecture)
			if err != nil {
				return nil, s.fail(err)
			}
			switch {
			case x.State == "installing":
				return nil, s.fail(problem(http.StatusConflict, "emulation_busy", "It is being turned on", "Emulation of "+archTitle(in.Architecture)+" is being turned on on "+m.Name+". Turn it off once that is done."))
			case x.By == "system" && !x.wanted:
				return nil, s.fail(problem(http.StatusConflict, "emulation_not_kilds", "Kild did not install this emulator",
					"Something else on "+m.Name+" registered it"+map[bool]string{true: " (" + x.Handler + ")"}[x.Handler != ""]+", such as a package or Docker, so Kild leaves it alone. Remove it there the way it was installed."))
			case len(x.Services) > 0 && x.By != "system" && !in.Confirm:
				var names []string
				for _, w := range x.Services {
					names = append(names, w.Name)
				}
				return nil, s.fail(problem(http.StatusPreconditionRequired, "confirmation_required", "Services need it",
					strings.Join(names, ", ")+" "+plural(len(names), "runs", "run")+" emulated on "+m.Name+" and "+plural(len(names), "stops", "stop")+" working without it. Repeat the request with ?confirm=true to turn it off all the same."))
			}
			e.mu.Lock()
			delete(e.last, emulatorKey{m.Node, in.Architecture})
			e.mu.Unlock()
			if x.By == "" { // it is off
				if m, err = one(ctx, m.Node); err != nil {
					return nil, s.fail(err)
				}
				return &machineOut{m}, nil
			}
			if err := record(ctx, "node.emulation.off", m, in.Architecture); err != nil {
				return nil, s.fail(err)
			}
			got, err := e.set(context.WithoutCancel(ctx), m, in.Architecture, false) // half of it is worse than all
			e.changed(m.Node)
			if err != nil {
				if now, y, ferr := find(ctx, m.Node, in.Architecture); ferr == nil && y.By != "kild" && !y.wanted {
					return &machineOut{now}, nil // only the answer was lost
				}
				return nil, s.fail(problem(http.StatusBadGateway, "emulation_failed", "The machine did not finish", nodes.Clean(cmp.Or(problemDetail(err), connectMsg(err)), 600)+". Look at its page (Settings, Nodes) before you try again."))
			}
			if got.By == "kild" {
				return nil, s.fail(problem(http.StatusBadGateway, "emulation_failed", "It is still on", strings.TrimSpace(got.Detail+" "+got.Fix)))
			}
			if m, err = one(ctx, m.Node); err != nil {
				return nil, s.fail(err)
			}
			return &machineOut{m}, nil
		})
}
