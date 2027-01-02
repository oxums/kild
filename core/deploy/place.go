package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	volumev1 "github.com/oxums/kild/gen/kild/volume/v1"
)

// Which machine each replica runs on (D356). core/placement decides; this file
// tells it what there is, writes the answer down before anything starts, and
// makes a workload fit the machine it goes to.
//
// While the server is the only machine none of it runs and there are no rows,
// except for what has a GPU (gpu.go): a workload without a row is on the
// server's own machine, everywhere.

// placeState is what the engine remembers between placements; losing it costs nothing.
type placeState struct {
	mu       sync.Mutex
	promised []promise               // memory of replicas that just started
	again    map[string]time.Time    // deployment → when to look for a machine again
	uneven   bool                    // a machine appeared: replicas may be unevenly spread
	swept    map[string]time.Time    // machine → when it was last searched for old copies
	copies   time.Time               // when copies moves left behind were last looked at
	resumed  bool                    // moves of an earlier run of the server are queued again
	up       map[string]bool         // machine → it was connected at the last pass
	noted    map[string]string       // deployment → what was said about it last
	updates  map[string]*sync.Mutex  // service → held while an update takes over a node (place_nodes.go)
	hosts    map[string]string       // environment and hostname → the service that is called so (replicas.go)
	seen     map[string]replicaSeen  // workload → how the supervisor saw it last
	tries    map[string]replicaTries // workload → its restarts in a row (supervise.go)
}

type promise struct {
	node         string
	keeps, wants int64 // its reservation, and its limit
	until        time.Time
}

// Fleet is where everything runs, nil on an engine made without one.
func (e *Engine) Fleet() *Fleet { return e.fleet }

// place gives each of the first n replicas of d a machine and writes it down. held: one
// of them has none, so the deployment waits (it starts by itself once one can).
// Replicas that have a machine keep it, so a resumed deployment changes nothing.
// A service with a GPU starts with those that have one: the rest wait, each by itself.
func (e *Engine) place(ctx context.Context, d *domain.Deployment, snap *Snapshot, n int) (held string, err error) {
	if !e.places(d, snap) {
		return "", nil
	}
	if e.rooted(snap) {
		return e.placeChosen(ctx, d, snap)
	}
	if !e.fleet.Book.Loaded() {
		return "", errNotLoaded
	}
	defer e.lockCards(snap)()
	req, nodes, held, err := e.placement(ctx, d, snap, snap.Volumes)
	if held != "" || err != nil {
		return held, err
	}
	if req.Want, err = e.numbered(ctx, d, snap); err != nil {
		return "", err
	}
	for _, w := range req.Want[:min(n, len(req.Want))] { // fewer than all: a canary's share
		req.Only = append(req.Only, w.Replica)
	}
	if len(req.seen.gone) > 0 { // what runs has its GPU, whatever is said about that now. Without its row nobody would see it any more
		if err := e.stillRun(ctx, d, snap, req.seen.gone); err != nil {
			return "", err
		}
	}
	rows := map[int]store.Placement{}
	health := e.fleet.Health(machinesOf(e.fleet.Book.Of(d.ID)))
	for _, r := range e.fleet.Book.Of(d.ID) {
		if r.Replica < 0 {
			continue
		}
		rows[r.Replica] = r
		if h := health[r.Node]; r.Node != "" && !h.Gone && !h.Removed && (req.Pin == "" || req.Pin == r.Node) && req.seen.gone[r.Workload] == "" {
			req.Kept[r.Replica] = r.Node
		}
	}
	if len(rows) == 0 && d.State == domain.DeployActive { // it runs since before there were other machines
		return "", nil
	}
	choices := e.decide(d, snap, req.Request, nodes)
	some := slices.ContainsFunc(choices, func(c placement.Choice) bool { return c.Node != "" })
	if i := slices.IndexFunc(choices, func(c placement.Choice) bool { return c.Node == "" }); i >= 0 && some && req.GPU.Count > 0 {
		part, err := e.startsInPart(ctx, d, snap)
		if err != nil {
			return "", err
		}
		if some = part; !part { // all or none: GPUs that it has and cannot use yet are missing elsewhere
			for j := range choices {
				if c := &choices[j]; req.Kept[c.Replica] == "" {
					c.Node, c.Why.Reason = "", choices[i].Why.Reason
				}
			}
		}
	}
	for _, c := range choices {
		if req.Kept[c.Replica] != "" {
			continue
		}
		if err := e.assign(ctx, d, snap, snap.Volumes, workloadID(d.ID, c.Replica), c, rows[c.Replica].Node); err != nil {
			return "", err
		}
		if c.Node != "" {
			continue
		}
		held = firstOf(held, c.Why.Reason)
		if req.GPU.Count == 0 {
			break // the others would wait for this one
		}
	}
	if req.GPU.Count > 0 && some {
		held = "" // replaceLost looks after the others
	}
	return held, e.noteEmulated(ctx, d, snap, nodes, held)
}

