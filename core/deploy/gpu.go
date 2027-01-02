package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// GPUs for services (D381, docs/36-p4b-build.md `gpu`).
//
// A card goes to one service. The container backend of its machine picks it when
// the container starts, and keeps the list of who has which (core/gpu): nothing
// here ever hands one out. Here is decided on which machine there is one, and it
// is promised: a replica with a GPU has a row in the placement book from the
// decision until it has ended, also while the server is the only machine. So two
// deployments never count on the last card, whatever stops in between, and a
// replica that is started again finds its card free.
//
// Sources: Nomad's device block and its preemption-free scheduling
// (https://developer.hashicorp.com/nomad/docs/job-specification/device), and
// Kubernetes, where a rolling update of a Deployment that needs the last GPU
// waits for ever unless its strategy is Recreate
// (https://kubernetes.io/docs/tasks/manage-gpus/scheduling-gpus/).

const gpuGroup = "GPUs"

var (
	// SetGPUAllowed is only an admin's to change, for a project too (core/api settingTarget).
	SetGPUAllowed = config.NewBool("gpu.allowed", false, config.GroupOf(gpuGroup), config.In(config.ScopeProject), config.IsDangerous(),
		config.Desc("Allow GPUs", "Services may ask for a GPU. The GPU's driver runs in the machine's own kernel, and that is what keeps services apart: a mistake in the driver can give a service with a GPU the whole machine. "+
			"Allow it for projects whose code you trust. The container backend has a switch of its own, which has to be on too."))
	SetGPUVendor = config.NewEnum("gpu.vendor.default", "", []string{"", "nvidia", "amd", "intel"}, config.GroupOf(gpuGroup), config.In(config.ScopeProject),
		config.Desc("Usual maker", "Whose GPU a service gets that names neither a maker nor a model. Empty: any, and on a machine with cards of two makers the service has to say which, since a program is made for one of them."))
	SetGPUKeep = config.NewBool("gpu.sleep.keep", false, config.GroupOf(gpuGroup), config.In(config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Keep the GPU while asleep", "A sleeping service keeps its GPU, so it can always wake up. Off: it gives the GPU back, and has to wait when another service took it meanwhile."))
	SetGPUTTL = config.NewDuration("gpu.inventory.ttl", 30*time.Second, config.GroupOf(gpuGroup), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Remember the GPUs of a machine for", "How old the list of GPUs on a page may be. A deployment always asks the machines anew."))
)

type gpuState struct {
	placing sync.Mutex // from looking at the cards until they are promised: one deployment at a time

	mu  sync.Mutex
	inv map[string]*Inventory // by container backend
}

// GPUOf is what each replica of a service asks for in its settings.
func GPUOf(r *domain.Resource) gpu.Request {
	if r == nil || r.Kind != domain.KindService {
		return gpu.Request{}
	}
	q := specOf(r).Config.GPU
	if q.Count <= 0 {
		return gpu.Request{}
	}
	q.Model = strings.TrimSpace(q.Model)
	return q
}

// gpuOf is GPUOf for what runs of snap. A pre-deploy command gets none: the version
// that still serves may have the only one.
func (e *Engine) gpuOf(snap *Snapshot) gpu.Request {
	if snap.noGPU {
		return gpu.Request{}
	}
	q := GPUOf(snap.Resource)
	if q.Count > 0 && q.Vendor == "" && q.Model == "" {
		q.Vendor = SetGPUVendor.Get(e.cfg, e.chain(snap.ProjectID, ""))
	}
	return q
}

// GPUsOff is why a project may not use GPUs, "" when it may.
func GPUsOff(cfg *config.Resolver, projectID string) string {
	if SetGPUAllowed.Get(cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}) {
		return ""
	}
	return "This project may not use GPUs. An admin can allow it for all projects in Settings, GPUs, or for this one alone: kild config set gpu.allowed true --scope project --id " + projectID
}

// startsWithout is why a service must not start anew with the GPU it asks for.
func (e *Engine) startsWithout(snap *Snapshot) string {
	if e.gpuOf(snap).Count == 0 {
		return ""
	}
	return GPUsOff(e.cfg, snap.ProjectID)
}

// places reports whether what runs of d is given a machine and a row. While the
// server is the only machine that is only what has a GPU, for the promise, and
// services with chosen nodes, whose numbers outlive that.
func (e *Engine) places(d *domain.Deployment, snap *Snapshot) bool {
	return e.fleet != nil && !snap.Foreign && // a cluster places its own (foreign.go)
		(e.fleet.Several() || e.rooted(snap) || e.gpuOf(snap).Count > 0 || len(e.fleet.Book.Of(d.ID)) > 0)
}

// lockCards is taken before the cards are looked at, until the decision is in the book.
func (e *Engine) lockCards(snap *Snapshot) (unlock func()) {
	if e.gpuOf(snap).Count == 0 {
		return func() {}
	}
	e.gpus.placing.Lock()
	return sync.OnceFunc(e.gpus.placing.Unlock)
}

// ---- what machines have ----

// Inventory is what a container backend says about the GPUs of its machine.
type Inventory struct {
	GPUs  []*containerv1.Gpu
	Never bool   // it gives nobody a GPU, whatever is set
	Why   string // why it gives none now, a sentence without its full stop
	Mute  bool   // it did not answer: Why says so, and nothing is known
	At    time.Time
}

// Inventory asks a container backend for its machine's GPUs. old: an answer that is a moment old will do.
func (e *Engine) Inventory(ctx context.Context, id string, old bool) *Inventory {
	e.gpus.mu.Lock()
	last := e.gpus.inv[id]
	e.gpus.mu.Unlock()
	if old && last != nil && time.Since(last.At) < SetGPUTTL.Get(e.cfg, config.Instance) {
		return last
	}
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	v, err := e.askGPUs(ctx, id)
	if err != nil {
		return &Inventory{Mute: true, Why: "Its container backend did not say which GPUs it has: " + sentence(why(err)), At: time.Now()}
	}
	e.gpus.mu.Lock()
	defer e.gpus.mu.Unlock()
	if e.gpus.inv == nil {
		e.gpus.inv = map[string]*Inventory{}
	}
	e.gpus.inv[id] = v
	return v
}

// askGPUs asks the backend itself. One that is still looking at its cards, as after
// every start of its machine's agent, counts as silent: who needs one asks again, and
// with a driver that hangs, waiting here would hold up everybody else.
func (e *Engine) askGPUs(ctx context.Context, id string) (*Inventory, error) {
	v := &Inventory{At: time.Now()}
	c, err := e.comps.Container(id)
	if err != nil {
		return nil, err
	}
	caps, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, err
	}
	s := caps.Msg.GetCapabilities().GetGpuSupport()
	if gpu.Pending(s.GetReason()) {
		return nil, errors.New(s.GetReason())
	}
	switch {
	case s == nil:
		v.Never, v.Why = true, "Its container backend gives no service a GPU. c/container and c/gvisor do: choose one of them for the service"
		return v, nil
	case !s.GetReady():
		v.Why = sentence(firstOf(s.GetReason(), "Its container backend is not ready to give a GPU to a service. Test connection in its settings says why"))
	}
	f, err := c.Fingerprint(ctx, connect.NewRequest(&containerv1.FingerprintRequest{}))
	if err != nil {
		return nil, err
	}
	v.GPUs = f.Msg.GetGpus()
	return v, nil
}

func deviceOf(g *containerv1.Gpu) gpu.Device {
	d := gpu.Device{UUID: firstOf(g.GetUuid(), g.GetId()), Vendor: g.GetVendor(), Model: g.GetModel(), Memory: g.GetMemoryBytes(), Driver: g.GetDriver(), Reason: g.GetReason()}
	d.Builtin = g.GetByName() && !d.Part()
	if !g.GetHealthy() && d.Reason == "" {
		d.Reason = "it cannot be used, and its backend does not say why"
	}
	return d
}

// Card is a GPU of a machine and who has it.
type Card struct {
	gpu.Device
	ID       string
	Workload string             // who has it, or is promised it; "": nobody
	By       *domain.Deployment // whose that is; nil: unknown, or no service's
	Promised bool               // the workload has not started yet, or waits for its next start
}

// Cards says who has the GPUs of machines, by machine. Promises count: each goes to
// a card that is free, the older one first. self's own count whatever state it is in.
func (e *Engine) Cards(ctx context.Context, machines map[string][]*containerv1.Gpu, self string) (map[string][]Card, error) {
	rows := slices.DeleteFunc(e.fleet.Book.All(), func(r store.Placement) bool {
		return len(machines[r.Node]) == 0 || placement.ReadDetail(r).GPU.Count == 0
	})
	slices.SortStableFunc(rows, func(a, b store.Placement) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
	deployment := func(wid string) string { id, _, _ := strings.Cut(wid, "-"); return id }
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, r := range rows {
		add(r.DeploymentID)
	}
	for _, list := range machines {
		for _, g := range list {
			add(deployment(g.GetHolder()))
		}
	}
	by := map[string]*domain.Deployment{}
	if len(ids) > 0 {
		for page := (store.Page{Limit: 500}); ; {
			list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{IDs: ids}, page)
			if err != nil {
				return nil, err
			}
			for _, d := range list.Items {
				by[d.ID] = d
			}
			if list.Next == "" {
				break
			}
			page.After = list.Next
		}
	}
	out, has := map[string][]Card{}, map[string]bool{}
	for node, list := range machines {
		for _, g := range list {
			out[node] = append(out[node], Card{Device: deviceOf(g), ID: g.GetId(), Workload: g.GetHolder(), By: by[deployment(g.GetHolder())]})
			has[g.GetHolder()] = true
		}
	}
	for _, r := range rows {
		if has[r.Workload] || r.DeploymentID != self && !e.reserves(by[r.DeploymentID]) {
			continue
		}
		pledge(out[r.Node], r, by[r.DeploymentID], func(c Card) bool { return c.Workload != "" })
	}
	return out, nil
}

// pledge notes on the cards of a machine what a row was promised. false: it does not have that any more.
func pledge(cards []Card, r store.Placement, d *domain.Deployment, taken func(Card) bool) bool {
	devices, held := make([]gpu.Device, len(cards)), map[string]bool{}
	for i, c := range cards {
		devices[i], held[c.UUID] = c.Device, taken(c)
	}
	got, err := gpu.Choose(devices, held, placement.ReadDetail(r).GPU)
	for i := range cards {
		if slices.ContainsFunc(got, func(g gpu.Device) bool { return g.UUID == cards[i].UUID }) {
			cards[i].Workload, cards[i].By, cards[i].Promised = r.Workload, d, true
		}
	}
	return err == nil
}

// reserves reports whether the rows of a deployment keep cards for it. One that
// ended or rests may have some left, when Kild stopped before it forgot them.
func (e *Engine) reserves(d *domain.Deployment) bool {
	switch {
	case d == nil || d.State.Terminal():
		return false
	case d.State != domain.DeploySleeping && d.State != domain.DeployPaused, e.Waking(d.ID):
		return true
	}
	e.mu.Lock()
	_, stepping := e.running[d.ID]
	e.mu.Unlock()
	snap := ReadSnapshot(d)
	return stepping || e.keepsCards(d, &snap)
}

// keepsCards reports whether a deployment that sleeps keeps its places for their GPUs.
func (e *Engine) keepsCards(d *domain.Deployment, snap *Snapshot) bool {
	return d.State == domain.DeploySleeping && e.gpuOf(snap).Count > 0 && SetGPUKeep.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) &&
		GPUsOff(e.cfg, snap.ProjectID) == "" // without the right it cannot wake up with them
}

