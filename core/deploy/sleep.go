package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/gen/kild/network/v1/networkv1connect"
)

// Serverless (sleepWhenIdle, docs/06 "Wake on request"): a service with no
// traffic for sleepAfter (or deploy.sleep.idle_timeout) goes Active →
// Sleeping: its routes move to the activator first, then its replicas stop;
// volumes, variables and the deployment itself stay. The next request or
// TCP connection wakes it: the activator holds it, the engine starts the
// replicas from the same snapshot, waits for health, goes Sleeping → Active,
// replays the held traffic and moves the routes back (wake.go).
//
// Idle detection is Railway's App Sleeping rule (no packets for the window,
// docs.railway.com/reference/app-sleeping) measured with net/*'s per-workload
// byte counters (Attachment.rx_bytes/tx_bytes: requests from the router,
// private traffic, egress), plus every request the activator takes. Traffic
// below deploy.sleep.idle_bytes per check is background noise (DNS, health
// probes) and does not keep a service awake. UDP has no activator: a
// sleeping service's UDP ports drop datagrams until something else wakes it.

var (
	setSleepIdle = config.NewDuration("deploy.sleep.idle_timeout", 10*time.Minute,
		config.Desc("Sleep after", "A service with Sleep when idle on stops after this long without traffic, unless it sets its own sleepAfter."),
		config.UnitOf("ms"), config.Range(10_000, 7*24*3_600_000), scoped)
	setSleepCheck = config.NewDuration("deploy.sleep.check_interval", 15*time.Second,
		config.Desc("Idle check interval", "How often traffic counters are read to find idle services."), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setSleepNoise = config.NewInt("deploy.sleep.idle_bytes", 4096,
		config.Desc("Idle traffic threshold", "Bytes in and out per idle check that still count as idle (DNS lookups, probes)."), config.UnitOf("bytes"), config.Range(0, 1<<30), scoped, config.IsAdvanced())
	setWakeTimeout = config.NewDuration("deploy.sleep.wake_timeout", time.Minute,
		config.Desc("Wake wait", "How long a request is held while its sleeping service starts. Past it the client gets 503 with Retry-After, and the service goes on starting. A browser gets the Starting page sooner (deploy.sleep.page_after)."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), scoped)
	setMaxHeld = config.NewInt("deploy.sleep.max_held", 1000,
		config.Desc("Requests held while waking", "Per port of a sleeping service; more get 503 at once. Starting pages that wait take at most half."), config.Range(1, 1_000_000), config.IsAdvanced())
	setActivatorBind = config.NewString("deploy.sleep.activator_bind", "127.0.0.1",
		config.Desc("Activator address", "Where the activator listens for traffic to sleeping services. It must be reachable from every router; the embedded router runs on this host."),
		config.IsAdvanced())
)

type sleepState struct {
	act    *activator.Activator
	mu     sync.Mutex
	seen   map[string]*idleSeen // deployment → counters
	locks  map[string]*sync.Mutex
	waking map[string]*wakeCall
	failed map[string]wakeFailure // deployment → why its last wake failed, for retry_after
	rr     atomic.Uint64
	busy   map[string]int // deployment → steps of workflows that run in it (workflow_seam.go)

	// Old versions kept for their workflow runs (hold.go).
	holder  Holder
	rests   func(d *domain.Deployment)
	digest  func(ctx context.Context, projectID, ref string) (string, error)
	turns   map[string]*turn     // deployment that wakes, is awake, or waits for its turn
	leaving map[string]time.Time // deployment that finishes its steps → until when it is asked for more

	// Paused while it sleeps (frozen.go).
	frozen   map[string]FrozenService   // deployment → what is paused of it
	byBackup map[string]bool            // deployment that a backup woke
	hurried  map[string]int             // deployment → who waits for its lock to stop or change it (lockAwake)
	moves    map[*moveStep]bool         // what takes memory from one of them now (memory_move.go)
	naps     map[string][]time.Duration // environment and resource (inEnv) → how long it was paused before, newest last
}

type idleSeen struct {
	bytes  uint64
	active time.Time
}

func (s *sleepState) lock(depID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	m := s.locks[depID]
	if m == nil {
		m = &sync.Mutex{}
		s.locks[depID] = m
	}
	return m
}

func (s *sleepState) touch(depID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]*idleSeen{}
	}
	if x := s.seen[depID]; x != nil {
		x.active = time.Now()
	} else {
		s.seen[depID] = &idleSeen{active: time.Now()}
	}
}

