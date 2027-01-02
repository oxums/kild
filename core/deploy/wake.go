package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/activator"
	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/router"
	"github.com/oxums/kild/core/router/gate"
	"github.com/oxums/kild/core/store"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	"github.com/oxums/kild/gen/kild/container/v1/containerv1connect"
)

// Waking (D373). One wake per deployment runs at a time, whoever asked for it,
// and it does not end with the request that started it. It says what it does
// now (a machine, the image, the start, the health check) to the page that
// waits (core/activator), and through the deployment's message to the
// dashboard. Every step ends by itself: a machine after machine_wait, the image
// after deploy.start.prepare_timeout or once it makes no progress (the
// backends), the health check after its own timeout.
//
// A wake that could not start anything leaves the service asleep with the
// reason, so the next request tries again, after retry_after; one whose process
// exits or never gets healthy is Crashed, as after a deploy. A server that
// restarts in the middle picks the wake up again (resumeWakes).
//
// Sources: Knative's activator and its fast probes while a revision starts
// (https://knative.dev/docs/serving/request-flow,
// https://knative.dev/docs/serving/services/configure-probing) and, for waits
// that must say something, https://www.nngroup.com/articles/progress-indicators.

var (
	setPageAfter = config.NewDuration("deploy.sleep.page_after", 5*time.Second,
		config.Desc("Starting page after", "A browser that opens a sleeping service waits this long for it. Then it gets a page that says what the start waits for and loads again by itself (every router.pages.deploying_retry seconds) until the service answers. API calls, forms and assets are held for deploy.sleep.wake_timeout instead."),
		config.UnitOf("ms"), config.Range(0, 60_000), scoped)
	setMachineWait = config.NewDuration("deploy.sleep.machine_wait", 10*time.Minute,
		config.Desc("Wait for a machine", "How long waking a service waits for a machine that can run it (one with room, or the one its volume is on) before it gives up; the next request tries again."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scoped, config.IsAdvanced())
	setListenWait = config.NewDuration("deploy.sleep.listen_wait", 10*time.Second,
		config.Desc("Wait for the port", "A woken service without a health check gets its requests once it listens on its port, or after this long."),
		config.UnitOf("ms"), config.Range(0, 600_000), scoped, config.IsAdvanced())
	setWakeAgain = config.NewDuration("deploy.sleep.retry_after", 30*time.Second,
		config.Desc("Try again after", "After a wake failed, requests get its reason for this long instead of starting it over and over. Start in the dashboard does not wait."),
		config.UnitOf("ms"), config.Range(10_000, 3_600_000), scoped, config.IsAdvanced()) // at least until a page that waits has seen it
)

// WakePage is the page a sleeping service's visitor gets and the seconds until it
// loads again (core/router/edge: the service's own, the project's or Kild's). nil: Kild's.
var WakePage func(ctx context.Context, projectID, envID, resID, name string, p activator.Page) (string, int)

// WakeLink is the address of a deployment's logs for a person whom the router
// signed in (core/api); "" for anybody without access to the service.
var WakeLink func(ctx context.Context, userID, projectID, envID, resID, depID string) string

// stepWaking marks a sleeping deployment that is being woken: a server that
// starts goes on with it.
const (
	stepWaking  = "waking"
	msgWaking   = "Waking up: "
	msgNotAwake = "Could not wake up: "
	recordWakes = "deploy.wakes"
	keptWakes   = 10
)

var errWakeStopped = errors.New("the wake was stopped")

// errServerStops ends the waiting, not the wake: the server that starts goes on
// with it, so a page that waits stays and loads again ("gone").
var errServerStops = &activator.Failure{Reason: "gone", Visitor: "The server is restarting.", Err: errors.New("the server is restarting; retry in a few seconds")}

// ErrStillWaking: the caller waited long enough; the wake goes on.
var ErrStillWaking = errors.New("still starting")

type wakeCall struct {
	done   chan struct{}
	err    error
	st     activator.Status // under sleepState.mu
	cancel context.CancelCauseFunc
	pulled bool // the image was not on the machine
	thawed bool // it was paused and went on (frozen.go)
}

type wakeFailure struct {
	f     *activator.Failure
	until time.Time
}

// wakes is what is remembered about a service's sleep between its wakes.
type wakes struct {
	Took  []int64  `json:"took,omitempty"`  // ms, the last ones that found their image; newest last
	Nodes []string `json:"nodes,omitempty"` // the machines it slept on, which have its image
}

func (e *Engine) wakesOf(ctx context.Context, resID string) (w wakes) {
	if r, err := e.st.GetRecord(ctx, recordWakes, resID); err == nil {
		_ = json.Unmarshal(r.Data, &w)
	}
	return w
}

func (e *Engine) saveWakes(ctx context.Context, envID, resID string, change func(*wakes)) {
	w := e.wakesOf(ctx, resID)
	change(&w)
	raw, _ := json.Marshal(w)
	if err := e.st.PutRecord(ctx, &store.Record{Kind: recordWakes, ID: resID, Scope: "environment", ScopeID: envID, Data: raw}); err != nil && ctx.Err() == nil {
		e.log.Warn("remember how long a wake takes", "resource", resID, "err", err)
	}
}

// nodesOf are the machines a deployment's replicas are on.
func (e *Engine) nodesOf(depID string) (on []string) {
	for _, r := range e.fleet.Book.Of(depID) {
		if r.Node != "" && !slices.Contains(on, r.Node) { // "": it waits for one
			on = append(on, r.Node)
		}
	}
	return on
}

// rememberNodes keeps where a service's image is while nothing of it runs, for
// its next start (imageNodes) and for the prunes (NeededImages).
func (e *Engine) rememberNodes(ctx context.Context, d *domain.Deployment) {
	if !e.fleet.On() {
		return
	}
	if on := e.nodesOf(d.ID); len(on) > 0 {
		e.saveWakes(ctx, d.EnvironmentID, wakesKey(d), func(w *wakes) { w.Nodes = on })
	}
}

// wakesKey is where that is written down: an old version has an entry of its own (hold.go).
func wakesKey(d *domain.Deployment) string {
	if d.State == domain.DeployDraining {
		return d.ID
	}
	return d.ResourceID
}

// usual is the median, which one slow start does not move.
func (w wakes) usual() time.Duration {
	if len(w.Took) == 0 {
		return 0
	}
	s := slices.Sorted(slices.Values(w.Took))
	return time.Duration(s[len(s)/2]) * time.Millisecond
}

// ---- who waits ----

// wakeStatus is the activator's Status.
func (e *Engine) wakeStatus(k activator.Key) activator.Status {
	s := &e.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	if call := s.waking[k.Deployment]; call != nil {
		return call.st
	}
	return activator.Status{}
}

// Waking reports whether a sleeping deployment is being woken now.
func (e *Engine) Waking(depID string) bool {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	return e.sleep.waking[depID] != nil
}

// wakeOnce wakes a deployment, one wake for all callers. Each caller waits up to
// its own deadline; the wake goes on. now: a person asked, so a wake that
// failed a moment ago is tried again at once.
func (e *Engine) wakeOnce(ctx context.Context, depID string, now bool) error {
	s := &e.sleep
	s.mu.Lock()
	call := s.waking[depID]
	begins := call == nil
	if begins {
		if x, ok := s.failed[depID]; ok && !now && time.Now().Before(x.until) {
			s.mu.Unlock()
			f := *x.f
			f.Again = time.Until(x.until)
			return &f
		}
		run := e.ctx
		if run == nil {
			run = context.Background()
		}
		if run.Err() != nil {
			s.mu.Unlock()
			return errServerStops
		}
		by := "system"
		if now {
			by = cmp.Or(store.Actor(ctx), by)
		}
		run, cancel := context.WithCancelCause(store.WithActor(run, by))
		call = &wakeCall{done: make(chan struct{}), cancel: cancel, st: activator.Status{Step: activator.StepStart, Began: time.Now()}}
		if s.waking == nil {
			s.waking = map[string]*wakeCall{}
		}
		s.waking[depID] = call
		if f, ok := s.frozen[depID]; ok {
			s.woke(f)
		}
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer cancel(nil)
			e.runWake(run, depID, call)
		}()
	}
	s.mu.Unlock()
	if begins {
		e.endMoves(depID)
	}
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		s.mu.Lock()
		st := call.st
		s.mu.Unlock()
		return fmt.Errorf("%w after %s (%s)", ErrStillWaking, time.Since(st.Began).Round(time.Second), stepText(st))
	}
}

