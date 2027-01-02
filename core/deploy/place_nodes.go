package deploy

import (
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
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
)

// An update of a service with chosen nodes goes from node to node (docs/39, D511),
// and the replicas that Kild picks a node for are its last step, all at once.
// It is two deployments and their rows in the placement book, nothing else:
//
//	the new one is Deploying    its replicas are placed, and live once they took over
//	the old one is Active       its replicas are placed, and yielded once they were taken over
//
// For each node in turn: the new replica starts beside the old one without any name
// and gets ready, its row becomes live and the old one's yielded, names and
// routes follow, the old replica stops. After the last node the new version is
// Active and the old one drains as in any deployment. If something goes wrong,
// Snapshot.Back says so and the same way leads back, node by node, over those
// that were done too. Every step can be taken again from the rows, so a restart
// of Kild in the middle of any of them changes nothing.
//
// Who pauses, cancels or replaces the service meanwhile never does the work of
// an update: it writes down what it wants and turns the update (errTurn), whose
// job then reads everything again.

var setNodesAtOnce = config.NewInt("deploy.nodes.at_once", 1, config.Range(1, 1000), scoped,
	config.Desc("Nodes updated at once", "A service on chosen nodes is updated node by node. This many nodes get the new version at the same time. 1: a bad version reaches one node and is taken back. More is faster."))

// Back is why an update goes back, and what the new version is after that.
type Back struct {
	To   domain.DeploymentState `json:"to"`
	Why  string                 `json:"why"`
	Node string                 `json:"node,omitempty"` // where it went wrong, if on one
}

// errTurn ends the step an update is at, so that its job reads again what it has to do.
var errTurn = errors.New("something about the update was decided meanwhile")

// turn has a running update look again. One whose job does not run now looks when it does.
func (e *Engine) turn(depID string) { e.cancelLocal(depID, errTurn) }

// lockUpdate is held while a replica takes over its node, and by whoever wants the
// update to end, so that it is either before or after that.
func (e *Engine) lockUpdate(d *domain.Deployment) (unlock func()) {
	e.pl.mu.Lock()
	if e.pl.updates == nil {
		e.pl.updates = map[string]*sync.Mutex{}
	}
	key := inEnv(d.EnvironmentID, d.ResourceID)
	l := e.pl.updates[key]
	if l == nil {
		l = &sync.Mutex{}
		e.pl.updates[key] = l
	}
	e.pl.mu.Unlock()
	l.Lock()
	return sync.OnceFunc(l.Unlock)
}

// underWay reports whether a version on its way has changed something on a node
// already: then it goes back node by node, and is not just dropped.
func (e *Engine) underWay(ctx context.Context, d *domain.Deployment) (bool, error) {
	if d.State != domain.DeployDeploying || !hasHome(e.rowsOf(d.ID)) {
		return false, nil
	}
	if len(e.liveOf(d.ID)) > 0 {
		return true, nil
	}
	old, err := e.before(ctx, d)
	return old != nil && len(e.yieldedOf(old.ID)) > 0, err
}

// updateOf is a service's update that goes from node to node now. nil: none.
func (e *Engine) updateOf(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	if !e.fleet.On() {
		return nil, nil
	}
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: []domain.DeploymentState{domain.DeployDeploying}}, store.Page{Limit: 20})
	if err != nil {
		return nil, err
	}
	for _, d := range list.Items {
		if is, err := e.underWay(ctx, d); err != nil || is {
			return d, err
		}
	}
	return nil, nil
}

// hasHome reports whether some replica among rows belongs to a node.
func hasHome(rows []store.Placement) bool {
	return slices.ContainsFunc(rows, func(r store.Placement) bool { return home(r) != "" })
}

// stepTitle is what people call a step of an update: its node, or the replicas that belong to none.
func (e *Engine) stepTitle(node string) string {
	if node == "" {
		return "the other replicas"
	}
	return e.nodeTitle(node)
}

// UpdateDone is how far an update from node to node is: done of all its steps. all is 0 when d is none.
func (e *Engine) UpdateDone(d *domain.Deployment) (done, all int) {
	if d.State != domain.DeployDeploying {
		return 0, 0
	}
	rows, nodes := e.rowsOf(d.ID), map[string]bool{}
	if !hasHome(rows) {
		return 0, 0
	}
	for _, r := range rows {
		if at := home(r); r.State != placement.StateLeftOut && r.State != placement.StateStandby {
			nodes[at] = nodes[at] || r.State == placement.StateLive
		}
	}
	for _, is := range nodes {
		if all++; is {
			done++
		}
	}
	return done, all
}