// startActivator builds the activator (Start).
func (e *Engine) startActivator() {
	e.sleep.act = activator.New(e.wakeTarget, activator.Options{
		Bind:    func() string { return setActivatorBind.Get(e.cfg, config.Instance) },
		MaxWait: func() time.Duration { return setWakeTimeout.Get(e.cfg, config.Instance) },
		MaxHeld: func() int { return setMaxHeld.Get(e.cfg, config.Instance) },
		Label:   e.targetName,
		Log:     e.log.With("area", "activator"),
		Traffic: func(k activator.Key) { e.sleep.touch(k.Deployment) },
		Status:  e.wakeStatus, Page: e.wakePage, PageAfter: e.wakePageAfter, Link: e.wakeLink,
		ServerTiming: func(k activator.Key) bool { // a wake only, so one read is fine
			d, err := e.st.GetDeployment(context.Background(), k.Deployment)
			if err != nil {
				return SetServerTiming.Get(e.cfg, config.Instance)
			}
			snap := ReadSnapshot(d)
			return SetServerTiming.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
		},
	})
}

func (e *Engine) targetName(k activator.Key) string {
	d, err := e.st.GetDeployment(context.Background(), k.Deployment)
	if err != nil {
		return "the service"
	}
	snap := ReadSnapshot(d)
	return resName(&snap)
}

func (e *Engine) idleLoop(ctx context.Context) {
	e.resumeWakes(store.WithActor(ctx, "system"))
	for next := time.Now(); ; {
		if now := time.Now(); !now.Before(next) {
			next = now.Add(setHoldCheck.Get(e.cfg, config.Instance))
			if err := e.CheckKept(ctx); err != nil && ctx.Err() == nil {
				e.log.Warn("looking after the old versions that are kept (tried again soon)", "err", err)
			}
		}
		if !sleep(ctx, setSleepCheck.Get(e.cfg, config.Instance)) {
			return
		}
		if err := e.CheckIdle(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("idle check", "err", err)
		}
		e.RestIdle(ctx)
	}
}

func sleeps(snap *Snapshot) bool {
	cfg := specOf(snap.Resource).Config
	return cfg.SleepWhenIdle && cfg.CronSchedule == "" && snap.Resource != nil && snap.Resource.Kind == domain.KindService
}