func (e *Engine) runWake(ctx context.Context, depID string, call *wakeCall) {
	d, err := e.wake(ctx, depID, call)
	took := time.Since(call.st.Began)
	s := &e.sleep
	s.mu.Lock()
	delete(s.waking, depID)
	for id, x := range s.failed {
		if time.Now().After(x.until) {
			delete(s.failed, id)
		}
	}
	var f *activator.Failure
	if errors.As(err, &f) && f.Again > 0 {
		if s.failed == nil {
			s.failed = map[string]wakeFailure{}
		}
		s.failed[depID] = wakeFailure{f, time.Now().Add(f.Again)}
	} else {
		delete(s.failed, depID)
	}
	call.err = err
	s.mu.Unlock()
	close(call.done)
	if err == nil && d != nil && !call.pulled && !call.thawed { // after the answer: nobody waits for this
		e.saveWakes(ctx, d.EnvironmentID, d.ResourceID, func(w *wakes) {
			w.Took = append(w.Took, took.Milliseconds())
			w.Took = w.Took[max(0, len(w.Took)-keptWakes):]
		})
	}
}

// stopWake ends a wake whose deployment is being paused, replaced or removed.
func (e *Engine) stopWake(ctx context.Context, depID string) {
	e.sleep.mu.Lock()
	call := e.sleep.waking[depID]
	e.sleep.mu.Unlock()
	if call == nil {
		return
	}
	call.cancel(errWakeStopped)
	select {
	case <-call.done:
	case <-ctx.Done():
	}
}