// noteEmulated writes down whether some of d runs on a machine of another processor, once it can start.
func (e *Engine) noteEmulated(ctx context.Context, d *domain.Deployment, snap *Snapshot, nodes []placement.Node, held string) error {
	emulated := e.emulated(d.ID, snap, nodes)
	if held != "" || emulated == snap.Emulated || d.State == domain.DeployActive {
		return nil
	}
	snap.Emulated = emulated
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return e.st.Tx(ctx, func(tx store.Tx) error { return tx.SetDeploymentSnapshot(ctx, d.ID, raw) })
}

// emulated reports whether some replica is on a machine of another processor. What nobody knows stays as it was.
func (e *Engine) emulated(deployment string, snap *Snapshot, nodes []placement.Node) bool {
	rows := e.fleet.Book.Of(deployment)
	return len(rows) == 0 && snap.Emulated || slices.ContainsFunc(rows, func(r store.Placement) bool {
		i := slices.IndexFunc(nodes, func(n placement.Node) bool { return n.ID == r.Node })
		if i < 0 || nodes[i].Arch == "" {
			return snap.Emulated
		}
		return nodes[i].Arch != archOf(snap)
	})
}

type placeRequest struct {
	placement.Request
	seen seen // gpu.go
}

// assign writes one decision down. vols are the volumes the workload mounts;
// new ones belong to the machine from here on.
func (e *Engine) assign(ctx context.Context, d *domain.Deployment, snap *Snapshot, vols []Mount, wid string, c placement.Choice, from string) error {
	_, backend, _ := ParseAgentID(snap.Bindings[KindContainer])
	r, ok := e.fleet.Book.At(wid)
	if ok && c.Place == "" {
		c.Place = placeRow(r) // its number stays where it belongs, whoever decides about it
	}
	if c.Node == "" && ok && r.Node == "" && placement.ReadDetail(r).Reason == c.Why.Reason && (c.State == "" || c.State == r.State) { // the same answer as before is not written again
		return nil
	}
	why := placement.Detail{Why: c.Why, Region: c.Region, At: time.Now().UTC(), Place: c.Place}
	if from != "" && from != c.Node {
		why.From = from
	}
	if c.Node != "" {
		if c.State == placement.StateStandby {
			// It does not run, so it is promised nothing.
		} else if why.GPU = c.GPU; c.GPU.Count == 0 {
			why.GPU = e.gpuOf(snap)
		}
		if err := e.takeNew(ctx, d, snap, vols, c.Node); err != nil {
			return err
		}
	}
	_, err := e.fleet.Book.Place(ctx, store.Placement{Workload: wid, DeploymentID: d.ID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		Replica: c.Replica, Node: c.Node, Backend: backend, Bound: len(vols) > 0, State: c.State}, why)
	if err != nil {
		return fmt.Errorf("write down where %s runs: %w", wid, err)
	}
	if c.Node != "" && c.State != placement.StateStandby {
		e.promise(c.Node, e.keeps(d, snap), e.wants(snap))
	}
	return nil
}

// ---- what there is ----

// placement is what core/placement is asked about a service, and every machine
// with what stands against it. vols are the volumes the workload mounts: where
// they are is where it runs. held: they stand in the way of running it at all,
// or the project may not use the GPU it asks for.
func (e *Engine) placement(ctx context.Context, d *domain.Deployment, snap *Snapshot, vols []Mount) (req placeRequest, nodes []placement.Node, held string, err error) {
	req.Kept = map[int]string{}
	if off := e.startsWithout(snap); off != "" {
		return req, nil, off, nil
	}
	pin, why, err := e.pinned(ctx, d, snap, vols)
	if err != nil || pin == "" && why != "" {
		return req, nil, why, err
	}
	req, nodes, err = e.compare(ctx, d, snap, vols, pin)
	req.Pin, req.PinWhy = pin, why
	return req, nodes, "", err
}