// ---- where a service gets one ----

// seen is what a service finds of the cards its own replicas were promised before.
type seen struct {
	first bool              // some are the replaced version's until that one is stopped
	gone  map[string]string // replicas whose machine cannot give them theirs any more, and why
	mute  string            // a machine did not say what it has, so the others here are not all
}

// seeCards fills in the GPUs of nodes as d sees them.
func (e *Engine) seeCards(ctx context.Context, d *domain.Deployment, snap *Snapshot, nodes []*placement.Node, old bool) (seen, error) {
	s := seen{gone: map[string]string{}}
	found := make([]*Inventory, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Go(func() {
			found[i] = e.Inventory(ctx, instanceOn(nodeID(n.ID), snap.Bindings[KindContainer]), old)
		})
	}
	wg.Wait()
	machines := map[string][]*containerv1.Gpu{}
	for i, n := range nodes {
		if n.NoGPU = found[i].Why; n.NoGPU == "" {
			machines[n.ID] = found[i].GPUs
		} else if found[i].Mute {
			s.mute = n.NoGPU
		}
	}
	cards, err := e.Cards(ctx, machines, d.ID)
	if err != nil {
		return s, err
	}
	whose := func(c Card) (placement.Whose, string) {
		switch o := c.By; {
		case c.Workload == "":
			return placement.Nobodys, ""
		case strings.HasPrefix(c.Workload, gpu.TrialPrefix):
			return placement.Anothers, "the test of a backend's settings"
		case o == nil:
			return placement.Anothers, ""
		case o.ID == d.ID:
			return placement.ThisOnes, "its other replicas"
		case o.ResourceID == d.ResourceID && o.EnvironmentID == d.EnvironmentID && o.State.Terminal():
			return placement.Anothers, "an older version of it that does not end"
		case o.ResourceID == d.ResourceID && o.EnvironmentID == d.EnvironmentID && d.ID != "" && o.ID > d.ID: // d is an old one that wakes up
			return placement.Anothers, "its newer version"
		case o.ResourceID == d.ResourceID && o.EnvironmentID == d.EnvironmentID:
			return placement.TheReplaced, "its running version"
		default:
			their := ReadSnapshot(o)
			switch {
			case their.ProjectID != snap.ProjectID: // not for everybody who sees this
				return placement.Anothers, ""
			case o.EnvironmentID != d.EnvironmentID:
				return placement.Anothers, resName(&their) + " in another environment"
			}
			return placement.Anothers, resName(&their)
		}
	}
	yields := placement.Nobodys
	if e.rolls(d, snap) {
		yields = placement.TheReplaced
	}
	for i, n := range nodes {
		mine := cards[n.ID]
		for _, r := range e.fleet.Book.Of(d.ID) {
			q := placement.ReadDetail(r).GPU
			if r.Node != n.ID || q.Count == 0 || found[i].Mute || slices.ContainsFunc(mine, func(c Card) bool { return c.Workload == r.Workload }) {
				continue
			}
			if yields != placement.Nobodys && pledge(mine, r, d, func(c Card) bool { w, _ := whose(c); return w != placement.Nobodys && w < yields }) {
				s.first = true
				continue
			}
			s.gone[r.Workload] = firstOf(n.NoGPU, "the GPU it had cannot be given to it any more")
			for _, c := range mine {
				if c.Workload == "" && c.Reason != "" && q.Fits(c.Device) {
					s.gone[r.Workload] = c.String() + ": " + c.Reason
				}
			}
		}
		for _, c := range mine {
			w, by := whose(c)
			n.GPUs = append(n.GPUs, placement.Card{Device: c.Device, Whose: w, By: by})
		}
	}
	return s, nil
}