// waitsForUpdate has a newer version wait until the update before it is through.
func (e *Engine) waitsForUpdate(ctx context.Context, d *domain.Deployment) (bool, error) {
	up, err := e.updateOf(ctx, d.EnvironmentID, d.ResourceID)
	if err != nil || up == nil || up.ID >= d.ID {
		return false, err
	}
	done, all := e.UpdateDone(up)
	msg := fmt.Sprintf("Waits until the update before it is through (%d of %d done). Cancel that update to have this one sooner", done, all)
	if ReadSnapshot(up).Back != nil {
		msg = "Waits until the update before it has gone back"
	}
	if d.Message == "" || !strings.HasPrefix(d.Message, "Waits until the update") {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(msg))
	}
	return true, e.holdFor(ctx, d, "after", msg, time.Now().Add(placement.SetRecheck.Get(e.cfg, config.Instance)))
}

// goesFrom is the version that d goes from node to node over, nil when all of d
// starts at once: a first version, one before it without a chosen node, a volume, or
// a release that runs beside the old version on purpose.
func (e *Engine) goesFrom(ctx context.Context, d *domain.Deployment, snap *Snapshot) (*domain.Deployment, *Snapshot, error) {
	if d.State != domain.DeployDeploying || !e.rooted(snap) || !e.takesOver(d, snap) || len(snap.Volumes) > 0 {
		return nil, nil, nil
	}
	old, err := e.before(ctx, d)
	if err != nil || old == nil {
		return nil, nil, err
	}
	was := ReadSnapshot(old)
	if len(was.Volumes) > 0 || !hasHome(e.rowsOf(old.ID)) {
		return nil, nil, nil
	}
	return old, &was, nil
}

// step of an update: the nodes whose turn it is, and the indexes of the replicas there.
type nodeTurn struct {
	nodes []string
	set   []int
}

// nextNodes are the nodes that were not tried yet, in the order of their numbers,
// and after them, as the node "", the replicas that belong to none.
// shortcut: one of those without room beside the old version starts only once that is gone (replaceLost). Wait for room when somebody misses it.
func (e *Engine) nextNodes(d *domain.Deployment, tried map[string]bool, most int) (t nodeTurn) {
	free := nodeTurn{nodes: []string{""}}
	for _, r := range e.rowsOf(d.ID) {
		at := home(r)
		switch {
		case r.State != placement.StatePlaced || tried[at]:
		case at == "":
			free.set = append(free.set, r.Replica)
		case len(t.nodes) < most || slices.Contains(t.nodes, at):
			if t.set = append(t.set, r.Replica); !slices.Contains(t.nodes, at) {
				t.nodes = append(t.nodes, at)
			}
		}
	}
	if len(t.nodes) == 0 && len(free.set) > 0 {
		return free
	}
	return t
}

// at are the rows of a deployment that belong to nodes, "" for those that belong to none.
func (e *Engine) at(depID string, nodes []string) []store.Placement {
	return slices.DeleteFunc(e.rowsOf(depID), func(r store.Placement) bool { return !slices.Contains(nodes, home(r)) })
}