// CheckIdle runs one idle pass: reads traffic counters and puts services
// that were idle long enough to sleep (exported for tests).
func (e *Engine) CheckIdle(ctx context.Context) error {
	ctx = store.WithActor(ctx, "system")
	var cands []*domain.Deployment
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive}}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			if snap := ReadSnapshot(d); sleeps(&snap) && !snap.Foreign { // nobody counts a cluster's traffic (foreign.go)
				cands = append(cands, d)
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	counters := map[string]map[string]uint64{} // network instance → workload → rx+tx
	now := time.Now()
	for _, d := range cands {
		snap := ReadSnapshot(d)
		nid := snap.Bindings[KindNetwork]
		if _, ok := counters[nid]; !ok && nid != "" {
			counters[nid] = e.trafficOf(ctx, nid)
		}
		var total uint64
		for _, i := range e.replicaSet(d.ID, specOf(snap.Resource).Config) {
			total += counters[nid][workloadID(d.ID, i)]
		}
		chain := e.chain(snap.ProjectID, d.EnvironmentID)
		e.sleep.mu.Lock()
		if e.sleep.seen == nil {
			e.sleep.seen = map[string]*idleSeen{}
		}
		x := e.sleep.seen[d.ID]
		switch {
		case x == nil:
			x = &idleSeen{bytes: total, active: now}
			e.sleep.seen[d.ID] = x
		case total < x.bytes || total-x.bytes > uint64(setSleepNoise.Get(e.cfg, chain)):
			x.active = now
		}
		x.bytes = total
		idleFor := now.Sub(x.active)
		e.sleep.mu.Unlock()
		after := setSleepIdle.Get(e.cfg, chain)
		if t := specOf(snap.Resource).Config.SleepAfter; t > 0 {
			after = seconds(t)
		}
		e.mu.Lock()
		_, stepping := e.running[d.ID]
		e.mu.Unlock()
		if idleFor < after || stepping || e.sleep.isBusy(d.ID) || e.Restarting(d.ResourceID) || (e.sleep.act != nil && e.sleep.act.Held(d.ID) > 0) || len(e.yieldedOf(d.ID)) > 0 { // an update goes from node to node
			continue
		}
		if err := e.Sleep(ctx, d, fmt.Sprintf("Sleeping: no traffic for %s. The next request wakes it", strings.Replace(idleFor.Round(time.Second).String(), "m0s", "m", 1))); err != nil {
			e.log.Warn("put to sleep", "deployment", d.ID, "err", err)
			e.sleep.touch(d.ID) // asked again once it was idle for that long again
		}
	}
	return nil
}

// trafficOf reads a network's per-workload byte totals (best effort).
func (e *Engine) trafficOf(ctx context.Context, nid string) map[string]uint64 {
	n, err := e.comps.Network(nid)
	return trafficBy(ctx, n, err)
}

// trafficOn is that for what runs on one machine alone: the others are not asked.
func (e *Engine) trafficOn(ctx context.Context, node, nid string) map[string]uint64 {
	n, err := e.comps.Network(instanceOn(node, nid))
	if f, ok := n.(*fleetNetworks); ok {
		n = f.NetworkServiceClient
	}
	return trafficBy(ctx, n, err)
}

func trafficBy(ctx context.Context, n networkv1connect.NetworkServiceClient, err error) map[string]uint64 {
	out := map[string]uint64{}
	if err != nil {
		return out
	}
	res, err := n.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	if err != nil {
		return out
	}
	for _, a := range res.Msg.Attachments {
		out[a.WorkloadId] = a.RxBytes + a.TxBytes
	}
	return out
}

// Sleep puts a running deployment to sleep: routes to the activator first,
// then its replicas stop, or are paused if that is what its settings say (frozen.go).
func (e *Engine) Sleep(ctx context.Context, d *domain.Deployment, msg string) error {
	return e.sleepAs(ctx, d, msg, true)
}