// compareGPUs adds the GPUs to what a service and the machines are compared by.
func (e *Engine) compareGPUs(ctx context.Context, d *domain.Deployment, snap *Snapshot, req *placeRequest, nodes []placement.Node, pin string) (err error) {
	if req.GPU = e.gpuOf(snap); req.GPU.Count == 0 {
		return nil
	}
	var ask []*placement.Node
	for i := range nodes {
		if n := &nodes[i]; !n.Gone && n.Lacks == "" && (n.Out == "" || n.ID == pin) {
			ask = append(ask, n)
		}
	}
	req.seen, err = e.seeCards(ctx, d, snap, ask, false)
	return err
}

// stillRun takes the replicas that run out of gone.
func (e *Engine) stillRun(ctx context.Context, d *domain.Deployment, snap *Snapshot, gone map[string]string) error {
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
	if err != nil {
		return err
	}
	for _, w := range res.Msg.Workloads {
		if !stopped(w) {
			delete(gone, w.WorkloadId)
		}
	}
	return nil
}

// startsInPart reports whether d may start with only some of its replicas, while the
// others wait for GPUs. Not beside a version that serves with all of its own: once d
// has the traffic, the rest would have to do for everybody.
func (e *Engine) startsInPart(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if e.rolls(d, snap) {
		return true, nil
	}
	serves, err := e.stableFor(ctx, d)
	return serves == nil, err
}