// rollNodes takes d from node to node, over old (nil: that one is gone, and d
// has taken over some nodes already), and makes it the version that serves.
func (e *Engine) rollNodes(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap, was *Snapshot, old *domain.Deployment) error {
	if nodes := homesOf(e.liveOf(d.ID)); len(nodes) > 0 { // maybe cut off between taking over and stopping the old replicas
		if err := e.takeOver(ctx, d, snap, was, old, nodes); err != nil {
			return err
		}
	}
	tried, most := map[string]bool{}, setNodesAtOnce.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	watch := e.watchLive(ctx, d, snap, old != nil)
	for first := true; ; first = false {
		if !first { // a node that came back meanwhile joins
			if _, err := e.place(ctx, d, snap, 0); err != nil {
				return err
			}
		}
		t := e.nextNodes(d, tried, most)
		if len(t.nodes) == 0 {
			break
		}
		byID, err := replicasThere(ctx, c, d.ID)
		if err != nil {
			return err
		}
		why, to := watch(byID), domain.DeployCrashed
		if why == "" {
			for _, n := range t.nodes {
				tried[n] = true
			}
			if to, why, err = e.takeNodes(ctx, c, d, snap, was, old, t, watch); err != nil {
				return err
			}
		}
		if why == "" {
			continue
		}
		if old == nil && len(e.liveOf(d.ID)) > 0 { // there is nothing to go back to: what works goes on
			e.logs(d.ResourceID, d.ID, "stderr", why+" The version before it is gone, so the update goes on with the others.")
			continue
		}
		if err := e.saveBack(ctx, d, &Back{To: to, Why: why, Node: snap.Node}); err != nil {
			return err
		}
		snap.Back = ReadSnapshot(d).Back
		return e.goBack(ctx, d, snap)
	}
	if len(e.liveOf(d.ID)) == 0 { // every node went away before its turn was over
		held, err := e.place(ctx, d, snap, 0)
		if err != nil {
			return err
		}
		return e.holdForNode(ctx, d, firstOf(held, "No chosen node took the new version. They are tried again"))
	}
	for _, r := range e.rowsOf(d.ID) {
		if r.State == placement.StatePlaced {
			e.lb.hold(r.Workload) // it catches up after this, like one of a node that was off
		}
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("All nodes that are there have it: this deployment is the one that serves"))
	if err := e.callHook(ctx, "deploying.healthy", d.ID); err != nil {
		return err
	}
	defer e.lockUpdate(d)()
	if err := e.stillGoes(ctx, d); err != nil {
		return err
	}
	if err := e.cutover(ctx, d, snap, "Running"); err != nil {
		return err
	}
	e.settleLive(ctx, d.ID)
	e.fetchStandby(d, snap)
	return nil
}

// settleLive ends what was only said during an update: every replica of the version
// that serves has its place like any other. tendPlaces does it after a crash.
func (e *Engine) settleLive(ctx context.Context, depID string) {
	for _, r := range e.liveOf(depID) {
		if err := e.fleet.Book.Mark(ctx, r.Workload, placement.StatePlaced); err != nil && ctx.Err() == nil {
			e.log.Warn("writing down that an update is through (tried again)", "workload", r.Workload, "err", err)
		}
	}
}

func homesOf(rows []store.Placement) (nodes []string) {
	for _, r := range rows {
		if at := home(r); !slices.Contains(nodes, at) {
			nodes = append(nodes, at)
		}
	}
	return nodes
}

// stillGoes reads whether d still goes forward. The caller has lockUpdate.
func (e *Engine) stillGoes(ctx context.Context, d *domain.Deployment) error {
	cur, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil {
		return err
	}
	if cur.State != domain.DeployDeploying || ReadSnapshot(cur).Back != nil {
		return fmt.Errorf("%w: %w", store.ErrConflict, errTurn) // its job reads again
	}
	return nil
}

// watchLive looks after the replicas that took over while the update is busy with
// other nodes: nobody else does before the deployment is Active. It returns why
// the update cannot go on, "" when all is well or there is nothing to go back to.
func (e *Engine) watchLive(ctx context.Context, d *domain.Deployment, snap *Snapshot, back bool) func(map[string]*containerv1.Workload) string {
	return func(byID map[string]*containerv1.Workload) string {
		live := e.liveOf(d.ID)
		if len(live) == 0 {
			return ""
		}
		e.trackReady(ctx, d, snap, byID)
		if !back {
			return ""
		}
		for _, r := range live {
			w := byID[r.Workload]
			how := "is gone from its node"
			switch {
			case w != nil && (Silent(w) || !stopped(w)):
				continue
			case w != nil && w.OomKilled:
				how = "was " + lowerFirst(oomText(w, specOf(snap.Resource).Config.MemoryLimit))
			case w != nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
				how = "could not start (" + lowerFirst(strings.TrimSuffix(w.Message, ".")) + ")"
			case w != nil:
				how = fmt.Sprintf("exited with code %d", w.ExitCode)
			}
			snap.Node = r.Node
			return fmt.Sprintf("Replica %d on %s %s while the update went on with the others. Check the deploy logs for why, and deploy again.", r.Replica+1, e.nodeTitle(r.Node), how)
		}
		return ""
	}
}