// sleepAs is Sleep; mayPause false: it stops in any case, since its memory is needed.
func (e *Engine) sleepAs(ctx context.Context, d *domain.Deployment, msg string, mayPause bool) error {
	if err := e.releaseStop(ctx, d.EnvironmentID, d.ResourceID, "the service was put to sleep"); err != nil { // an environment or memory pressure sleeps it mid-release
		return err
	}
	l := e.sleep.lock(d.ID)
	if !mayPause { // one that is about to be paused does not wait for its rest then
		e.sleep.hurry(d.ID, 1)
		defer e.sleep.hurry(d.ID, -1)
	}
	l.Lock()
	defer l.Unlock()
	d, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil {
		return err
	}
	if !mayPause && Frozen(d) {
		return e.settleLocked(ctx, d.ID, "the host ran low on memory")
	}
	if d.State != domain.DeployActive {
		return nil
	}
	if len(e.yieldedOf(d.ID)) > 0 {
		return fmt.Errorf("%w: an update of it goes from node to node, and some run the new version already. It can sleep once that is through", store.ErrConflict)
	}
	snap := ReadSnapshot(d)
	if isVM(&snap) {
		return fmt.Errorf("%w: a virtual machine does not sleep, since a request could not wake it in time; stop it instead", store.ErrConflict)
	}
	step, stops := "", ""
	if mayPause {
		var yes bool
		if yes, stops = e.pauses(ctx, d, &snap); yes {
			step, msg = stepFrozen, frozenText(msg)
		}
	}
	if d, err = e.transition(ctx, d, domain.DeploySleeping, step, msg); err != nil {
		return err
	}
	if step == stepFrozen {
		e.sleep.noteFrozen(d, e.startSet(d, &snap)) // before it stands still: when memory is short it is stopped at once
	}
	e.logs(d.ResourceID, d.ID, "system", msg)
	if err := e.syncRoutes(ctx, firstOf(snap.Bindings[KindIngress], "-")); err != nil {
		e.log.Warn("routes before sleeping (the route loop retries)", "deployment", d.ID, "err", err)
	}
	settled := sleep(ctx, setSettle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)))
	if !settled && step == stepFrozen {
		return ctx.Err() // the next look stops it (CheckFrozen)
	} else if !settled {
		return e.runsOn(ctx, d, &snap, ctx.Err())
	}
	// Finished also when whoever asked goes away now: half of it would be stopped. Only Kild's own end cuts it off.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	if e.ctx != nil {
		defer context.AfterFunc(e.ctx, cancel)()
	}
	e.rememberNodes(ctx, d)
	if step == stepFrozen {
		err := e.freeze(ctx, d, &snap)
		if err != nil {
			err = e.settleLocked(ctx, d.ID, connectMsg(err))
		}
		if err != nil && ctx.Err() == nil {
			return e.runsOn(ctx, d, &snap, err)
		}
		return err
	}
	if err := e.stopWorkloads(ctx, d, &snap, nil); err != nil {
		return e.runsOn(ctx, d, &snap, err)
	}
	if stops != "" {
		e.logs(d.ResourceID, d.ID, "system", stoppedInstead+stops)
	}
	return nil
}

// runsOn is for a deployment whose sleep failed because of why. When it did not stop,
// it is active again: it takes requests and can be asked again, and a replica that is
// gone is started again (supervise). No error: it sleeps. All of it ended or is about
// to and only cleaning up failed, or a part did, which would count as crashed when it
// were active; the next wake puts that right. The caller has its sleep lock.
func (e *Engine) runsOn(ctx context.Context, d *domain.Deployment, snap *Snapshot, why error) error {
	left := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx)
	var after afterStopError
	asleep := errors.As(why, &after)
	if c, err := e.comps.Container(snap.Bindings[KindContainer]); err == nil && !asleep {
		limit, cancel := context.WithTimeout(ctx, SetAskTimeout.Get(e.cfg, config.Instance)) // it may hang, and what follows must not fail for that
		defer cancel()
		res, err := c.List(limit, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
		if err == nil {
			ws := slices.DeleteFunc(res.Msg.Workloads, Silent)
			asleep = len(ws) == 0 || slices.ContainsFunc(ws, func(w *containerv1.Workload) bool { return ending(w) || w.PausedAtMs != 0 })
		}
	}
	if asleep {
		e.log.Warn("a service sleeps, but what is left of it could not be stopped or cleaned up", "deployment", d.ID, "service", resName(snap), "err", why)
		return nil
	}
	msg := "Running. It could not be put to sleep, since its container component did not stop it: " + connectMsg(why) + ". Check that component (Components, or kild doctor)"
	if left {
		msg = "Running. It was not put to sleep, since whoever asked for that no longer waited, or Kild was stopped. Ask again"
	}
	if _, err := e.transition(ctx, d, domain.DeployActive, "", msg); err != nil {
		e.log.Warn("a service runs on, but is shown as asleep", "deployment", d.ID, "err", err)
		return why
	}
	e.sleep.dropFrozen(d.ID)
	e.logs(d.ResourceID, d.ID, "system", msg)
	return why
}