// compare is placement without asking where the volumes are. pin is a machine
// that is looked at even if it takes nothing new.
func (e *Engine) compare(ctx context.Context, d *domain.Deployment, snap *Snapshot, vols []Mount, pin string) (placeRequest, []placement.Node, error) {
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	p := placement.PlacesOf(snap.Resource)
	if p.Free() == 0 && !p.Each { // its one-off runs too: what they need may only be reached from there
		p.Among = slices.Sorted(maps.Keys(p.Nodes))
	}
	req := placeRequest{Request: placement.Request{Nodes: p.Among, Strategy: firstOf(p.Spread, placement.SetStrategy.Get(e.cfg, chain)),
		Arch: archOf(snap), Emulate: true, Wants: e.wants(snap), Reserve: int64(placement.SetReserve.Get(e.cfg, config.Instance)),
		Locality: placement.SetLocality.Get(e.cfg, config.Instance), Kept: map[int]string{}}}
	req.Memory = e.keeps(d, snap)
	alone := !e.fleet.Several() // what a service asks about its machines is as good as unset then, for one with a GPU too
	if alone {
		req.Nodes, req.Anywhere = nil, true
	}
	nodes := e.fleet.List()
	req.Nodes = slices.Clone(req.Nodes)
	for i, id := range req.Nodes { // by name, which the reasons show
		if k := slices.IndexFunc(nodes, func(n placement.Node) bool { return n.ID == id && n.Name != "" }); k >= 0 {
			req.Nodes[i] = nodes[k].Name
		}
	}
	if !alone {
		if err := e.fit(ctx, d, p.Required, nodes); err != nil {
			return req, nil, err
		}
	}
	images := map[string]bool{}
	if old := e.imageNodes(ctx, d, snap); old != nil {
		images = old
	}
	var wg sync.WaitGroup
	for i := range nodes {
		n := &nodes[i]
		n.Image = images[n.ID]
		e.unpromised(n)
		if alone {
			n.MemoryFree = -1
		} else if n.ID == placement.Server && !placement.SetUseServer.Get(e.cfg, config.Instance) {
			n.Out = firstOf(n.Out, "Services are kept off the server's own machine (placement.use_server)")
		}
		if n.Out != "" && pin != n.ID || n.Gone {
			continue
		}
		backend := snap.Bindings[KindContainer]
		at, name, ok := ParseAgentID(backend)
		if n.ID != placement.Server {
			wg.Go(func() { n.Lacks = e.lacks(ctx, d, snap, n.ID, vols) })
			backend, ok = AgentID(n.ID, name), ok && at == ""
		}
		if (ok || n.ID == placement.Server) && n.Arch != "" && n.Arch != req.Arch {
			wg.Go(func() { n.Emulates = e.Emulates(ctx, chain, nil, backend) })
		}
	}
	wg.Wait()
	return req, nodes, e.compareGPUs(ctx, d, snap, &req, nodes, pin)
}

// fit notes on each machine why it does not have what the service requires (config.placement.required, D514).
func (e *Engine) fit(ctx context.Context, d *domain.Deployment, required []nodematch.Need, nodes []placement.Node) error {
	if len(required) == 0 || e.fleet.Fit == nil {
		return nil
	}
	there, err := e.standsOn(ctx, d)
	if err != nil {
		return err
	}
	fits, err := e.fleet.Fit(ctx, d.EnvironmentID, required, there)
	if err != nil {
		return fmt.Errorf("which nodes have what the service requires (config.placement.required) is not known: %w", err)
	}
	for i := range nodes {
		if p := fits[nodes[i].ID]; p.State != nodematch.Fits {
			nodes[i].Unfit, nodes[i].NeverFits = firstOf(strings.TrimRight(p.Reason, ". "), "It is not known what it has"), p.State == nodematch.Never
		}
	}
	return nil
}

