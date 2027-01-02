package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
)

// When a machine is gone (D356). Every step can be taken again from the rows
// alone, so a restart of the server in the middle of any of them changes nothing:
//
//	the machine is silent       its replicas leave the balancer at once (lb.go)
//	placement.lost_after        a replica without a volume gets a row on another
//	                            machine; the row is what stops the old copy later
//	                            and what no address of the old copy survives
//	the machine is back         copies without a row there are stopped
//
// A replica with a volume waits for a person: its data is on that machine.

// SetPlaceNotify installs who hears about replicas that moved or wait. Call before Start.
func (e *Engine) SetPlaceNotify(f func(ctx context.Context, d *domain.Deployment, projectID, title, body string, bad bool)) {
	e.placeNotify = f
}

// tend looks after what is on other machines, once per supervisor pass.
func (e *Engine) tend(ctx context.Context, active map[string]*domain.Deployment) error {
	if !e.fleet.On() {
		return nil
	}
	if !e.fleet.Book.Loaded() {
		if err := e.fleet.Book.Load(ctx); err != nil {
			return err
		}
	}
	if !e.pl.resumed { // only this loop reads and sets it
		if err := e.resumeMoves(ctx); err != nil {
			return err
		}
		e.pl.resumed = true
	}
	came := e.sweepMachines(ctx)
	e.tendPlaces(ctx, active) // place_nodes.go
	if came {
		e.EgressChanged() // it may have missed a change
	}
	e.replaceLost(ctx, active)
	if now := time.Now(); came || now.Sub(e.pl.copies) >= placement.SetRecheck.Get(e.cfg, config.Instance) {
		e.pl.copies = now
		e.dropEndedRows(ctx, active)
		if err := e.dropOldCopies(ctx); err != nil {
			e.log.Warn("closing or deleting old copies of moved volumes", "err", err)
		}
	}
	if came {
		e.pl.mu.Lock()
		e.pl.uneven = true
		e.pl.mu.Unlock()
	}
	e.evenOut(ctx, active)
	return nil
}

// sweepMachines removes copies that were replaced while their machine was away:
// at once when it is back, and every now and then. came: a machine appeared.
func (e *Engine) sweepMachines(ctx context.Context) (came bool) {
	now, every := time.Now(), placement.SetRecheck.Get(e.cfg, config.Instance)
	var due []string
	e.pl.mu.Lock()
	if e.pl.up == nil {
		e.pl.up, e.pl.swept = map[string]bool{}, map[string]time.Time{}
	}
	for _, n := range e.fleet.List() {
		if n.ID == placement.Server {
			continue
		}
		up := e.fleet.Reach(n.ID) == nil
		if up && !e.pl.up[n.ID] {
			came = true
		}
		if up && (!e.pl.up[n.ID] || now.Sub(e.pl.swept[n.ID]) >= every) {
			due = append(due, n.ID)
			e.pl.swept[n.ID] = now
		}
		e.pl.up[n.ID] = up
	}
	e.pl.mu.Unlock()
	var wg sync.WaitGroup
	for _, node := range due {
		wg.Go(func() {
			err := e.stopStale(ctx, node, nil)
			if err == nil {
				err = e.detachStale(ctx, node)
			}
			if err != nil && ctx.Err() == nil {
				e.log.Warn("stopping old copies on a node (tried again soon)", "node", node, "err", err)
				e.pl.mu.Lock()
				e.pl.up[node] = false // as if it just came: next pass
				e.pl.mu.Unlock()
			}
		})
	}
	wg.Wait()
	return came
}

// detachStale takes what no row puts on a machine out of its networks.
func (e *Engine) detachStale(ctx context.Context, node string) error {
	name := agentInstances[KindNetwork][0] // the one network component every agent runs
	if err := e.fleet.Instance(ctx, node, KindNetwork, name); errors.Is(err, ErrNoComponent) {
		return nil
	} else if err != nil {
		return err
	}
	n, err := e.comps.Network(AgentID(node, name))
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := n.ListAttachments(cctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return err
	}
	for _, a := range res.Msg.Attachments {
		if !strings.HasPrefix(a.WorkloadId, domain.PrefixDeployment+"_") || e.fleet.Node(a.WorkloadId) == node {
			continue // a sandbox's, or where it belongs
		}
		if _, err := n.Detach(cctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return err
		}
	}
	return nil
}