// lockAwake takes a deployment's sleep lock, ending a wake that holds it.
func (e *Engine) lockAwake(ctx context.Context, depID string) (unlock func(), err error) {
	l := e.sleep.lock(depID)
	e.sleep.hurry(depID, 1)
	defer e.sleep.hurry(depID, -1)
	for !l.TryLock() {
		e.stopWake(ctx, depID)
		if l.TryLock() { // before the next request wakes it again
			break
		}
		if !sleep(ctx, 20*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
	return l.Unlock, nil
}

// resumeWakes goes on with the wakes a restart of the server cut off.
func (e *Engine) resumeWakes(ctx context.Context) {
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeploySleeping}}, page)
		if err != nil {
			if ctx.Err() == nil {
				e.log.Warn("looking for wakes to go on with", "err", err)
			}
			return
		}
		for _, d := range list.Items {
			if d.Step == stepWaking || strings.HasPrefix(d.Message, msgWaking) { // the message: from before there was the step
				e.logs(d.ResourceID, d.ID, "system", logmark.Step("Kild restarted while it was waking up: going on"))
				e.wg.Add(1)
				go func() { defer e.wg.Done(); _ = e.wakeOnce(ctx, d.ID, true) }()
			}
		}
		if list.Next == "" {
			return
		}
		page.After = list.Next
	}
}

// ---- the wake ----

// stepText is a step in words, for messages and logs.
func stepText(st activator.Status) string {
	switch st.Step {
	case activator.StepMachine:
		return "waiting for a machine that can run it"
	case activator.StepPull:
		if st.TotalBytes > 0 {
			return fmt.Sprintf("pulling its image, %s of %s", humanize.Bytes(st.DoneBytes), humanize.Bytes(st.TotalBytes))
		}
		return "pulling its image"
	case activator.StepHealth:
		return "waiting for its health check"
	}
	return "starting"
}

