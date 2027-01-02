package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
)

// Pause when sleeping (pauseWhenSleeping, D466). A service that falls asleep
// keeps its containers: they stand still (frozen), with their memory, their
// address and their open connections, and go on in milliseconds. It is the same
// sleep as in sleep.go, with the same state, events and activator; only its step
// says that something of it is still there. Code and comments here say frozen,
// since Paused is a service that somebody stopped by hand (D128).
//
// Two things follow, and they are what this file is about:
//
//   - The kernel goes on taking private traffic for a frozen program, so no
//     activator sees it. CheckFrozen asks the backends every pause_check who is
//     waited for, and wakes those.
//   - What a frozen program has open, a stopped one has not: volumes, files,
//     rules of its network. Whatever takes a sleeping service for a stopped one
//     has it stopped for real first, in settleLocked and nowhere else. The list
//     of those places, and why each is right, is in docs/36, sleeppause.
//
// In doubt it is stopped: that costs a slower wake, the other way round data.
//
// Sources: the freezer of cgroup v2 (docs.kernel.org/admin-guide/cgroup-v2.html),
// Knative's container-freezer, itzg/docker-minecraft-server's autopause.

var (
	setPauseCheck = config.NewDuration("deploy.sleep.pause_check", time.Second,
		config.Desc("Look at paused services", "How often Kild looks whether somebody on the private network waits for a service that is paused while it sleeps."),
		config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced())
	setPauseQuiet = config.NewDuration("deploy.sleep.pause_quiet", 10*time.Second,
		config.Desc("Quiet before a pause", "A service is paused once nothing came or went for this long on the connections others have to it, and for a tenth of this on its own. If it is not that quiet within twice this time, it is stopped instead."),
		config.UnitOf("ms"), config.Range(100, 600_000), scoped, config.IsAdvanced())
	setPauseMax = config.NewDuration("deploy.sleep.pause_max", 0,
		config.Desc("Longest pause", "A sleeping service that is paused for longer than this is stopped, which gives its memory back. 0: no limit."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000), scoped)
	setPauseReady = config.NewDuration("deploy.sleep.pause_ready", 10*time.Second,
		config.Desc("Ready after a pause", "A service that was paused and is not ready this long after it goes on is started anew."),
		config.UnitOf("ms"), config.Range(100, 600_000), scoped, config.IsAdvanced())
)

const (
	stepFrozen = "frozen" // of a Sleeping deployment: its containers are paused, or about to be
	msgAsleep  = "Sleeping"
	msgFrozen  = "Asleep, paused"

	stoppedInstead = "Stopped instead of paused: " // a log line; why comes after it
)

// Frozen reports whether a deployment sleeps with its containers paused.
func Frozen(d *domain.Deployment) bool {
	return d != nil && d.State == domain.DeploySleeping && d.Step == stepFrozen
}

// FrozenService is a sleeping service whose containers are paused.
type FrozenService struct {
	ProjectID, EnvironmentID, ResourceID, DeploymentID string

	Since time.Time // when it was paused

	backend  string   // the container component it is bound to
	replicas []int    // their indexes
	volumes  []string // resource ids
}

// FrozenServices names the services that are paused now, the longest paused first.
func (e *Engine) FrozenServices() []FrozenService {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	return slices.SortedFunc(maps.Values(e.sleep.frozen), func(a, b FrozenService) int {
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return strings.Compare(a.DeploymentID, b.DeploymentID)
	})
}