// replaceLost starts replicas of lost machines elsewhere, and looks again for
// those that no machine could take.
func (e *Engine) replaceLost(ctx context.Context, active map[string]*domain.Deployment) {
	rows := slices.DeleteFunc(e.fleet.Book.All(), func(r store.Placement) bool { return active[r.DeploymentID] == nil })
	if len(rows) == 0 {
		return
	}
	now, health := time.Now(), e.fleet.Health(machinesOf(rows))
	due, _ := placement.Replace(now, rows, health, func(r store.Placement) bool {
		return r.Bound && r.Node != "" || // without one it waits for a GPU where its volume is
			home(r) != "" || r.State == placement.StateYielded // tendPlaces, and an update (place_nodes.go)
	},
		placement.Policy{After: placement.SetLostAfter.Get(e.cfg, config.Instance), AtOnce: placement.SetAtOnce.Get(e.cfg, config.Instance)})
	by := map[string][]store.Placement{}
	for _, r := range due {
		by[r.DeploymentID] = append(by[r.DeploymentID], r)
	}
	e.pl.mu.Lock()
	maps.DeleteFunc(e.pl.again, func(id string, at time.Time) bool { return by[id] == nil && now.After(at) })
	maps.DeleteFunc(e.pl.noted, func(id, _ string) bool { return active[id] == nil })
	e.pl.mu.Unlock()
	for id, lost := range by {
		e.pl.mu.Lock()
		early := now.Before(e.pl.again[id])
		e.pl.mu.Unlock()
		if early {
			continue
		}
		if err := e.replace(ctx, active[id], lost, health); err != nil && ctx.Err() == nil {
			e.log.Warn("replacing replicas of a lost node", "deployment", id, "err", err)
		}
	}
	e.noteSilent(ctx, active, rows, health)
}

func machinesOf(rows []store.Placement) []string {
	ids := map[string]bool{}
	for _, r := range rows {
		if r.Node != "" {
			ids[r.Node] = true
		}
	}
	return slices.Sorted(maps.Keys(ids))
}