// takeNodes starts d's replicas on some nodes and has them take over there. why:
// what went wrong, and what d is then. A node that goes away meanwhile is left
// out: its replica catches up when it is back.
func (e *Engine) takeNodes(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap, was *Snapshot, old *domain.Deployment, t nodeTurn, watch func(map[string]*containerv1.Workload) string) (to domain.DeploymentState, why string, err error) {
	var names []string
	for _, n := range t.nodes {
		names = append(names, e.stepTitle(n))
	}
	done, all := e.UpdateDone(d)
	where := strings.Join(names, ", ")
	if all > 1 || done > 0 {
		msg := fmt.Sprintf("Updating %s (%d of %d done)", where, done, all)
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(msg))
		e.sayProgress(ctx, d, msg)
	}
	cards, err := e.cardsFromOld(ctx, d, snap)
	if err != nil {
		return "", "", err
	}
	if cards && old != nil { // there is no second GPU: the old replica makes room first
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("No other GPU is free for "+where+": stopping the old version there first"))
		if err := e.takeOff(ctx, old, was, yielding(e.at(old.ID, t.nodes)), placement.StateYielded); err != nil {
			return "", "", err
		}
	}
	mine := *snap
	mine.quiet, mine.watch = true, watch
	if msg, err := e.startReplicas(ctx, c, d, &mine, t.set, false); err != nil || msg != "" {
		return domain.DeployFailed, msg, err
	}
	if err := e.callHook(ctx, "deploying.applied", d.ID); err != nil {
		return "", "", err
	}
	e.sayHealth(d, snap)
	set := t.set
	for {
		var msg string
		to, msg, err = e.waitReady(ctx, c, d, &mine, set)
		if errors.Is(err, errNodeLost) {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step(sentence(err.Error())+": what belongs there gets this version when it is back, the rest starts on another node"))
			if set, msg, err = e.leaveOut(ctx, c, d, &mine, set); msg != "" {
				return domain.DeployFailed, msg, err
			} else if err != nil || len(set) == 0 {
				return "", "", err
			}
			continue
		}
		if err != nil {
			return "", "", err
		}
		snap.Node = mine.Node
		if to != domain.DeployActive {
			return to, msg, nil
		}
		break
	}
	nodes := slices.DeleteFunc(slices.Clone(t.nodes), func(n string) bool {
		return !slices.ContainsFunc(e.at(d.ID, []string{n}), func(r store.Placement) bool { return slices.Contains(set, r.Replica) })
	})
	for _, r := range e.at(d.ID, nodes) {
		if r.State == placement.StatePlaced && !slices.Contains(set, r.Replica) {
			e.lb.hold(r.Workload) // its node went away: no traffic before it is seen ready
		}
	}
	if err := e.callHook(ctx, "deploying.taking", d.ID); err != nil {
		return "", "", err
	}
	return "", "", e.takeOver(ctx, d, snap, was, old, nodes)
}

// leaveOut places the replicas of set whose node went away again: those that
// belong there wait for it, the others start elsewhere. It returns the ones that
// go on, and why one of them could not start.
func (e *Engine) leaveOut(ctx context.Context, c containerv1connect.ContainerServiceClient, d *domain.Deployment, snap *Snapshot, set []int) (left []int, why string, err error) {
	rows := e.rowsOf(d.ID)
	health, lost := e.fleet.Health(machinesOf(rows)), map[int]string{}
	for _, r := range rows {
		if h := health[r.Node]; slices.Contains(set, r.Replica) && (h.Gone || h.Removed) {
			lost[r.Replica] = r.Node
			e.fleet.Names(ctx, nodeID(r.Node), r.Workload, nil)
		}
	}
	if _, err := e.place(ctx, d, snap, 0); err != nil {
		return nil, "", err
	}
	var moved []int
	for _, r := range e.rowsOf(d.ID) {
		was, gone := lost[r.Replica]
		if !slices.Contains(set, r.Replica) || !runs(r) || gone && r.Node == was {
			continue
		}
		if left = append(left, r.Replica); gone {
			moved = append(moved, r.Replica)
		}
	}
	if len(moved) > 0 {
		why, err = e.startReplicas(ctx, c, d, snap, moved, false)
	}
	return left, why, err
}