// wakeStep says what the wake of d does now; nothing when d is not being woken.
func (e *Engine) wakeStep(ctx context.Context, d *domain.Deployment, step string, done, total uint64) {
	s := &e.sleep
	s.mu.Lock()
	call := s.waking[d.ID]
	if call == nil || call.st.Step == step && call.st.DoneBytes == done && call.st.TotalBytes == total {
		s.mu.Unlock()
		return
	}
	moved := call.st.Step != step
	call.st.Step, call.st.DoneBytes, call.st.TotalBytes = step, done, total
	call.pulled = call.pulled || step == activator.StepPull
	s.mu.Unlock()
	if moved {
		e.wakeMessage(ctx, d, stepWaking, msgWaking+stepText(activator.Status{Step: step}))
	}
}

// wakeMessage changes what a sleeping deployment says.
func (e *Engine) wakeMessage(ctx context.Context, d *domain.Deployment, step, msg string) {
	said := false
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		said = false
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil || cur.State != domain.DeploySleeping && !Kept(cur) {
			return err // paused or replaced meanwhile: that says more
		}
		said, *d = true, *cur
		return e.setStepTx(ctx, tx, d, step, msg)
	})
	if err != nil && ctx.Err() == nil {
		e.log.Warn("say how far a wake is", "deployment", d.ID, "err", err)
	}
	if err == nil && said && Frozen(d) { // it still stands still, and when Kild restarted during this wake nobody knows that yet
		snap := ReadSnapshot(d)
		e.sleep.noteFrozen(d, e.startSet(d, &snap))
	}
}

// replaced says that a deployment is not the one to ask any more.
func replaced(d *domain.Deployment) *activator.Failure {
	return &activator.Failure{Reason: "gone", Visitor: "It is being replaced or was stopped just now.",
		Err: fmt.Errorf("its deployment is %s now (replaced or removed); retry to reach the current one", d.State)}
}