// replace gives the lost replicas of one deployment new machines and starts them.
func (e *Engine) replace(ctx context.Context, d *domain.Deployment, lost []store.Placement, health map[string]placement.Health) error {
	snap := ReadSnapshot(d)
	e.mu.Lock()
	_, stepping := e.running[d.ID]
	e.mu.Unlock()
	if stepping || e.Restarting(d.ResourceID) {
		return nil // its own job looks after it, and places again itself
	}
	unlock := e.holdActive(ctx, d.ID)
	if unlock == nil {
		return nil
	}
	defer unlock()
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	unlockCards := e.lockCards(&snap)
	defer unlockCards()
	req, nodes, held, err := e.placement(ctx, d, &snap, snap.Volumes)
	if err != nil {
		return err
	}
	req.Want = e.wanted(d.ID, specOf(snap.Resource).Config)
	req.Only = []int{}
	was := map[int]store.Placement{}
	for _, r := range lost {
		if slices.ContainsFunc(req.Want, func(w placement.Want) bool { return w.Replica == r.Replica }) {
			req.Only, was[r.Replica] = append(req.Only, r.Replica), r
		}
	}
	for _, r := range e.fleet.Book.Of(d.ID) {
		if _, ok := was[r.Replica]; !ok && r.Replica >= 0 && r.Node != "" {
			req.Kept[r.Replica] = r.Node
		}
	}
	choices := placement.Decide(req.Request, nodes)
	if i := slices.IndexFunc(choices, func(c placement.Choice) bool { return c.Node != "" }); i >= 0 && req.GPU.Count > 0 {
		choices = choices[i : i+1] // the lock is not held while one starts, so each is decided by itself
	}
	var started, waiting []string
	gotGPU := false
	for _, c1 := range choices {
		r := was[c1.Replica]
		if held != "" {
			c1.Node, c1.Why.Reason = "", held
		}
		if c1.Node == "" && r.Node != "" && !health[r.Node].Removed {
			waiting = append(waiting, c1.Why.Reason)
			continue // it keeps its row: when its machine comes back first, it simply goes on
		}
		if c1.Node != "" {
			e.lb.hold(r.Workload)
		}
		if err := e.assign(ctx, d, &snap, snap.Volumes, r.Workload, c1, r.Node); err != nil {
			return err
		}
		unlockCards()
		if node := nodeID(r.Node); node != "" {
			e.fleet.Names(ctx, node, r.Workload, nil) // its names are the new copy's from here on
		}
		if c1.Node == "" {
			waiting = append(waiting, c1.Why.Reason)
			continue
		}
		text := fmt.Sprintf("Replica %d starts on %s", c1.Replica+1, e.nodeTitle(c1.Node))
		if h := health[r.Node]; h.Name != "" {
			text += ": " + h.Name + " " + goneSince(h)
		}
		started = append(started, text)
		gotGPU = r.Node == "" && req.GPU.Count > 0
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(text))
		if err := e.applyReplica(ctx, c, d, &snap, c1.Replica); err != nil {
			e.log.Warn("starting a replaced replica (the supervisor tries again)", "workload", r.Workload, "err", err)
		}
	}
	e.pl.mu.Lock()
	if e.pl.again == nil {
		e.pl.again = map[string]time.Time{}
	}
	delete(e.pl.again, d.ID)
	if len(waiting) > 0 {
		e.pl.again[d.ID] = time.Now().Add(placement.SetRecheck.Get(e.cfg, config.Instance))
	}
	e.pl.mu.Unlock()
	if len(started) == 0 {
		return nil // noteSilent says what waits
	}
	e.routes.request()
	title := resName(&snap) + " was moved off a lost node"
	if gotGPU {
		title = resName(&snap) + " got the GPU it waited for"
	}
	return e.say(ctx, d, &snap, title, strings.Join(append(started, waiting...), ". "), len(waiting) > 0)
}

func goneSince(h placement.Health) string {
	switch {
	case h.Removed:
		return "was removed from Kild"
	case h.Since.IsZero():
		return "is unreachable"
	}
	return "is unreachable since " + h.Since.UTC().Format("2006-01-02 15:04 UTC")
}

// say puts something about a running deployment on its page, in the activity feed and in the notifications.
func (e *Engine) say(ctx context.Context, d *domain.Deployment, snap *Snapshot, title, text string, bad bool) error {
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil {
			return err
		}
		if cur.State != domain.DeployActive {
			return nil
		}
		cur.Message = text
		if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
			return err
		}
		*d = *cur
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
		if err != nil {
			return err
		}
		return tx.Emit(append(evs, activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployMoved, EnvironmentID: d.EnvironmentID,
			ResourceID: d.ResourceID, DeploymentID: d.ID, Revision: d.Revision, ActorID: "system", Text: title, Message: text}))...)
	})
	if err == nil && e.placeNotify != nil {
		e.placeNotify(ctx, d, snap.ProjectID, title, text, bad)
	}
	return err
}