// SleepResource puts a resource's running deployment to sleep now (Sleep now).
func (e *Engine) SleepResource(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	if err := e.releaseStop(ctx, envID, resID, "the service was put to sleep"); err != nil { // the old version sleeps, the new one stops
		return nil, err
	}
	d, err := e.serving(ctx, envID, resID, domain.DeployActive)
	if err != nil {
		return nil, err
	}
	if snap := ReadSnapshot(d); specOf(snap.Resource).Config.CronSchedule != "" {
		return nil, fmt.Errorf("%w: a cron service has no process to put to sleep; it runs only on its schedule", store.ErrInvalid)
	}
	if err := e.Sleep(ctx, d, "Sleeping: put to sleep by hand. The next request wakes it"); err != nil {
		return nil, err
	}
	return e.st.GetDeployment(ctx, d.ID)
}

// WakeResource wakes a resource's sleeping deployment and waits until it serves.
// One that failed to a moment ago answers with the reason (deploy.sleep.retry_after).
func (e *Engine) WakeResource(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	return e.wakeResource(ctx, envID, resID, false)
}

// WakeNow is WakeResource for a person who asks for it: it always tries.
func (e *Engine) WakeNow(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	return e.wakeResource(ctx, envID, resID, true)
}

func (e *Engine) wakeResource(ctx context.Context, envID, resID string, now bool) (*domain.Deployment, error) {
	d, err := e.serving(ctx, envID, resID, domain.DeploySleeping)
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, setWakeTimeout.Get(e.cfg, e.chain(ReadSnapshot(d).ProjectID, envID)))
	defer cancel()
	if err := e.wakeOnce(wctx, d.ID, now); err != nil {
		return nil, err
	}
	return e.st.GetDeployment(ctx, d.ID)
}

func (e *Engine) serving(ctx context.Context, envID, resID string, state domain.DeploymentState) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: []domain.DeploymentState{state}}, store.Page{Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("%w: the service has no %s deployment", store.ErrConflict, state)
	}
	return list.Items[0], nil
}

// wakeTarget is the activator's WakeFunc: wake once, then pick a ready replica.
func (e *Engine) wakeTarget(ctx context.Context, k activator.Key) (string, error) {
	return e.wakeReplica(ctx, k, e.sleep.rr.Add(1), false)
}

// wakeReplica is wakeTarget for one that chooses the replica: the same turn leads to the same one while none comes or goes.
// run: a workflow run asks, which may also reach a version that is out of the routes.
func (e *Engine) wakeReplica(ctx context.Context, k activator.Key, turn uint64, run bool) (_ string, err error) {
	defer func() { // a stranger reads every other error word for word
		if f := (*activator.Failure)(nil); err != nil && !errors.As(err, &f) && !errors.Is(err, ErrStillWaking) {
			err = &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: err}
		}
	}()
	d, err := e.st.GetDeployment(ctx, k.Deployment)
	if err != nil {
		return "", err
	}
	if !run && d.State == domain.DeployDraining && d.Step != stepOverlap { // a router that has old routes
		return "", replaced(d)
	}
	if err := e.wakeAllowed(ctx, d); err != nil { // sleep schedules (wake_guard.go)
		return "", err
	}
	if err := e.wakeOnce(ctx, k.Deployment, false); err != nil {
		return "", err
	}
	if d, err = e.st.GetDeployment(ctx, k.Deployment); err != nil {
		return "", err
	}
	snap := ReadSnapshot(d)
	nid := snap.Bindings[KindNetwork]
	if nid == "" && !snap.Foreign {
		return "", errors.New("the service has no private network address to forward to (no network component bound)")
	}
	var addrs map[string]string
	if !snap.Foreign {
		if addrs, err = e.attachments(ctx, nid); err != nil {
			return "", err
		}
	}
	idx := e.inRotation(d.ID, e.startSet(d, &snap))
	for n := range idx {
		i := idx[int((turn+uint64(n))%uint64(len(idx)))]
		if addr := e.address(&snap, addrs, workloadID(d.ID, i), k.Port); addr != "" {
			return addr, nil
		}
	}
	if d.State == domain.DeployDraining && !Kept(d) { // it slept when it was replaced
		return "", replaced(d)
	}
	return "", errors.New("the service woke but none of its replicas has an address yet")
}