// wake starts a sleeping deployment's replicas from its snapshot and moves it
// back to Active. An old version that is kept for its workflow runs (hold.go)
// gets one replica and stays out of the routes: it is awake for them alone.
func (e *Engine) wake(ctx context.Context, depID string, call *wakeCall) (*domain.Deployment, error) {
	l := e.sleep.lock(depID)
	l.Lock()
	defer l.Unlock()
	d, err := e.st.GetDeployment(ctx, depID)
	if err != nil {
		return nil, err
	}
	kept := Kept(d)
	switch {
	case d.State == domain.DeployActive, d.State == domain.DeployDraining && (d.Step == stepOverlap || d.Step == stepFinishing || d.Step == stepAwake):
		return nil, nil // it runs
	case d.State != domain.DeploySleeping && !kept:
		return nil, replaced(d)
	}
	snap := ReadSnapshot(d)
	why := "Waking up: traffic arrived while it slept"
	if kept {
		if f := e.takeTurn(d, &snap); f != nil {
			return nil, f
		}
		if stop, err := e.down(ctx, d.EnvironmentID, d.ResourceID); err != nil || stop != nil { // paused or stopped since it was asked for (restOld)
			e.sleep.forget(d.ID)
			if err != nil {
				return nil, err
			}
			return nil, stop
		}
		why = "Waking up: a run of its workflows goes on in this version"
	}
	usual := e.wakesOf(ctx, d.ResourceID).usual()
	e.sleep.mu.Lock()
	call.st.Usual = usual
	e.sleep.mu.Unlock()
	failedBefore, frozen := strings.HasPrefix(d.Message, msgNotAwake), Frozen(d)
	stood := frozen || !kept && d.Step == stepWaking && e.PausesNow(ctx, d) // before Kild restarted, perhaps
	e.sleep.touch(d.ID)
	if frozen { // its processes are there: what is left is that they answer
		e.wakeStep(ctx, d, activator.StepHealth, 0, 0)
	} else {
		e.wakeMessage(ctx, d, stepWaking, msgWaking+stepText(activator.Status{}))
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(why))

	// Each step ends by itself; this is for a component that never answers.
	c := e.chain(snap.ProjectID, d.EnvironmentID)
	most := setMachineWait.Get(e.cfg, c) + setPrepareTimeout.Get(e.cfg, c) + e.healthTimeout(&snap) + setListenWait.Get(e.cfg, c) + time.Minute
	sctx, cancel := context.WithTimeout(ctx, most)
	var f *activator.Failure
	if frozen {
		err = e.unfreeze(sctx, d, &snap)
		if call.thawed = err == nil; err != nil && sctx.Err() == nil {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("It could not go on where it was paused: "+connectMsg(err)+". Starting it anew"))
			if err := e.stopWorkloads(sctx, d, &snap, nil); err != nil {
				f = &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: errors.New(connectMsg(err))}
			}
		}
	}
	if !frozen && !isolate(&snap) && !isVM(&snap) { // what a sleep that was cut off left behind has ended: it would be found as it is, and count as crashed
		if err := retryUnavailable(sctx, e.retry(&snap), func() error {
			return e.stopWorkloads(sctx, d, &snap, func(w *containerv1.Workload) bool { return !ending(w) })
		}); err != nil {
			f = &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: errors.New(connectMsg(err))}
		}
	}
	if f == nil && !call.thawed {
		f = e.start(sctx, d, &snap)
	}
	cancel()
	if f != nil && errors.Is(sctx.Err(), context.DeadlineExceeded) {
		st := e.wakeStatus(activator.Key{Deployment: d.ID})
		f = &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: fmt.Errorf("it was not up after %s and got no further than %s. Check the container component on its machine (Components, or kild doctor), then wake it again", most, stepText(st))}
	}
	switch {
	case f == nil:
	case context.Cause(ctx) == errWakeStopped: //nolint:errorlint // set by stopWake as it is
		if ctx := context.WithoutCancel(ctx); kept {
			if err := e.rest(ctx, d, &snap, "Stopped while it woke up"); err != nil {
				e.log.Warn("an old version could not be put to rest (tried again soon)", "deployment", d.ID, "err", err)
			}
		} else {
			step, msg := "", "Sleeping. The next request wakes it" // in case nothing replaces it after all
			if !e.cleanup(ctx, d, &snap) && stood {
				step, msg = stepFrozen, msgFrozen+". The next request wakes it"
			}
			e.wakeMessage(ctx, d, step, msg)
		}
		return nil, &activator.Failure{Reason: "gone", Visitor: "It is being replaced or was stopped just now.", Err: errWakeStopped}
	case ctx.Err() != nil: // the server stops: the next one goes on (resumeWakes)
		return nil, errServerStops
	default:
		f.Again = setWakeAgain.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
		step := ""
		if kept { // whatever it was: the version that serves is not this one, so nothing is Crashed
			step = stepHeld
			if err := e.rest(context.WithoutCancel(ctx), d, &snap, logmark.Step("Stopped: it did not start")); err != nil {
				step = stepWaking // something of it may run: the next pass stops it (CheckKept)
			}
		} else {
			e.rememberNodes(ctx, d)
			if !e.cleanup(context.WithoutCancel(ctx), d, &snap) && stood { // also a replica that failed: the next try would find it as it is
				step = stepFrozen // it may still stand there, with all that it holds
			}
		}
		if !kept && (f.Reason == "crash" || f.Reason == "health") {
			_, _ = e.failOn(ctx, d, snap.Node, domain.DeployCrashed, msgNotAwake+f.Error())
			return nil, f
		}
		e.logs(d.ResourceID, d.ID, "stderr", msgNotAwake+f.Error())
		e.wakeMessage(ctx, d, step, msgNotAwake+f.Error())
		if !failedBefore && !kept { // once, not for every request that tries again. About an old version core/workflows tells people
			if err := e.st.Tx(ctx, func(tx store.Tx) error {
				return tx.Emit(activity.Event(ctx, snap.ProjectID, activity.Entry{Kind: activity.DeployFailed, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
					DeploymentID: d.ID, Revision: d.Revision, ActorID: "system", Text: resName(&snap) + " could not wake up", Message: f.Error()}))
			}); err != nil {
				e.log.Warn("activity of a failed wake", "deployment", d.ID, "err", err)
			}
		}
		return nil, f
	}
	took := time.Since(call.st.Began).Round(100 * time.Millisecond)
	if call.thawed {
		took = time.Since(call.st.Began).Round(time.Millisecond)
	}
	e.sleep.dropFrozen(d.ID)
	if call.thawed {
		e.egress.soon() // it went on under the policy it had
	}
	if kept {
		e.wakeMessage(ctx, d, stepAwake, msgAwake)
		e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Awake in %s, for the runs of its workflows that began in this version. Nothing else reaches it", took))
		e.sleep.touch(d.ID)
		return nil, nil
	}
	d, err = e.transition(ctx, d, domain.DeployActive, "", e.firstListen(ctx, d, &snap, fmt.Sprintf("Running (woke up in %s)", took)))
	if err != nil {
		return nil, err
	}
	// The waiting requests go now, through the activator. The transition asked
	// for the new routes; until every router has them the activator stays.
	e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Awake in %s: serving the requests that waited", took))
	e.sleep.touch(d.ID)
	return d, nil
}