func (s *sleepState) noteFrozen(d *domain.Deployment, set []int) {
	snap := ReadSnapshot(d)
	f := FrozenService{ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, DeploymentID: d.ID,
		Since: d.UpdatedAt, backend: snap.Bindings[KindContainer], replicas: set}
	for _, m := range snap.Volumes {
		f.volumes = append(f.volumes, m.VolumeID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen == nil {
		s.frozen = map[string]FrozenService{}
	}
	s.frozen[d.ID] = f
}

func (s *sleepState) isFrozen(depID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, yes := s.frozen[depID]
	return yes
}

// hurry counts who waits for a deployment's lock to stop or change it: a freeze that waits for its rest gives up,
// and nobody takes memory from it any more.
func (s *sleepState) hurry(depID string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > 0 {
		s.endStepsLocked(depID)
	}
	if s.hurried == nil {
		s.hurried = map[string]int{}
	}
	if s.hurried[depID] += n; s.hurried[depID] <= 0 {
		delete(s.hurried, depID)
	}
}

func (s *sleepState) isHurried(depID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hurried[depID] > 0
}

func (s *sleepState) dropFrozen(depID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endStepsLocked(depID)
	delete(s.frozen, depID)
}

// ---- falling asleep ----

// PauseWhenSleeping reports whether a service's settings ask for it.
func PauseWhenSleeping(r *domain.Resource) bool {
	return r != nil && specOf(r).Config.PauseWhenSleeping
}

// pauses reports whether d is to be paused when it falls asleep now, and why
// not although its settings ask for it. The setting is read as it is now, not
// as it was deployed: a change of it restarts nothing.
func (e *Engine) pauses(ctx context.Context, d *domain.Deployment, snap *Snapshot) (yes bool, why string) {
	if isolate(snap) {
		return false, ""
	}
	if !e.PausesNow(ctx, d) {
		return false, ""
	}
	if e.gpuOf(snap).Count > 0 {
		return false, noPauseGPU
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return false, connectMsg(err)
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return false, connectMsg(err)
	}
	caps := res.Msg.GetCapabilities()
	return caps.GetPause(), cmp.Or(caps.GetPauseReason(), "its container backend cannot pause it")
}

// frozenText is what a deployment says that is paused instead of stopped.
func frozenText(msg string) string {
	if rest, ok := strings.CutPrefix(msg, msgAsleep); ok {
		return msgFrozen + rest
	}
	return msgFrozen + ": " + lowerFirst(msg)
}

// freeze pauses all replicas of d. Its error says why it is stopped after all.
// The caller has d's sleep lock and has taken it out of the routes.
func (e *Engine) freeze(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	quiet, every := setPauseQuiet.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)), setPauseCheck.Get(e.cfg, config.Instance)
	needed := func() bool { return e.Waking(d.ID) || e.sleep.isHurried(d.ID) } // somebody waits for our lock
	for end := time.Now().Add(2 * quiet); !needed(); {
		err := e.freezeOnce(ctx, d, snap, quiet)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || time.Now().After(end) {
			return err
		}
		for next := time.Now().Add(every); time.Now().Before(next) && !needed(); {
			if !sleep(ctx, min(every, 50*time.Millisecond)) {
				return err
			}
		}
	}
	return nil // a wake finds it running, and whoever stops or changes it does so itself
}

// freezeOnce pauses all replicas or none: half a service would keep half of its callers waiting.
func (e *Engine) freezeOnce(ctx context.Context, d *domain.Deployment, snap *Snapshot, quiet time.Duration) error {
	c, ws, err := e.allRunning(ctx, d, snap)
	if err != nil {
		return err
	}
	for i, w := range ws {
		_, err := c.Pause(ctx, connect.NewRequest(&containerv1.PauseRequest{Handle: w.Handle, QuietMs: uint32(quiet.Milliseconds())})) //nolint:gosec // bounded by the setting's range
		if err == nil {
			continue
		}
		for _, w := range ws[:i] {
			if _, uerr := c.Unpause(context.WithoutCancel(ctx), connect.NewRequest(&containerv1.UnpauseRequest{Handle: w.Handle})); uerr != nil {
				return fmt.Errorf("%s, and %s", connectMsg(err), connectMsg(uerr)) // no code: it is stopped now
			}
		}
		return err
	}
	return nil
}

// allRunning lists d's replicas; an error unless every one of them runs.
func (e *Engine) allRunning(ctx context.Context, d *domain.Deployment, snap *Snapshot) (containerv1connect.ContainerServiceClient, []*containerv1.Workload, error) {
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return nil, nil, err
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
	if err != nil {
		return nil, nil, err
	}
	ws := slices.DeleteFunc(res.Msg.Workloads, func(w *containerv1.Workload) bool { return w.Spec.GetLabels()[LabelCron] != "" })
	for _, w := range ws {
		if w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
			return nil, nil, fmt.Errorf("%s does not run", lowerFirst(replicaName(w)))
		}
	}
	if n := len(e.startSet(d, snap)); len(ws) != n {
		return nil, nil, fmt.Errorf("%d of its %d replicas are there", len(ws), n)
	}
	return c, ws, nil
}