// takeOver makes d's replicas on nodes the ones that serve there. Once their rows
// say so there is no other way than hand, also after a crash.
func (e *Engine) takeOver(ctx context.Context, d *domain.Deployment, snap, was *Snapshot, old *domain.Deployment, nodes []string) error {
	if old != nil {
		release, err := e.lockRunning(ctx, old.ID) // a pause or a sleep would stop what runs now, and not this
		if err != nil {
			return err
		}
		if release == nil {
			return fmt.Errorf("%w: %w", store.ErrConflict, errTurn) // it was paused or removed: what to do now is another question
		}
		defer release()
	}
	if err := func() error {
		defer e.lockUpdate(d)()
		if err := e.stillGoes(ctx, d); err != nil {
			return err
		}
		for _, r := range e.at(d.ID, nodes) {
			if r.State != placement.StatePlaced {
				continue
			}
			if err := e.fleet.Book.Mark(ctx, r.Workload, placement.StateLive); err != nil {
				return err
			}
		}
		return nil
	}(); err != nil {
		return err
	}
	if err := e.callHook(ctx, "deploying.took", d.ID); err != nil {
		return err
	}
	return e.hand(ctx, d, snap, was, old, nodes)
}

// hand gives d's live replicas on nodes their names and their traffic, and stops the old ones there.
func (e *Engine) hand(ctx context.Context, d *domain.Deployment, snap, was *Snapshot, old *domain.Deployment, nodes []string) error {
	for _, r := range e.at(d.ID, nodes) {
		if r.State != placement.StateLive {
			continue
		}
		if err := e.name(ctx, d, snap, r, e.namesOf(d, snap, r.Replica, !e.lb.isOut(r.Workload))); err != nil {
			return err
		}
	}
	var theirs []store.Placement
	if old != nil {
		theirs = yielding(e.at(old.ID, nodes))
	}
	if len(theirs) == 0 { // it is new there
		return e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-"))
	}
	if err := e.takeOff(ctx, old, was, theirs, placement.StateYielded); err != nil {
		return err
	}
	return e.callHook(ctx, "deploying.handed", d.ID)
}

// yielding are the replicas among rows that there is something of to stop.
func yielding(rows []store.Placement) []store.Placement {
	return slices.DeleteFunc(rows, func(r store.Placement) bool { return r.Node == "" || r.State == placement.StateStandby })
}

// name sets what a replica is found under. One whose node does not answer is renamed where the others look it up.
func (e *Engine) name(ctx context.Context, d *domain.Deployment, snap *Snapshot, r store.Placement, names []string) error {
	if snap.Hostname == "" || snap.Bindings[KindNetwork] == "" {
		return nil
	}
	if node := nodeID(r.Node); node != "" && e.fleet.Reach(node) != nil {
		if len(names) == 0 {
			names = nil
		}
		e.fleet.Names(ctx, node, r.Workload, names)
		return nil
	}
	_, _, err := e.attachAs(ctx, d, snap, r.Workload, names, false)
	return err
}

// takeOff stops replicas of d, and their rows say first that they do not run any
// more: off their names and out of the routes, a moment for what is on its way
// to them, then the stop signal and the grace period. It can be done again at any point.
func (e *Engine) takeOff(ctx context.Context, d *domain.Deployment, snap *Snapshot, rows []store.Placement, state string) error {
	if len(rows) == 0 {
		return nil
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	there, err := replicasThere(ctx, c, d.ID)
	if err != nil {
		return err
	}
	off := map[string]bool{}
	for _, r := range rows {
		if err := e.fleet.Book.Mark(ctx, r.Workload, state); err != nil {
			return err
		}
		if there[r.Workload] == nil {
			continue
		}
		off[r.Workload] = true
		if err := e.name(ctx, d, snap, r, []string{}); err != nil {
			e.log.Warn("take a replica off its names before it stops", "workload", r.Workload, "err", err)
		}
	}
	if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil {
		return fmt.Errorf("take replicas of %s out of the routes: %w", d.ID, err)
	}
	if len(off) == 0 {
		return nil
	}
	if !sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))) {
		return ctx.Err()
	}
	if _, err := e.stopThem(ctx, d, snap, func(w *containerv1.Workload) bool { return !off[w.WorkloadId] }); err != nil {
		return err
	}
	return e.detachThese(ctx, d, snap, func(wid string) bool { return off[wid] })
}

// ---- back ----