// standsOn are the machines where replicas of d's service run now, in any version. Without rows that is the server.
func (e *Engine) standsOn(ctx context.Context, d *domain.Deployment) (map[string]bool, error) {
	out, placed := map[string]bool{}, map[string]bool{}
	for _, r := range e.fleet.Book.All() {
		if r.EnvironmentID == d.EnvironmentID && r.ResourceID == d.ResourceID && r.Replica >= 0 {
			if placed[r.DeploymentID] = true; runs(r) {
				out[r.Node] = true
			}
		}
	}
	old, err := e.serving(ctx, d.EnvironmentID, d.ResourceID, domain.DeployActive)
	if err != nil {
		if errors.Is(err, store.ErrConflict) { // none
			return out, nil
		}
		return nil, err
	}
	if !placed[old.ID] {
		out[placement.Server] = true
	}
	return out, nil
}

// wants is the memory one replica may grow to.
func (e *Engine) wants(snap *Snapshot) int64 {
	return int64(max(0, specOf(snap.Resource).Config.MemoryLimit))
}

// keeps is the memory one replica is promised.
func (e *Engine) keeps(d *domain.Deployment, snap *Snapshot) int64 {
	return int64(min(uint64(e.wants(snap)), ReservedMemory(e.cfg, snap.ProjectID, d.EnvironmentID, snap.Resource, false))) //nolint:gosec // at most wants, which is not negative
}

// imageNodes are the machines that ran this image for the service before.
// shortcut: only the service's own last deployment is looked at, not what every machine has pulled; ask the agents for their images when that costs real pull time.
func (e *Engine) imageNodes(ctx context.Context, d *domain.Deployment, snap *Snapshot) map[string]bool {
	if d.State == domain.DeploySleeping || Kept(d) { // it is woken: where it went to sleep
		on := e.wakesOf(ctx, wakesKey(d)).Nodes
		out := map[string]bool{placement.Server: len(on) == 0}
		for _, n := range on {
			out[n] = true
		}
		return out
	}
	old, err := e.serving(ctx, d.EnvironmentID, d.ResourceID, domain.DeployActive)
	if err != nil || old.ID == d.ID {
		return nil
	}
	was := ReadSnapshot(old)
	if image := firstOf(d.ImageDigest, snap.Image); image == "" || image != firstOf(old.ImageDigest, was.Image) {
		return nil
	}
	rows := e.fleet.Book.Of(old.ID)
	out := map[string]bool{placement.Server: len(rows) == 0}
	for _, r := range rows {
		out[r.Node] = true
	}
	return out
}

func (e *Engine) promise(node string, keeps, wants int64) {
	if wants <= 0 {
		return
	}
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	e.pl.promised = append(e.pl.promised, promise{node, keeps, wants, time.Now().Add(placement.SetSettle.Get(e.cfg, config.Instance))})
}

// unpromised takes off what replicas that just started will use of a machine's free memory.
func (e *Engine) unpromised(n *placement.Node) {
	if n.MemoryFree < 0 {
		return
	}
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	now := time.Now()
	e.pl.promised = slices.DeleteFunc(e.pl.promised, func(p promise) bool { return now.After(p.until) })
	for _, p := range e.pl.promised {
		if p.node == n.ID {
			n.MemoryFree = max(0, n.MemoryFree-p.keeps)
			n.Growth += p.wants - p.keeps
		}
	}
}

// lacks is why another machine cannot run this service, "" when it can. It goes
// by what the machine's components say they can do, never by what they are called.
func (e *Engine) lacks(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string, vols []Mount) string {
	kinds := []string{KindContainer, KindNetwork}
	if len(vols) > 0 {
		kinds = append(kinds, KindVolume)
	}
	what := map[string]string{KindContainer: "container backend", KindNetwork: "network", KindVolume: "volume driver"}
	ids := map[string]string{}
	for _, k := range kinds {
		if snap.Bindings[k] == "" {
			return "The service has no " + what[k]
		}
		at, name, ok := ParseAgentID(snap.Bindings[k])
		if !ok || at != "" {
			return fmt.Sprintf("Its %s (%s) only runs on the server's own machine", what[k], snap.Bindings[k])
		}
		if err := e.fleet.Instance(ctx, node, k, name); err != nil {
			return sentence(why(err))
		}
		ids[k] = AgentID(node, name)
	}
	if err := e.fleet.Path(node); err != nil { // the router and the environment's other services have to reach it
		return sentence(why(err))
	}
	for _, m := range vols {
		if m.GroupID != "" {
			return "Volume " + m.Name + " shares a size group, and a group's volumes are all on the server's own machine"
		}
	}
	if image := firstOf(d.ImageDigest, snap.Image); image != "" {
		if _, err := e.fleet.Image(node, image); err != nil {
			return sentence(why(err))
		}
	}
	if EgressPolicy != nil {
		p, err := EgressPolicy(OnNode(ctx, node), snap.ProjectID, d.EnvironmentID, snap.Resource)
		if err != nil {
			return "The project's way out cannot be set up there: " + sentence(why(err))
		}
		if p.GetPath() != nil && p.GetPath().GetWireguard() == nil {
			return "The project's traffic leaves through a proxy that runs on the server's own machine"
		}
	}
	return e.incapable(ctx, ids, len(vols) > 0)
}