// cardOn is what to ask a machine for, so that d gets a GPU there which is free now. no: there is none for it.
func (e *Engine) cardOn(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string) (q gpu.Request, no string, err error) {
	if q = e.gpuOf(snap); q.Count == 0 {
		return q, "", nil
	}
	n := placement.Node{ID: node}
	s, err := e.seeCards(ctx, d, snap, []*placement.Node{&n}, false)
	switch {
	case err != nil:
		return q, "", err
	case s.mute != "":
		return q, "", connect.NewError(connect.CodeUnavailable, errors.New(s.mute))
	case n.NoGPU != "":
		return q, n.NoGPU, nil
	}
	if q, err = placement.Exact(n.GPUs, q); err != nil {
		return q, sentence(err.Error()), nil
	}
	return q, "", nil
}

// askCard writes into what starts which GPU it gets: the one it was promised, and
// not just any that fits, since that may be promised to another service.
func (e *Engine) askCard(snap *Snapshot, spec *containerv1.WorkloadSpec) {
	q := e.gpuOf(snap)
	if q.Count == 0 {
		return
	}
	if r, ok := e.placeOf(spec.WorkloadId); ok {
		if has := placement.ReadDetail(r).GPU; has.Count > 0 {
			q = has
		}
	}
	spec.Resources.Gpus, spec.Resources.GpuRequest = uint32(q.Count), &containerv1.GpuRequest{Vendor: q.Vendor, Model: q.Model} //nolint:gosec // positive, and the API has a limit
}