// noteSilent says on a deployment's page, once, that its machine is silent and
// what happens next, and once that it is back.
func (e *Engine) noteSilent(ctx context.Context, active map[string]*domain.Deployment, rows []store.Placement, health map[string]placement.Health) {
	lostAfter := placement.SetLostAfter.Get(e.cfg, config.Instance)
	quiet := map[string]store.Placement{}
	for _, r := range e.fleet.Book.All() {
		if h := health[r.Node]; active[r.DeploymentID] != nil && r.Replica >= 0 && (h.Gone || h.Removed || r.Node == "") &&
			r.State != placement.StateLeftOut && r.State != placement.StateStandby && r.State != placement.StateYielded { // nobody misses those
			quiet[r.DeploymentID] = r
		}
	}
	for _, r := range rows {
		id := r.DeploymentID
		q, silent := quiet[id]
		h := health[q.Node]
		key := ""
		if silent {
			key = q.Node + " " + h.Since.String()
			if q.Node == "" { // the reason may change while it waits
				key = placement.ReadDetail(q).Reason
			}
		}
		e.pl.mu.Lock()
		if e.pl.noted == nil {
			e.pl.noted = map[string]string{}
		}
		was, known := e.pl.noted[id]
		e.pl.noted[id] = key
		e.pl.mu.Unlock()
		if was == key || !known && !silent {
			continue
		}
		d := active[id]
		snap := ReadSnapshot(d)
		title, text := resName(&snap)+" runs again", "Its node is reachable again"
		switch {
		case !silent:
		case home(q) != "" && q.Node != "":
			title = "A node of " + resName(&snap) + " is unreachable"
			text = fmt.Sprintf("%s %s. Its replica belongs there and starts again when the node is back; those on other nodes go on", firstOf(h.Name, "A node"), goneSince(h))
		case home(q) != "":
			title, text = resName(&snap)+" waits for "+e.nodeTitle(home(q)), placement.ReadDetail(q).Reason
		case q.Bound && q.Node != "":
			title = resName(&snap) + " waits for " + firstOf(h.Name, "its node")
			text = fmt.Sprintf("%s %s, and this service's data is on it. It is not started elsewhere by itself, because it would start without its data. "+
				"Bring the machine back, or restore a backup on another one (Move to another node)", firstOf(h.Name, "Its node"), goneSince(h))
		case q.Node == "":
			title, text = resName(&snap)+" waits for a node", placement.ReadDetail(q).Reason
		default:
			title = "A node of " + resName(&snap) + " is unreachable"
			text = fmt.Sprintf("%s %s. Its replicas start on other nodes when it stays away for %s (placement.lost_after)", firstOf(h.Name, "A node"), goneSince(h), lostAfter)
		}
		if err := e.say(ctx, d, &snap, title, text, silent); err != nil {
			e.log.Warn("saying that a node is silent", "deployment", id, "err", err)
		}
	}
}

// dropEndedRows forgets rows of deployments that ended: left when a server
// stopped between ending one and forgetting where it was.
func (e *Engine) dropEndedRows(ctx context.Context, active map[string]*domain.Deployment) {
	grace := setOrphanGrace.Get(e.cfg, config.Instance)
	seen := map[string]bool{}
	for _, r := range e.fleet.Book.All() {
		if active[r.DeploymentID] != nil && r.Replica >= 0 || seen[r.DeploymentID] || time.Since(r.UpdatedAt) < grace {
			continue
		}
		seen[r.DeploymentID] = true
		d, err := e.st.GetDeployment(ctx, r.DeploymentID) // one per deployment that is on its way for long or runs a cron job, every placement.recheck
		if err == nil && !d.State.Terminal() || err != nil && !isNotFound(err) {
			continue
		}
		if err := e.forgetPlaces(ctx, r.DeploymentID, nil); err != nil {
			e.log.Warn("forgetting where an ended deployment ran", "deployment", r.DeploymentID, "err", err)
		}
	}
}

// ---- moving what can move by itself ----

// Redeploy runs a deployment's exact version again, placed anew: rolling, so
// without a gap for a service without a volume (drain, rebalance, a moved volume).
func (e *Engine) Redeploy(ctx context.Context, tx store.Tx, d *domain.Deployment, title string) (*domain.Deployment, error) {
	snap := ReadSnapshot(d)
	if snap.Resource == nil {
		return nil, fmt.Errorf("%w: deployment %s has no snapshot to run again", store.ErrInvalid, d.ID)
	}
	snap.Image = firstOf(d.ImageDigest, snap.Image)
	snap.Title, snap.Error, snap.Trigger, snap.SameAs, snap.Deleted = title, "", TriggerPlacement, d.ID, nil
	snap.BuildOn, snap.ClearCache = nil, false // they were for that one build
	return e.insert(ctx, tx, d.EnvironmentID, d.ResourceID, domain.NewID(domain.PrefixDeployment), d.Revision, &snap, "", d.ImageDigest)
}