// incapable compares what a machine's components can do with what the service needs.
func (e *Engine) incapable(ctx context.Context, ids map[string]string, volume bool) string {
	ctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	c, err := e.comps.Container(ids[KindContainer])
	if err != nil {
		return sentence(why(err))
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return "Its container backend did not answer: " + sentence(why(err))
	}
	caps := res.Msg.GetCapabilities()
	if a := caps.GetNetwork(); a != containerv1.NetworkAttachment_NETWORK_ATTACHMENT_UNSPECIFIED && a != containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS && a != containerv1.NetworkAttachment_NETWORK_ATTACHMENT_TAP {
		return "Its container backend cannot join the environment's network"
	}
	if !volume {
		return ""
	}
	v, err := e.comps.Volume(ids[KindVolume])
	if err != nil {
		return sentence(why(err))
	}
	vres, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	if err != nil {
		return "Its volume driver did not answer: " + sentence(why(err))
	}
	if kind := vres.Msg.GetCapabilities().GetKind(); kind != "" && len(caps.GetVolumeKinds()) > 0 && !slices.Contains(caps.GetVolumeKinds(), kind) {
		return fmt.Sprintf("Its container backend mounts %s volumes, and this driver makes %s ones", strings.Join(caps.GetVolumeKinds(), ", "), kind)
	}
	return ""
}

// why is an error's own words: the detail of a problem, else its message.
func why(err error) string {
	var p interface {
		Problem() (int, string, string, string)
	}
	if errors.As(err, &p) {
		_, _, _, detail := p.Problem()
		return detail
	}
	return connectMsg(err)
}

func sentence(s string) string { return upperFirst(strings.TrimRight(strings.TrimSpace(s), ". ")) }

// ---- waiting ----

// holdFor leaves a deployment at Deploying with the reason as its message and
// has its job look again. What serves now keeps serving.
func (e *Engine) holdFor(ctx context.Context, d *domain.Deployment, key, reason string, at time.Time) error {
	return e.st.Tx(ctx, func(tx store.Tx) error {
		if d.Message != reason {
			cur := *d
			cur.Message = reason
			if err := tx.UpdateDeploymentProgress(ctx, &cur); err != nil {
				return err
			}
			evs, err := e.eventsFor(ctx, tx, "deployment.updated", &cur)
			if err != nil {
				return err
			}
			if err := tx.Emit(evs...); err != nil {
				return err
			}
		}
		// Its own key per time: the job running now holds JobRun's usual key.
		_, err := jobs.Enqueue(ctx, tx, e.cfg, JobRun, jobArgs{DeploymentID: d.ID}, jobs.UniqueKey(key+":"+d.ID+":"+strconv.FormatInt(at.UnixMilli(), 10)), jobs.At(at))
		return err
	})
}

func (e *Engine) holdForNode(ctx context.Context, d *domain.Deployment, reason string) error {
	if d.Message != reason {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(reason))
	}
	return e.holdFor(ctx, d, "place", reason, time.Now().Add(placement.SetRecheck.Get(e.cfg, config.Instance)))
}

// ---- making a workload fit its machine ----

// errWaiting: a workload without a machine must not start anywhere.
var errWaiting = errors.New("it waits for a machine that can run it")

// errNodeLost: a machine went away while a deployment started on it.
var errNodeLost = errors.New("its node is gone")