// rolls reports whether d takes over as soon as it is healthy (goLive), instead of serving beside the version it replaces.
func (e *Engine) rolls(d *domain.Deployment, snap *Snapshot) bool {
	return len(snap.Volumes) > 0 || e.takesOver(d, snap)
}

// decide is placement.Decide. A version that takes over at once may count on the
// cards of the one it replaces when more of its replicas find a place that way:
// that one is stopped first then, as for a volume.
func (e *Engine) decide(d *domain.Deployment, snap *Snapshot, req placement.Request, nodes []placement.Node) []placement.Choice {
	got := placement.Decide(req, nodes)
	if req.GPU.Count == 0 {
		return got
	}
	placed := func(list []placement.Choice) (n int) {
		for _, c := range list {
			if c.Node != "" {
				n++
			}
		}
		return n
	}
	req.Yield = placement.TheReplaced
	after := placement.Decide(req, nodes)
	switch {
	case placed(after) <= placed(got):
		return got
	case e.rolls(d, snap):
		return after
	}
	for i := range got {
		if got[i].Node == "" {
			got[i].Why.Reason += " It is released next to the version that serves, so both need a GPU. Free one, or set its release strategy to rolling: then the old version is stopped first."
		}
	}
	return got
}

// cardsFromOld reports whether d only gets its GPUs once the version it replaces is
// stopped. Asked again after a restart of Kild it says the same, as long as that is so.
func (e *Engine) cardsFromOld(ctx context.Context, d *domain.Deployment, snap *Snapshot) (bool, error) {
	if e.fleet == nil || e.gpuOf(snap).Count == 0 {
		return false, nil
	}
	var on []*placement.Node
	for _, id := range e.nodesOf(d.ID) {
		on = append(on, &placement.Node{ID: id})
	}
	if len(on) == 0 {
		return false, nil
	}
	s, err := e.seeCards(ctx, d, snap, on, false)
	if err == nil && s.mute != "" { // who has its cards is not known, so this is tried again
		err = connect.NewError(connect.CodeUnavailable, errors.New(s.mute))
	}
	return s.first, err
}

// SpareGPU is what something that is no service (a dev box) has to ask a machine for
// to get a GPU, or why it cannot have one now. What services were promised is not
// free for it. holder: what that has already counts as free.
// shortcut: nothing is promised to who asks, so a service can be quicker, and then
// one of both fails with the reason. Give it a row in the book when that happens often.
func (e *Engine) SpareGPU(ctx context.Context, node, backend string, q gpu.Request, holder string) (gpu.Request, error) {
	inv := e.Inventory(ctx, backend, false)
	switch {
	case inv.Never:
		return q, fmt.Errorf("%s gives no GPUs. c/gvisor and c/container do (sandbox.backend)", backend)
	case inv.Why != "":
		return q, errors.New(inv.Why)
	case e.fleet == nil:
		return q, errors.New("this server does not know yet which machines it has. Try again in a moment")
	}
	e.gpus.placing.Lock()
	defer e.gpus.placing.Unlock()
	cards, err := e.Cards(ctx, map[string][]*containerv1.Gpu{node: inv.GPUs}, "")
	if err != nil {
		return q, err
	}
	var all []placement.Card
	for _, c := range cards[node] {
		x := placement.Card{Device: c.Device}
		if c.Workload != "" && c.Workload != holder {
			x.Whose = placement.Anothers
		}
		all = append(all, x)
	}
	return placement.Exact(all, q)
}