// start gives d a machine and starts it there. nil: it serves.
//
// Its image is nearly always on that machine, so the first try looks up no
// login: making one can wait for GitHub or AWS, also when they are down. An
// image that is gone and is not for everybody is asked for once more, as a
// deploy does it.
func (e *Engine) start(ctx context.Context, d *domain.Deployment, snap *Snapshot) *activator.Failure {
	if isolate(snap) { // only an old version is ever started again: one that serves stays on its runner
		return e.startIsolate(ctx, d, snap)
	}
	n := snap.replicas()
	for here := !snap.Foreign; ; { // the nodes of a cluster want the login for an image they have too
		e.mu.Lock()
		delete(e.pulls, d.ID) // the last start's, or it would tell why this one failed
		e.mu.Unlock()
		if f := e.awaitMachine(ctx, d, snap, n); f != nil { // on any machine that has room now, not where it slept
			return f
		}
		e.wakeStep(ctx, d, activator.StepStart, 0, 0)
		var c containerv1connect.ContainerServiceClient
		// It may still be starting itself, after a restart of the server.
		err := retryUnavailable(ctx, e.retry(snap), func() (err error) {
			if c, err = e.comps.Container(snap.Bindings[KindContainer]); err != nil {
				err = connect.NewError(connect.CodeUnavailable, err)
			}
			return err
		})
		var msg string
		if err == nil {
			msg, err = e.startReplicas(ctx, c, d, snap, e.startSet(d, snap), here)
		}
		to := domain.DeployActive
		if err == nil && msg == "" {
			to, msg, err = e.waitReady(ctx, c, d, snap, e.startSet(d, snap))
			if errors.Is(err, errNodeLost) { // a machine went away while its replica started
				e.logs(d.ResourceID, d.ID, "system", logmark.Step(sentence(err.Error())+": placing its replicas again"))
				continue
			}
		}
		switch {
		case err != nil:
			return &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: errors.New(connectMsg(err))}
		case msg == "" && to == domain.DeployActive:
			return nil
		}
		reason := e.wakeReason(d.ID, to)
		if st, _ := e.Pull(d.ID); here && reason == "pull" && slices.Contains([]string{"auth", "not_found", "rate_limit"}, st.Reason) {
			here = false
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Its image is not on the machine any more: asking its registry again, with the login there is for it"))
			e.cleanup(context.WithoutCancel(ctx), d, snap) // the next try would find the replica as it is
			continue
		}
		return &activator.Failure{Reason: reason, Visitor: visitorText(reason), Err: errors.New(msg)}
	}
}