// lostNode is errNodeLost once the machine of a silent workload counts as unreachable.
func (e *Engine) lostNode(w *containerv1.Workload) error {
	node, _ := on(w.Handle)
	if h := e.fleet.Health([]string{node})[node]; h.Gone || h.Removed {
		return fmt.Errorf("%w: %s %s", errNodeLost, firstOf(h.Name, node), goneSince(h))
	}
	return nil
}

// nodeFor is the machine a workload is on, "" for the server's own.
func (e *Engine) nodeFor(wid string) (string, error) {
	if e.fleet == nil {
		return "", nil
	}
	if !e.fleet.Book.Loaded() {
		return "", errNotLoaded
	}
	r, ok := e.fleet.Book.At(wid)
	if ok && r.Node == "" {
		return "", errWaiting
	}
	return nodeID(r.Node), nil
}

// lostFor reports a silent workload whose machine is given up on (placement.lost_after).
func (e *Engine) lostFor(w *containerv1.Workload) bool {
	node, _ := on(w.Handle)
	h := e.fleet.Health([]string{node})[node]
	return h.Removed || h.Gone && time.Since(h.Since) >= placement.SetLostAfter.Get(e.cfg, config.Instance)
}

// runsAt reports whether some of a deployment runs on a machine, "" for the server's own.
func (e *Engine) runsAt(depID, node string) bool {
	if e.fleet == nil {
		return node == ""
	}
	rows := e.fleet.Book.Of(depID)
	return node == "" && len(rows) == 0 || slices.ContainsFunc(rows, func(r store.Placement) bool { return r.Node == nodeName(node) })
}

// waits reports a replica no machine can take now.
func (e *Engine) waits(wid string) bool {
	_, err := e.nodeFor(wid)
	return err != nil
}

// instanceFor is the instance of a binding on the machine a workload is on.
func (e *Engine) instanceFor(wid, id string) string {
	return instanceOn(e.fleet.Node(wid), id)
}

// instanceOn is the instance of a binding on a machine, "" for the server's own.
func instanceOn(node, id string) string {
	if node != "" {
		if at, name, ok := ParseAgentID(id); ok && at == "" {
			return AgentID(node, name)
		}
	}
	return id
}

// regionEnv tells a replica which region it is in, once its machine has one.
func (e *Engine) regionEnv(wid string, env map[string]string) {
	if e.fleet == nil {
		return
	}
	r, _ := e.fleet.Book.At(wid)
	if region := placement.ReadDetail(r).Region; region != "" {
		env["KILD_REPLICA_REGION"] = region
		if _, ok := env["RAILWAY_DEPLOYMENT_ID"]; ok {
			env["RAILWAY_REPLICA_REGION"] = region
		}
	}
}

// forgetPlaces drops the rows of a deployment's workloads that ended.
func (e *Engine) forgetPlaces(ctx context.Context, depID string, keep func(wid string) bool) error {
	if e.fleet == nil {
		return nil
	}
	var gone []string
	for _, r := range e.fleet.Book.Of(depID) {
		if keep != nil && keep(r.Workload) {
			continue
		}
		if node := nodeID(r.Node); node != "" {
			e.fleet.Names(ctx, node, r.Workload, nil)
		}
		e.lb.forget(r.Workload)
		gone = append(gone, r.Workload)
	}
	return e.fleet.Book.Forget(ctx, gone...)
}

// placeTask gives a one-off run a machine: any that fits, or its volumes'.
func (e *Engine) placeTask(ctx context.Context, d *domain.Deployment, snap *Snapshot, t *task) error {
	if !e.places(d, snap) {
		return nil
	}
	if !e.fleet.Book.Loaded() {
		return errNotLoaded
	}
	if r, ok := e.fleet.Book.At(t.ID); ok && r.Node != "" {
		return nil
	}
	vols := snap.Volumes
	if t.NoMounts {
		vols = nil
	}
	defer e.lockCards(snap)()
	req, nodes, held, err := e.placement(ctx, d, snap, vols)
	if err != nil {
		return err
	}
	req.Replicas = 1
	c := placement.Choice{Why: placement.Why{Reason: held}}
	if held == "" {
		c = placement.Decide(req.Request, nodes)[0]
	}
	if c.Node == "" {
		return fmt.Errorf("%w: %s", errTaskSetup, c.Why.Reason)
	}
	c.Replica = -1
	return e.assign(ctx, d, snap, vols, t.ID, c, "")
}