// GPUModel is a kind of GPU that services can have, and how many of it there are.
type GPUModel struct {
	Vendor      string   `json:"vendor" enum:"nvidia,amd,intel"`
	Model       string   `json:"model" doc:"As config.gpu.model takes it."`
	MemoryBytes uint64   `json:"memoryBytes,omitempty" doc:"Of its own. Missing: its driver does not say it, or it uses the machine's."`
	Total       int      `json:"total" doc:"How many work."`
	Free        int      `json:"free" doc:"Nobody has them, and they are promised to nobody."`
	Own         int      `json:"own" doc:"What the service itself has of the others."`
	ByName      bool     `json:"byName" doc:"Only for a service that names it: a part of a card (MIG), or graphics built into a processor."`
	Nodes       []string `json:"nodes" nullable:"false" doc:"The names of the machines that have it."`
}

// GPUChoices is what a service can have of the GPUs there are.
type GPUChoices struct {
	Models []GPUModel `json:"models" nullable:"false" doc:"The GPUs on all machines the service could run on. Empty: there are none, and note says why."`
	Fit    int        `json:"fit" doc:"How many of the replicas can have their GPUs now, when what the service has already counts as free."`
	Note   string     `json:"note,omitempty" doc:"What to know before it is deployed like this: that replicas wait, or that each deployment has a gap."`
}

// GPUChoices looks at the machines for a service as it would be with q and
// replicas (0: what its settings say). r is a service of doc, or one that is not there yet.
func (e *Engine) GPUChoices(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string, r *domain.Resource, q gpu.Request, replicas int) (GPUChoices, error) {
	out := GPUChoices{Models: []GPUModel{}}
	var spec map[string]any
	_ = json.Unmarshal(r.Spec, &spec) // none yet
	if spec == nil {
		spec = map[string]any{}
	}
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	ask := q
	ask.Count = max(1, q.Count) // to see what there is
	spec["config"], cfg["gpu"] = cfg, ask
	if replicas > 0 {
		if p, ok := placement.PlacesOf(r).Scale(replicas); ok {
			cfg["replicas"], cfg["placement"] = replicas, p.Spec()
		}
	}
	asked := *r
	var err error
	if asked.Spec, err = json.Marshal(spec); err != nil {
		return out, err
	}
	snap := &Snapshot{Resource: &asked, ProjectID: env.ProjectID, Architecture: e.Architecture(&asked, env.ProjectID, env.ID)}
	if snap.Bindings, err = e.bindings(ctx, e.chain(env.ProjectID, env.ID), doc, &asked); err != nil {
		return out, err
	}
	if snap.Bindings[KindContainer] == "" {
		out.Note = missingBinding(KindContainer)
		return out, nil
	}
	for _, v := range r.Volumes {
		m := Mount{VolumeID: v.Volume, Name: v.Volume, MountPath: v.MountPath, ReadOnly: v.ReadOnly}
		if doc != nil && doc.Resources[v.Volume] != nil {
			m.Name = doc.Resources[v.Volume].Name
		}
		snap.Volumes = append(snap.Volumes, m)
	}
	d := &domain.Deployment{EnvironmentID: env.ID, ResourceID: resID, State: domain.DeployQueued}
	req, nodes, held, err := e.placement(ctx, d, snap, snap.Volumes)
	if err != nil || held != "" {
		out.Note = held
		return out, err
	}
	for _, n := range nodes {
		for _, c := range n.GPUs {
			if c.Reason != "" && c.Whose == placement.Nobodys || n.Out != "" {
				continue
			}
			i := slices.IndexFunc(out.Models, func(m GPUModel) bool {
				return m.Vendor == c.Vendor && m.Model == c.Model && m.MemoryBytes == c.Memory && m.ByName == c.ByName()
			})
			if i < 0 {
				i = len(out.Models)
				out.Models = append(out.Models, GPUModel{Vendor: c.Vendor, Model: c.Model, MemoryBytes: c.Memory, ByName: c.ByName(), Nodes: []string{}})
			}
			m := &out.Models[i]
			m.Total++
			switch c.Whose {
			case placement.Nobodys:
				m.Free++
			case placement.TheReplaced:
				m.Own++
			}
			if name := firstOf(n.Name, n.ID); !slices.Contains(m.Nodes, name) {
				m.Nodes = append(m.Nodes, name)
			}
		}
	}
	slices.SortStableFunc(out.Models, func(a, b GPUModel) int { // the largest first, and what has to be named last
		switch {
		case b.ByName && !a.ByName:
			return -1
		case a.ByName && !b.ByName:
			return 1
		}
		return cmp.Or(cmp.Compare(b.MemoryBytes, a.MemoryBytes), strings.Compare(a.Model, b.Model))
	})
	seats, _ := e.seats(placement.PlacesOf(&asked), e.chain(env.ProjectID, env.ID))
	n := len(seats)
	for i, s := range seats {
		req.Want = append(req.Want, placement.Want{Replica: i, Place: s.Place})
	}
	req.Yield = placement.TheReplaced
	after := placement.Decide(req.Request, nodes)
	for _, c := range after {
		if c.Node != "" {
			out.Fit++
		}
	}
	if q.Count == 0 && len(out.Models) > 0 {
		return out, nil
	}
	if out.Fit == 0 {
		for _, c := range after {
			out.Note = firstOf(out.Note, c.Why.Reason)
		}
		return out, nil
	}
	if out.Fit < n {
		out.Note = fmt.Sprintf("Only %d of its %d replicas can have their GPUs now. The others wait, and start by themselves once a GPU is free.", out.Fit, n)
		return out, nil
	}
	if len(snap.Volumes) > 0 {
		return out, nil // one version after the other anyway
	}
	// Are there enough for two versions at once? Memory is another question.
	req.Memory, req.Wants, req.Reserve = 0, 0, 0
	for i, s := range seats {
		req.Want = append(req.Want, placement.Want{Replica: n + i, Place: s.Place})
	}
	if slices.ContainsFunc(placement.Decide(req.Request, nodes), func(c placement.Choice) bool { return c.Node == "" }) {
		out.Note = "Each deployment has a short gap: there are not enough GPUs for two versions at once, so the old one is stopped before the new one starts."
		if !e.rolls(d, snap) {
			out.Note = "New versions will wait: this service releases them next to the one that serves, and there are not enough GPUs for both. Set its release strategy to rolling, and the old one is stopped first."
		}
	}
	return out, nil
}