// awaitMachine places d's replicas, waiting for a machine that can run them.
func (e *Engine) awaitMachine(ctx context.Context, d *domain.Deployment, snap *Snapshot, n int) *activator.Failure {
	limit := setMachineWait.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	for end, said := time.Now().Add(limit), ""; ; {
		held, err := e.place(ctx, d, snap, n)
		switch {
		case err == nil && held == "":
			return nil
		case err != nil && !unavailable(err):
			return &activator.Failure{Reason: "start", Visitor: visitorText("start"), Err: err}
		case err != nil:
			held = connectMsg(err)
		}
		e.wakeStep(ctx, d, activator.StepMachine, 0, 0)
		if held != said {
			said = held
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Waiting for a machine: "+held))
		}
		if time.Now().After(end) || !sleep(ctx, min(e.retry(snap).every, time.Until(end)+time.Millisecond)) {
			return &activator.Failure{Reason: "machine", Visitor: visitorText("machine"),
				Err: fmt.Errorf("no machine could run it within %s: %s", limit, held)}
		}
	}
}

// wakeReason is why waitReady did not end with a running service.
func (e *Engine) wakeReason(depID string, to domain.DeploymentState) string {
	st, ok := e.Pull(depID)
	e.sleep.mu.Lock()
	step := ""
	if call := e.sleep.waking[depID]; call != nil {
		step = call.st.Step
	}
	e.sleep.mu.Unlock()
	switch {
	case to == domain.DeployCrashed:
		return "crash"
	case ok && st.Phase == PullFailed && st.Reason == "no_space":
		return "disk"
	case ok && st.Phase == PullFailed, step == activator.StepPull:
		return "pull"
	case step == activator.StepHealth:
		return "health"
	}
	return "start"
}

// visitorText is what somebody who only opened the address is told.
func visitorText(reason string) string {
	switch reason {
	case "machine":
		return "There is no machine that can run it right now."
	case "pull":
		return "Its image could not be downloaded."
	case "disk":
		return "The server has no room left to download its image."
	case "crash":
		return "It stopped while it was starting."
	case "health":
		return "It started, but did not get ready in time."
	}
	return "Something went wrong while it was starting."
}

// ---- the activator's page ----

func (e *Engine) wakePage(k activator.Key, p activator.Page) (string, int) {
	ctx := context.Background()
	d, err := e.st.GetDeployment(ctx, k.Deployment)
	if err != nil {
		return "", 0
	}
	snap := ReadSnapshot(d)
	if WakePage != nil {
		return WakePage(ctx, snap.ProjectID, d.EnvironmentID, d.ResourceID, resName(&snap), p)
	}
	return router.Fill(activator.KildPage(p, true), resName(&snap), 5, "", router.DefaultAccent), 5
}

func (e *Engine) wakePageAfter(k activator.Key) time.Duration {
	d, err := e.st.GetDeployment(context.Background(), k.Deployment)
	if err != nil {
		return setPageAfter.Get(e.cfg, config.Instance)
	}
	snap := ReadSnapshot(d)
	return setPageAfter.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
}

// wakeLink trusts the header because the router removes a visitor's own on a
// route with Kild Access. Without Access somebody could send a user's id, which
// is not public, and would get an address that asks them to sign in.
func (e *Engine) wakeLink(r *http.Request, k activator.Key) string {
	user := r.Header.Get(gate.HeaderUser)
	if WakeLink == nil || !strings.HasPrefix(user, domain.PrefixUser+"_") {
		return ""
	}
	d, err := e.st.GetDeployment(r.Context(), k.Deployment)
	if err != nil {
		return ""
	}
	snap := ReadSnapshot(d)
	return WakeLink(r.Context(), user, snap.ProjectID, d.EnvironmentID, d.ResourceID, d.ID)
}