// saveBack writes down that an update goes back. Only the first reason counts.
func (e *Engine) saveBack(ctx context.Context, d *domain.Deployment, b *Back) error {
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil {
			return err
		}
		if cur.State != domain.DeployDeploying {
			return fmt.Errorf("%w: the deployment is %s now", store.ErrConflict, cur.State)
		}
		snap := ReadSnapshot(cur)
		if snap.Back == nil {
			snap.Back = b
			raw, err := json.Marshal(&snap)
			if err != nil {
				return err
			}
			if err := tx.SetDeploymentSnapshot(ctx, d.ID, raw); err != nil {
				return err
			}
			cur.Snapshot, cur.Message = raw, sentence(b.Why)+". Going back, node by node"
			if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
				return err
			}
			evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
			if err != nil {
				return err
			}
			if err := tx.Emit(evs...); err != nil {
				return err
			}
		}
		*d = *cur
		return nil
	})
}

// goBack gives the version before d its nodes back, the last one first, and ends
// d. What does not start there again is left to the supervisor, which tries it
// like any replica that crashed.
func (e *Engine) goBack(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	back := snap.Back
	old, was, err := e.goesFrom(ctx, d, snap)
	if err != nil {
		return err
	}
	if old != nil {
		nodes := homesOf(e.yieldedOf(old.ID))
		slices.Reverse(nodes)
		if len(nodes) > 0 {
			e.logs(d.ResourceID, d.ID, "stderr", sentence(back.Why)+". Going back to the version before it, node by node")
		}
		for _, n := range nodes {
			if err := e.giveBack(ctx, d, snap, old, was, n); err != nil {
				return err
			}
		}
	}
	if err := e.standDown(ctx, d, snap); err != nil { // also where the old version never was
		return err
	}
	if back.To == domain.DeployCancelled {
		_, err = e.transition(ctx, d, back.To, d.Step, back.Why)
		e.logs(d.ResourceID, d.ID, "system", "The version before it runs everywhere again")
		return err
	}
	_, err = e.failOn(ctx, d, back.Node, back.To, back.Why)
	return err
}

// giveBack starts the old version's replicas on a node again and stops d's there.
func (e *Engine) giveBack(ctx context.Context, d *domain.Deployment, snap *Snapshot, old *domain.Deployment, was *Snapshot, node string) error {
	c, err := e.comps.Container(was.Bindings[KindContainer])
	if err != nil {
		return err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Going back: "+e.stepTitle(node)))
	mine := slices.DeleteFunc(e.at(d.ID, []string{node}), func(r store.Placement) bool { return !runs(r) })
	first := e.gpuOf(was).Count > 0
	if first { // they need the same GPU
		if err := e.takeOff(ctx, d, snap, mine, placement.StatePlaced); err != nil {
			return err
		}
	}
	unlock, err := e.lockRunning(ctx, old.ID)
	if err != nil || unlock == nil {
		return err // it was paused meanwhile, or removed: nothing of it starts
	}
	quiet := *was
	quiet.quiet = true
	var set []int
	for _, r := range e.at(old.ID, []string{node}) {
		if r.State != placement.StateYielded {
			continue
		}
		e.lb.hold(r.Workload)
		if err := e.fleet.Book.Mark(ctx, r.Workload, placement.StatePlaced); err != nil {
			unlock()
			return err
		}
		if err := e.applyReplica(ctx, c, old, &quiet, r.Replica); err != nil {
			if ctx.Err() != nil {
				unlock()
				return err
			}
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("The old version of %s did not start yet: %s. It is tried again", e.stepTitle(node), strings.TrimSuffix(connectMsg(err), ".")))
			continue
		}
		set = append(set, r.Replica)
	}
	unlock()
	if len(set) > 0 {
		to, msg, err := e.waitReady(ctx, c, old, &quiet, set)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			msg = connectMsg(err)
		}
		if err != nil || to != domain.DeployActive {
			e.logs(d.ResourceID, d.ID, "stderr", fmt.Sprintf("The old version of %s is not ready: %s. It is tried again while the update goes back elsewhere", e.stepTitle(node), strings.TrimSuffix(msg, ".")))
		} else {
			for _, r := range e.at(old.ID, []string{node}) {
				if !slices.Contains(set, r.Replica) || !runs(r) {
					continue
				}
				e.lb.set(r.Workload, false)
				if err := e.name(ctx, old, was, r, e.namesOf(old, was, r.Replica, true)); err != nil {
					e.lb.owe(r.Workload)
				}
			}
		}
	}
	if first {
		return e.syncRoutes(ctx, firstOf(was.Bindings[KindIngress], "-"))
	}
	return e.takeOff(ctx, d, snap, mine, placement.StatePlaced)
}