// ---- while it runs ----

// lostCard gives a replica that ended, and whose machine cannot give it its GPU any
// more, back to the search for a machine: starting it again there would only fail.
// It waits with the reason, and starts by itself when a GPU is there again.
func (e *Engine) lostCard(ctx context.Context, d *domain.Deployment, snap *Snapshot, wid string) (bool, error) {
	r, ok := e.placeOf(wid)
	if !ok || r.Node == "" || e.gpuOf(snap).Count == 0 {
		return false, nil
	}
	defer e.lockCards(snap)()
	s, err := e.seeCards(ctx, d, snap, []*placement.Node{{ID: r.Node}}, false)
	gone := s.gone[wid]
	if err != nil || gone == "" {
		return false, err
	}
	why := placement.Why{Reason: e.nodeTitle(r.Node) + " cannot give it its GPU any more: " + lowerFirst(gone), Looked: []placement.Look{}}
	e.logs(d.ResourceID, d.ID, "stderr", why.Reason)
	return true, e.assign(ctx, d, snap, snap.Volumes, wid, placement.Choice{Replica: r.Replica, Why: why}, r.Node)
}

// waiting is how many of some replicas have no machine now.
func (e *Engine) waiting(depID string, set []int) (w int) {
	for _, i := range set {
		if r, ok := e.placeOf(workloadID(depID, i)); ok && r.Node == "" {
			w++
		}
	}
	return w
}

// placeOf is a workload's row, if it has one.
func (e *Engine) placeOf(wid string) (store.Placement, bool) {
	if e.fleet == nil {
		return store.Placement{}, false
	}
	return e.fleet.Book.At(wid)
}

// noPauseGPU is why a service with a GPU is stopped when it sleeps, whatever its settings say.
const noPauseGPU = "a paused service keeps its GPU and all that is in the GPU's memory, so nobody else could use it"