// ---- waking up ----

// unfreeze lets d go on where it was, and returns once it is ready. An error:
// start it anew. The caller has d's sleep lock, and d says that it wakes up.
func (e *Engine) unfreeze(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	if e.heldVolume(d.EnvironmentID, snap.Volumes) {
		return errors.New("its volume is being moved")
	}
	back := uint64(setMoveBack.Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the range
	swapped := make(chan uint64, 1)
	go func() { swapped <- e.inSwapOf(ctx, d.ID, snap.Bindings[KindContainer]) }() // beside it: right after a start of Kild it has to ask
	var c containerv1connect.ContainerServiceClient
	var ws []*containerv1.Workload
	if err := retryUnavailable(ctx, e.retry(snap), func() (err error) { // its processes are there: worth a wait for a component that restarts. A machine that is away counts as gone (allRunning)
		if c, ws, err = e.allRunning(ctx, d, snap); err != nil {
			return err
		}
		if nid := snap.Bindings[KindNetwork]; nid != "" {
			addrs, err := e.attachments(ctx, nid)
			if err != nil {
				return err
			}
			for _, w := range ws {
				if addrs[w.WorkloadId] == "" {
					return fmt.Errorf("%s lost its place on the private network", lowerFirst(replicaName(w)))
				}
			}
		}
		for _, w := range ws {
			if _, err := c.Unpause(ctx, connect.NewRequest(&containerv1.UnpauseRequest{Handle: w.Handle, ReadAhead: back})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if out := <-swapped; out > 0 {
		e.logs(d.ResourceID, d.ID, "system", "Goes on, and gets "+hostmem.Size(out)+" of its memory back from swap")
		snap.back = e.comesBack(out)
		defer func() { snap.back = 0 }() // a start from nothing has none
	}
	limit := setPauseReady.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)) + snap.back
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	to, msg, err := e.waitReady(rctx, c, d, snap, e.startSet(d, snap))
	switch {
	case ctx.Err() == nil && rctx.Err() != nil:
		return fmt.Errorf("it was not ready %s after it went on (deploy.sleep.pause_ready)", limit)
	case err != nil:
		return err
	case to != domain.DeployActive:
		return errors.New(msg)
	}
	return nil
}

// Thaw wakes a frozen deployment for something that reaches into its
// containers, where nothing answers now, and returns it as it is then. Any
// other is returned as it is.
func (e *Engine) Thaw(ctx context.Context, d *domain.Deployment) (*domain.Deployment, error) {
	if !Frozen(d) && (d.State != domain.DeploySleeping || !e.Waking(d.ID) || !e.sleep.isFrozen(d.ID)) { // one that somebody else wakes now is waited for
		return d, nil
	}
	ctx, cancel := context.WithTimeout(ctx, setWakeTimeout.Get(e.cfg, e.chain(ReadSnapshot(d).ProjectID, d.EnvironmentID)))
	defer cancel()
	if err := e.wakeOnce(ctx, d.ID, true); err != nil {
		return nil, err
	}
	return e.st.GetDeployment(ctx, d.ID)
}

// PausesNow reports whether d's settings ask, as they are now, for a pause when it sleeps.
func (e *Engine) PausesNow(ctx context.Context, d *domain.Deployment) bool {
	rev, err := e.st.GetRevision(ctx, d.EnvironmentID, 0)
	return err == nil && rev.Document != nil && PauseWhenSleeping(rev.Document.Resources[d.ResourceID])
}

// ThawWhile is Thaw for a backup, which lasts as long as ctx does. Nothing puts
// d to sleep before that is over, since a dump would be stopped with it. after
// is called when the last backup in it is over, if one of them woke it.
func (e *Engine) ThawWhile(ctx context.Context, d *domain.Deployment, after func(context.Context, *domain.Deployment)) (*domain.Deployment, error) {
	if !e.PausesNow(ctx, d) {
		return e.Thaw(ctx, d)
	}
	done := e.Busy(d.ID)
	context.AfterFunc(ctx, func() {
		if done(); !e.IsBusy(d.ID) && e.sleep.woken(d.ID, false) {
			after(store.WithActor(context.WithoutCancel(ctx), "system"), d)
		}
	})
	cur, err := e.st.GetDeployment(ctx, d.ID) // the backup before this one may have let it sleep on just now
	if err != nil {
		return nil, err
	}
	if Frozen(cur) {
		e.sleep.woken(d.ID, true)
	}
	return e.Thaw(ctx, cur)
}

// woken notes that a backup woke a deployment, or forgets it; it returns what was noted before.
func (s *sleepState) woken(depID string, by bool) (before bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before = s.byBackup[depID]
	delete(s.byBackup, depID)
	if by {
		if s.byBackup == nil {
			s.byBackup = map[string]bool{}
		}
		s.byBackup[depID] = true
	}
	return before
}

// ---- stopping it for real ----

// settleLocked stops a frozen deployment for real; it sleeps on, and its next
// wake is a normal start. Every other sleeping one is left as it is. The caller
// has its sleep lock.
//
// This is the one place where the pause of a service ends without the service
// going on. (One that is replaced, paused by hand or deleted is no sleeper any
// more, and ends in stopWorkloads as ever; a backend lets a container go on
// before it tells it to stop.)
func (e *Engine) settleLocked(ctx context.Context, depID, why string) error {
	d, err := e.st.GetDeployment(ctx, depID)
	if err != nil && !isNotFound(err) {
		return err
	}
	if err != nil || d.State != domain.DeploySleeping || d.Step == "" { // stepWaking: a server stopped while it woke up
		e.sleep.dropFrozen(depID)
		return nil
	}
	snap := ReadSnapshot(d)
	e.rememberNodes(ctx, d)
	if err := e.stopWorkloads(ctx, d, &snap, nil); err != nil {
		return fmt.Errorf("stop %s, which is paused while it sleeps: %w", resName(&snap), err)
	}
	msg := "Sleeping. The next request wakes it"
	if rest, ok := strings.CutPrefix(d.Message, msgFrozen); ok {
		msg = msgAsleep + rest
	} else if strings.HasPrefix(d.Message, msgNotAwake) {
		msg = d.Message // why its last wake failed
	}
	if _, err := e.setStep(ctx, d, "", msg); err != nil { // last: a server that stops before this does it all again
		return err
	}
	e.routes.request() // its UDP ports lead nowhere now
	e.logs(d.ResourceID, d.ID, "system", stoppedInstead+why)
	return nil
}

// settleFrozen is settleLocked for who can wait: store.ErrConflict when the deployment just falls asleep or wakes up.
func (e *Engine) settleFrozen(ctx context.Context, depID, why string) error {
	l := e.sleep.lock(depID)
	if !l.TryLock() {
		return fmt.Errorf("%w: it is just falling asleep or waking up", store.ErrConflict)
	}
	defer l.Unlock()
	return e.settleLocked(ctx, depID, why)
}

// settleSoon is settleFrozen for who looks again later, or need not know: stopping can take a while.
func (e *Engine) settleSoon(depID, why string) {
	ctx := e.ctx
	if ctx == nil || ctx.Err() != nil {
		return // the next server does it
	}
	e.wg.Go(func() {
		if err := e.settleFrozen(store.WithActor(ctx, "system"), depID, why); err != nil && !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
			e.log.Warn("a paused service could not be stopped (tried again soon)", "deployment", depID, "why", why, "err", err)
		}
	})
}

// freeVolumes stops another service that is paused with one of d's volumes: it would still write to them as it ends.
func (e *Engine) freeVolumes(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	for _, f := range e.FrozenServices() {
		if f.DeploymentID == d.ID || f.EnvironmentID != d.EnvironmentID || !slices.ContainsFunc(snap.Volumes, func(m Mount) bool { return slices.Contains(f.volumes, m.VolumeID) }) {
			continue
		}
		unlock, err := e.lockAwake(ctx, f.DeploymentID)
		if err != nil {
			return err
		}
		err = e.settleLocked(ctx, f.DeploymentID, "its volume goes to "+resName(snap))
		unlock()
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
	}
	return nil
}

// ---- looking after them ----

func (e *Engine) frozenLoop(ctx context.Context) {
	ctx = store.WithActor(ctx, "system")
	for next := time.Now(); ; {
		if now := time.Now(); !now.Before(next) {
			next = now.Add(setSleepCheck.Get(e.cfg, config.Instance))
			if err := e.reviewFrozen(ctx); err != nil && ctx.Err() == nil {
				e.log.Warn("looking for paused services (tried again soon)", "err", err)
			}
		}
		e.CheckFrozen(ctx)
		if !sleep(ctx, setPauseCheck.Get(e.cfg, config.Instance)) {
			return
		}
	}
}

// loadFrozen notes every frozen deployment there is.
func (e *Engine) loadFrozen(ctx context.Context) error {
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeploySleeping}}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			if Frozen(d) {
				snap := ReadSnapshot(d)
				e.sleep.noteFrozen(d, e.startSet(d, &snap)) // one that wakes up right now is dropped again by the next look at it
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

// reviewFrozen stops those whose setting is off now.
func (e *Engine) reviewFrozen(ctx context.Context) error {
	if err := e.loadFrozen(ctx); err != nil {
		return err
	}
	all := e.FrozenServices()
	var envs []string
	for _, f := range all {
		if !slices.Contains(envs, f.EnvironmentID) {
			envs = append(envs, f.EnvironmentID)
		}
	}
	if len(envs) == 0 {
		return nil
	}
	heads, err := e.st.HeadDocuments(ctx, envs)
	if err != nil {
		return err
	}
	for _, f := range all {
		if rev := heads[f.EnvironmentID]; rev != nil && rev.Document != nil && !PauseWhenSleeping(rev.Document.Resources[f.ResourceID]) {
			e.settleSoon(f.DeploymentID, "Pause when sleeping is off")
		}
	}
	return nil
}

// CheckFrozen looks once at every frozen service (exported for tests): one that
// somebody waits for is woken, one that is not as it was left is stopped or
// paused again. It asks each backend of each machine once, and nobody when
// nothing is frozen.
func (e *Engine) CheckFrozen(ctx context.Context) {
	all := slices.DeleteFunc(e.FrozenServices(), func(f FrozenService) bool { // one that is just being paused does not stand still yet in what is listed now
		l := e.sleep.lock(f.DeploymentID)
		free := l.TryLock()
		if free {
			l.Unlock()
		}
		return !free
	})
	if len(all) == 0 {
		return
	}
	type place struct{ node, instance string }
	places := map[place]bool{}
	of := map[string][]place{}
	for _, f := range all {
		for _, i := range f.replicas {
			wid := workloadID(f.DeploymentID, i)
			p := place{e.fleet.Node(wid), e.instanceFor(wid, f.backend)}
			places[p] = true
			of[f.DeploymentID] = append(of[f.DeploymentID], p)
		}
	}
	// A machine that hangs holds up the others for a few looks at most, until the fleet says that it is gone.
	ctx, cancel := context.WithTimeout(ctx, min(SetAskTimeout.Get(e.cfg, config.Instance), 3*setPauseCheck.Get(e.cfg, config.Instance)))
	defer cancel()
	var mu sync.Mutex
	silent := map[place]bool{}
	there := map[string][]*containerv1.Workload{}
	var wg sync.WaitGroup
	for p := range places {
		wg.Go(func() {
			ws, err := e.pausedOn(ctx, p.node, p.instance)
			mu.Lock()
			defer mu.Unlock()
			silent[p] = err != nil
			for _, w := range ws {
				id := w.Spec.GetLabels()[LabelDeployment]
				there[id] = append(there[id], w)
			}
		})
	}
	wg.Wait()
	for _, f := range all {
		if e.Waking(f.DeploymentID) {
			continue
		}
		running, held, wanted := 0, 0, false
		for _, w := range there[f.DeploymentID] {
			wanted = wanted || w.Wanted
			if w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				running++
				if w.PausedAtMs != 0 {
					held++
				}
			}
		}
		most := setPauseMax.Get(e.cfg, e.chain(f.ProjectID, f.EnvironmentID))
		switch {
		case wanted:
			e.wakeFrozen(f.DeploymentID)
		case slices.ContainsFunc(of[f.DeploymentID], func(p place) bool { return silent[p] }):
			// Nobody knows. It is left alone until its machine answers, or it is asked for.
		case running < len(f.replicas):
			e.settleSoon(f.DeploymentID, "a replica of it is gone")
		case held < running:
			e.freezeAgain(f.DeploymentID)
		case most > 0 && time.Since(f.Since) > most:
			e.settleSoon(f.DeploymentID, "it was paused for "+shortDur(most)+" (deploy.sleep.pause_max)")
		}
	}
}

// pausedOn lists what is paused on one machine.
func (e *Engine) pausedOn(ctx context.Context, node, instance string) ([]*containerv1.Workload, error) {
	if node != "" {
		if err := e.fleet.Reach(node); err != nil {
			return nil, err
		}
	}
	c, err := e.comps.Container(instance)
	if err != nil {
		return nil, err
	}
	if f, ok := c.(*fleetContainers); ok {
		c = f.ContainerServiceClient // the server's own alone
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Paused: true, Labels: map[string]string{LabelManaged: "1"}}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Workloads, nil
}

// wakeFrozen wakes a frozen deployment that somebody waits for on the private
// network. Where that must not wake it (sleep hours), it is stopped: a caller
// that finds nobody there knows at once, one that is held would wait for hours.
func (e *Engine) wakeFrozen(depID string) {
	ctx := e.ctx
	if ctx == nil || ctx.Err() != nil {
		return
	}
	e.wg.Go(func() {
		ctx := store.WithActor(ctx, "system")
		d, err := e.st.GetDeployment(ctx, depID)
		if err != nil || !Frozen(d) {
			return // the next look, or it was faster
		}
		if err := e.wakeAllowed(ctx, d); err != nil {
			e.settleSoon(depID, "somebody asks for it, but it may not wake up now: "+err.Error())
			return
		}
		_ = e.wakeOnce(ctx, depID, false) // says itself why it failed
	})
}

// freezeAgain pauses what goes on although its service sleeps, because somebody let it go on by hand.
func (e *Engine) freezeAgain(depID string) {
	ctx := e.ctx
	if ctx == nil || ctx.Err() != nil {
		return
	}
	e.wg.Go(func() {
		l := e.sleep.lock(depID)
		if !l.TryLock() {
			return
		}
		ctx := store.WithActor(ctx, "system")
		d, err := e.st.GetDeployment(ctx, depID)
		if err == nil && Frozen(d) {
			snap := ReadSnapshot(d)
			err = e.freezeOnce(ctx, d, &snap, setPauseQuiet.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)))
		}
		l.Unlock()
		switch {
		case err == nil || ctx.Err() != nil:
		case connect.CodeOf(err) == connect.CodeFailedPrecondition:
			e.wakeFrozen(depID) // it is used
		default:
			e.settleSoon(depID, "it went on by itself, and could not be paused again: "+connectMsg(err))
		}
	})
}

// withFrozen adds the frozen deployments to those that run, for a pass over what is on the network.
func (e *Engine) withFrozen(ctx context.Context, active map[string]*domain.Deployment) map[string]*domain.Deployment {
	var ids []string
	for _, f := range e.FrozenServices() {
		ids = append(ids, f.DeploymentID)
	}
	if len(ids) == 0 {
		return active
	}
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{IDs: ids}, store.Page{Limit: len(ids)})
	if err != nil {
		return active // looked at again in a moment
	}
	all := maps.Clone(active)
	for _, d := range list.Items {
		if Frozen(d) {
			all[d.ID] = d
		}
	}
	return all
}