// standDown stops whatever runs of a version that does not serve after all:
// nothing new reaches it first. Its places are free then.
func (e *Engine) standDown(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	if err := e.takeOff(ctx, d, snap, e.liveOf(d.ID), placement.StatePlaced); err != nil {
		return err
	}
	return e.stopWorkloads(ctx, d, snap, nil)
}

// backOut is Abort for an update that has changed something on a node. ok: it was one. The caller has lockUpdate.
func (e *Engine) backOut(ctx context.Context, d *domain.Deployment, by string) (ok bool, err error) {
	cur, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil {
		return false, err
	}
	if ok, err = e.underWay(ctx, cur); err != nil || !ok {
		return false, err
	}
	*d = *cur
	if ReadSnapshot(cur).Back != nil {
		return true, nil // it is on its way back already
	}
	if err := e.saveBack(ctx, d, &Back{To: domain.DeployCancelled, Why: "Cancelled by " + by}); err != nil {
		return true, err
	}
	e.logs(d.ResourceID, d.ID, "system", "Cancelled by "+by+": going back, node by node")
	e.turn(d.ID)
	return true, nil
}

// awaitTurned waits until an update that was turned has ended, for as long as its replicas may take to stop.
func (e *Engine) awaitTurned(ctx context.Context, d *domain.Deployment) *domain.Deployment {
	snap := ReadSnapshot(d)
	for end := time.Now().Add(2 * (e.stopGrace(d, &snap) + e.poll(&snap))); time.Now().Before(end) && sleep(ctx, e.poll(&snap)); {
		if cur, err := e.st.GetDeployment(ctx, d.ID); err == nil && cur.State != domain.DeployDeploying {
			return cur
		}
	}
	return nil
}

// sayProgress has a deployment on its way say where it is.
func (e *Engine) sayProgress(ctx context.Context, d *domain.Deployment, msg string) {
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil || cur.State != d.State || cur.Message == msg || ReadSnapshot(cur).Back != nil {
			return err
		}
		cur.Message = msg
		if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
			return err
		}
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
		if err != nil {
			return err
		}
		return tx.Emit(evs...)
	})
	if err != nil && ctx.Err() == nil {
		e.log.Warn("say how far an update is", "deployment", d.ID, "err", err)
	}
}

// ---- while it runs ----

// tendPlaces has replicas catch up that have no place: their node was off, full or
// not there yet when the version came. What goes wrong with one of them is its
// own trouble, and the others are not touched.
func (e *Engine) tendPlaces(ctx context.Context, active map[string]*domain.Deployment) {
	var every []string // the nodes of On each node, asked for once
	known := map[string]bool{}
	for _, n := range e.fleet.List() {
		known[n.ID] = true
	}
	now := time.Now()
	for id, d := range active {
		e.settleLive(ctx, id)
		rows := slices.DeleteFunc(e.rowsOf(id), func(r store.Placement) bool { return home(r) == "" }) // replaceLost looks after those
		if len(rows) == 0 {
			continue
		}
		due, at := false, map[string]bool{}
		for _, r := range rows {
			h := home(r)
			at[h] = true
			due = due || r.Node == "" || !known[h]
		}
		if !due {
			snap := ReadSnapshot(d)
			p := placement.PlacesOf(snap.Resource)
			if p.Each && every == nil {
				every, _ = e.everyNode(e.chain(snap.ProjectID, d.EnvironmentID))
			}
			due = p.Each && slices.ContainsFunc(every, func(n string) bool { return !at[n] }) ||
				slices.ContainsFunc(rows, func(r store.Placement) bool { return r.State == placement.StateStandby && !p.NeedsCall(home(r)) }) // clearChosen was cut off
		}
		if !due {
			continue
		}
		e.pl.mu.Lock()
		early := now.Before(e.pl.again[id])
		if !early {
			if e.pl.again == nil {
				e.pl.again = map[string]time.Time{}
			}
			e.pl.again[id] = now.Add(placement.SetRecheck.Get(e.cfg, config.Instance))
		}
		e.pl.mu.Unlock()
		if early {
			continue
		}
		if err := e.catchUp(ctx, d, known); err != nil && ctx.Err() == nil {
			e.log.Warn("starting replicas that had no place", "deployment", id, "err", err)
		}
	}
}