// redeployOnce is Redeploy unless a deployment of the resource is on its way already.
func (e *Engine) redeployOnce(ctx context.Context, d *domain.Deployment, title string) (bool, error) {
	did := false
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		list, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, Unfinished: true}, store.Page{Limit: 100})
		if err != nil {
			return err
		}
		for _, o := range list.Items {
			if pendingRank[o.State] > 0 {
				return nil
			}
		}
		_, err = e.Redeploy(ctx, tx, d, title)
		did = err == nil
		return err
	})
	return did, err
}

// evenOut redeploys services whose replicas are uneven, after a machine appeared
// (placement.rebalance), one per look so they do not all start at once.
func (e *Engine) evenOut(ctx context.Context, active map[string]*domain.Deployment) {
	e.pl.mu.Lock()
	look := e.pl.uneven && !time.Now().Before(e.pl.again[""])
	if look {
		if e.pl.again == nil {
			e.pl.again = map[string]time.Time{}
		}
		e.pl.again[""] = time.Now().Add(placement.SetRecheck.Get(e.cfg, config.Instance))
	}
	e.pl.mu.Unlock()
	if !look {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(active)) {
		d := active[id]
		snap := ReadSnapshot(d)
		if p := placement.PlacesOf(snap.Resource); p.Any < 1 || p.Total() < 2 || len(snap.Volumes) > 0 || e.gpuOf(&snap).Count > 0 || isolate(&snap) || specOf(snap.Resource).Config.CronSchedule != "" ||
			!placement.SetRebalance.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) {
			continue
		}
		now, next := map[string]int{}, map[string]int{}
		rows := e.fleet.Book.Of(id)
		for _, r := range rows {
			now[r.Node]++
		}
		req, nodes, held, err := e.placement(ctx, d, &snap, nil)
		req.Want = e.wanted(id, specOf(snap.Resource).Config)
		if err != nil || held != "" || req.Strategy == placement.Pack || slices.ContainsFunc(req.Want, func(w placement.Want) bool { return placement.RegionOf(w.Place) != "" }) {
			continue
		}
		if len(rows) == 0 {
			req.Want = req.Want[:min(len(req.Want), e.replicasOf(id, specOf(snap.Resource).Config))]
			now[placement.Server] = len(req.Want)
		}
		for _, c := range placement.Decide(req.Request, nodes) {
			next[c.Node]++
		}
		if now[""]+next[""] > 0 || !placement.Evener(next, now) { // only for what a redeployment really changes: else it would be made again and again
			continue
		}
		if did, err := e.redeployOnce(ctx, d, "Spread its replicas over the nodes again"); err != nil {
			e.log.Warn("rebalancing", "deployment", id, "err", err)
		} else if did {
			return // the next one at the next look
		}
	}
	e.pl.mu.Lock()
	e.pl.uneven = false
	e.pl.mu.Unlock()
}

// ---- what is on a machine, for draining and removing it ----

// NodeWork is one service, cron job or volume on a machine.
type NodeWork struct {
	Deployment *domain.Deployment // nil: a volume nothing runs with
	Snapshot   *Snapshot
	Replicas   int
	Bound      bool // its data is there
	Volume     store.VolumeLease
}