func (e *Engine) catchUp(ctx context.Context, d *domain.Deployment, known map[string]bool) error {
	e.mu.Lock()
	_, stepping := e.running[d.ID]
	e.mu.Unlock()
	if stepping || e.Restarting(d.ResourceID) || len(e.yieldedOf(d.ID)) > 0 { // who is at it places them itself
		return nil
	}
	snap := ReadSnapshot(d)
	if !e.rooted(&snap) {
		return nil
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
	had, gone := map[int]bool{}, false
	for _, r := range e.rowsOf(d.ID) {
		if h := home(r); h != "" && !known[h] && placement.PlacesOf(snap.Resource).Each { // one on each node, and that one was removed
			e.fleet.Names(ctx, h, r.Workload, nil)
			if err := e.fleet.Book.Forget(ctx, r.Workload); err != nil {
				return err
			}
			gone = true
			continue
		}
		had[r.Replica] = runs(r) && known[r.Node]
	}
	if _, err := e.place(ctx, d, &snap, 0); err != nil {
		return err
	}
	var started []string
	for _, r := range e.rowsOf(d.ID) {
		if had[r.Replica] || !runs(r) {
			continue
		}
		e.lb.hold(r.Workload)
		started = append(started, e.nodeTitle(r.Node))
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d starts on %s, which can take it now", r.Replica+1, e.nodeTitle(r.Node))))
		if err := e.applyReplica(ctx, c, d, &snap, r.Replica); err != nil {
			e.log.Warn("starting a replica that had no place (the supervisor tries again)", "workload", r.Workload, "err", err)
		}
	}
	if gone || len(started) > 0 {
		e.routes.request()
	}
	if len(started) == 0 {
		return nil // noteSilent says what waits
	}
	return e.setMessage(ctx, d.ID, func(cur *domain.Deployment) string {
		if cur.Message == "Running" || saysListen(cur.Message) || strings.HasPrefix(cur.Message, msgEnding) {
			return cur.Message
		}
		return "Running. Started on " + strings.Join(started, ", ")
	})
}

// clearChosen stops a service's replicas that belong to a node that is being
// emptied. They wait for it, and start there again when it takes work. more:
// others are there too, and can go elsewhere.
func (e *Engine) clearChosen(ctx context.Context, d *domain.Deployment, snap *Snapshot, node string) (stopped, more bool, err error) {
	if up, err := e.updateOf(ctx, d.EnvironmentID, d.ResourceID); err != nil || up != nil || len(e.yieldedOf(d.ID)) > 0 {
		return false, false, err // an update is at it: the next look finds what is left
	}
	unlock, err := e.lockRunning(ctx, d.ID)
	if err != nil || unlock == nil {
		return false, false, err
	}
	defer unlock()
	var rows, on []store.Placement
	for _, r := range e.rowsOf(d.ID) {
		switch {
		case r.Node != node:
		case home(r) == "":
			more = true
		default:
			if rows = append(rows, r); runs(r) {
				on = append(on, r)
			}
		}
	}
	// standby first: cut off before the next step, they are stopped and have a node. The next look, or tendPlaces, ends that.
	if err := e.takeOff(ctx, d, snap, on, placement.StateStandby); err != nil {
		return false, more, err
	}
	for _, r := range rows {
		why := placement.Why{Reason: e.nodeTitle(node) + " is being emptied. It starts there again when that node takes work.", Looked: []placement.Look{}}
		if err := e.assign(ctx, d, snap, snap.Volumes, r.Workload, placement.Choice{Replica: r.Replica, Why: why}, r.Node); err != nil {
			return false, more, err
		}
	}
	return len(on) > 0, more, nil
}

// detachThese takes workloads of a deployment off the environment's network.
func (e *Engine) detachThese(ctx context.Context, d *domain.Deployment, snap *Snapshot, of func(wid string) bool) error {
	id := snap.Bindings[KindNetwork]
	if id == "" {
		return nil
	}
	n, err := e.comps.Network(id)
	if err != nil {
		return err
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: d.EnvironmentID}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	for _, a := range res.Msg.Attachments {
		if of(a.WorkloadId) {
			if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
				return err
			}
		}
	}
	return nil
}