// WorkOnNodes is what services have on every other machine, in one query.
func (e *Engine) WorkOnNodes(ctx context.Context) (map[string][]NodeWork, error) {
	out := map[string][]NodeWork{}
	if e.fleet == nil || !e.fleet.Book.Rows() {
		return out, nil
	}
	by := map[string]map[string]int{} // deployment → machine → replicas
	for _, r := range e.fleet.Book.All() {
		if r.Node == "" {
			continue
		}
		if by[r.DeploymentID] == nil {
			by[r.DeploymentID] = map[string]int{}
		}
		by[r.DeploymentID][r.Node]++
	}
	used := map[string]bool{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{Unfinished: true}, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			on := by[d.ID]
			if len(on) == 0 {
				continue
			}
			snap := ReadSnapshot(d)
			for _, m := range snap.Volumes {
				used[volumeKey(d.EnvironmentID, m.VolumeID)] = true
			}
			for node, n := range on {
				out[node] = append(out[node], NodeWork{Deployment: d, Snapshot: &snap, Replicas: n, Bound: len(snap.Volumes) > 0})
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	for _, l := range e.fleet.Book.Leases(func(l store.VolumeLease) bool { return nodeID(l.Node) != "" && !used[l.Volume] }) {
		out[l.Node] = append(out[l.Node], NodeWork{Bound: true, Volume: l})
	}
	return out, nil
}

// Arrival is a deployment on its way to a machine that could go to no other.
type Arrival struct {
	Deployment *domain.Deployment
	Snapshot   *Snapshot
	Why        string // why no other machine can take it
}

// OnlyTo are the deployments on their way to a machine that no other machine could take.
func (e *Engine) OnlyTo(ctx context.Context, node string) (out []Arrival, err error) {
	if !e.fleet.On() {
		return nil, nil
	}
	if !e.fleet.Book.Loaded() {
		return nil, errNotLoaded
	}
	// Not one that waits for an approval or a window: nothing of it runs until it goes on, which can take days.
	of := store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployQueued, domain.DeployBuilding, domain.DeployDeploying}}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, of, page)
		if err != nil {
			return nil, err
		}
		for _, d := range list.Items {
			snap := ReadSnapshot(d)
			why, err := e.onlyTo(ctx, d, &snap, node)
			if err != nil {
				return nil, err
			}
			if why != "" {
				out = append(out, Arrival{d, &snap, why})
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// onlyTo is why a replica of d that is on node, or would get its place there, can go nowhere else. "": it can, or there is none.
func (e *Engine) onlyTo(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string) (string, error) {
	if snap.Foreign || snap.Resource == nil || e.rooted(snap) && placement.PlacesOf(snap.Resource).Free() == 0 { // all belong to nodes, and wait for one that is emptied
		return "", nil
	}
	placed, there := false, []int(nil)
	for _, r := range e.fleet.Book.Of(d.ID) {
		if r.Replica < 0 || r.Node == "" || home(r) != "" {
			continue
		}
		if placed = true; r.Node == node {
			there = append(there, r.Replica)
		}
	}
	if placed && len(there) == 0 {
		return "", nil
	}
	req, nodes, held, err := e.placement(ctx, d, snap, snap.Volumes)
	if held != "" || err != nil {
		return "", err
	}
	req.Want = e.wanted(d.ID, specOf(snap.Resource).Config)
	if !placed {
		for _, c := range placement.Decide(req.Request, nodes) {
			if c.Node == node && placement.HomeOf(c.Place) == "" {
				there = append(there, c.Replica)
			}
		}
		if len(there) == 0 {
			return "", nil
		}
	}
	req.Only, req.Emulate = there, false // the server would get a foreign image only to say that it cannot run it
	for _, c := range placement.Decide(req.Request, slices.DeleteFunc(nodes, func(n placement.Node) bool { return n.ID == node })) {
		if c.Node != "" {
			continue
		}
		var why []string
		of := map[string][]string{} // reason → machines
		for _, l := range c.Why.Looked {
			if of[l.Reason] == nil {
				why = append(why, l.Reason)
			}
			of[l.Reason] = append(of[l.Reason], l.Name)
		}
		for i, r := range why {
			why[i] = strings.Join(of[r], ", ") + ": " + lowerFirst(r)
		}
		return strings.Join(why, "; "), nil
	}
	return "", nil
}

// mayClear spaces out tries to move one deployment away: one that keeps failing is not started every few seconds.
func (e *Engine) mayClear(id string) bool {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	key, now := "clear "+id, time.Now()
	if now.Before(e.pl.again[key]) {
		return false
	}
	if e.pl.again == nil {
		e.pl.again = map[string]time.Time{}
	}
	e.pl.again[key] = now.Add(placement.SetLostAfter.Get(e.cfg, config.Instance))
	return true
}

// ClearNode moves away what can move by itself: services without a volume, with
// a rolling redeployment, and old versions that work for their workflow
// runs. What has a volume there waits for a person, or with force is moved with
// its data. It returns what it started.
func (e *Engine) ClearNode(ctx context.Context, node string, force bool) ([]string, error) {
	work, err := e.WorkOnNodes(ctx)
	if err != nil {
		return nil, err
	}
	var did []string
	var errs []error
	for _, w := range work[node] {
		switch {
		case w.Deployment != nil && unrouted(w.Deployment): // hold.go
			left, err := e.clearOld(ctx, w.Deployment, force)
			if err != nil {
				errs = append(errs, fmt.Errorf("stop an old version of %s: %w", resName(w.Snapshot), err))
			} else if left != "" {
				did = append(did, "An old version of "+resName(w.Snapshot)+" "+left)
			}
		case Frozen(w.Deployment): // the next start finds another machine; its volume then is one at rest
			e.settleSoon(w.Deployment.ID, e.nodeTitle(node)+" is being emptied")
			did = append(did, resName(w.Snapshot)+" is not kept paused there any more")
		case w.Deployment != nil && w.Deployment.State == domain.DeploySleeping: // it kept its GPU (gpu.sleep.keep)
			if l := e.sleep.lock(w.Deployment.ID); l.TryLock() { // else it wakes up, and is found here again next time
				errs = append(errs, e.forgetPlaces(ctx, w.Deployment.ID, nil))
				l.Unlock()
			}
		case w.Deployment == nil || w.Deployment.State != domain.DeployActive || specOf(w.Snapshot.Resource).Config.CronSchedule != "":
			continue // a volume at rest, or a run that ends by itself
		case e.rooted(w.Snapshot):
			if w.Bound && !force {
				continue
			}
			ok, more, err := e.clearChosen(ctx, w.Deployment, w.Snapshot, node)
			if ok {
				did = append(did, resName(w.Snapshot)+" is stopped there, and starts there again when the node takes work")
			}
			if err == nil && more && e.mayClear(w.Deployment.ID) { // some that may run anywhere are there, too
				if ok, err = e.redeployOnce(ctx, w.Deployment, "Move off "+e.nodeTitle(node)); ok {
					did = append(did, resName(w.Snapshot)+" is redeployed elsewhere")
				}
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("move %s off it: %w", resName(w.Snapshot), err))
			}
		case w.Bound && !force || !e.mayClear(w.Deployment.ID):
			continue
		case w.Bound && w.Snapshot.Resource.InHA(): // D360: PlanMove says how
			_, err := e.PlanMove(ctx, w.Deployment.EnvironmentID, w.Snapshot.Volumes[0].VolumeID)
			errs = append(errs, err)
		case w.Bound:
			m, err := e.MoveVolume(ctx, MoveRequest{EnvironmentID: w.Deployment.EnvironmentID, VolumeID: w.Snapshot.Volumes[0].VolumeID})
			if errors.Is(err, store.ErrConflict) {
				continue // on its way
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("move %s: %w", resName(w.Snapshot), err))
				continue
			}
			did = append(did, resName(w.Snapshot)+" moves to "+e.nodeTitle(m.To)+" with its data")
		default:
			ok, err := e.redeployOnce(ctx, w.Deployment, "Move off "+e.nodeTitle(node))
			if err != nil {
				errs = append(errs, fmt.Errorf("move %s: %w", resName(w.Snapshot), err))
			} else if ok {
				did = append(did, resName(w.Snapshot)+" is redeployed elsewhere")
			}
		}
	}
	return did, errors.Join(errs...)
}
