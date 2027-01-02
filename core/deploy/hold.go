package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Holds (D434). A run of a workflow belongs to the code it began with
// (core/workflows, D380), so a replaced deployment that still has such runs is
// not removed. It leaves the routes and the private network like every other
// one, the steps that run in it may end, its containers stop, and then it
// sleeps for as long as a run needs it. When one goes on, it starts again with
// one replica that only Kild asks, and stops when no step came for a while.
//
// While its service is paused or stopped it rests as well (down), and nothing but
// its runs decides when it ends: not the stop, not the delete, not going back in
// time, after which an undo may need it (D379).
//
// It stays Draining all that time, so nothing else has to know: it gets no
// traffic, its image is kept (NeededImages, ProtectedImages), and its logs stay
// with the service. Its step says how far it is:
//
//	overlap    still in the routes
//	finishing  out of the routes; the steps that run in it may end
//	held       kept, asleep
//	waking     kept, being started
//	awake      kept, running for its workflow runs
//	ending     nobody needs it any more, its drain job ends it
//	stopping   being stopped for good, and was never kept
//
// Which versions are needed is not decided here but by the Holder, and it is
// asked again and again (CheckKept) instead of once: a date or a count that was
// stored would be wrong after the next rollback. Whatever a crash of the server
// cuts off is found by the same pass.
//
// Sources: Temporal's draining and drained versions
// (https://docs.temporal.io/production-deployment/worker-deployments/worker-versioning/sunset-and-gc)
// and Restate's versions on Kubernetes, whose changelog says what goes wrong
// (https://docs.restate.dev/changelog/operator).

var (
	setHoldFinish = config.NewDuration("deploy.hold.finish_timeout", 5*time.Minute,
		config.Desc("Finish running steps", "When a service with workflows gets a new version, the steps that run in the old one have this long to end. One that takes longer is cut off and runs again."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped)
	setHoldIdle = config.NewDuration("deploy.hold.idle_timeout", 2*time.Minute,
		config.Desc("Old versions sleep after", "An old version that is kept for its workflow runs starts when one of them goes on, and stops when no step ran in it for this long."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scoped)
	setHoldAwake = config.NewInt("deploy.hold.max_awake", 2,
		config.Desc("Old versions awake at once", "How many old versions of one service may run at the same time for their workflow runs, with one replica each. The others wait for their turn."),
		config.Range(1, 100), scoped)
	setHoldTurn = config.NewDuration("deploy.hold.max_turn", 5*time.Minute,
		config.Desc("Longest turn of an old version", "When more old versions of a service have something to do than may be awake at once, the one that has been awake for the longest takes no new steps after this time. It sleeps as soon as those that run in it have ended, and gets another turn later."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scoped)
	setHoldResume = config.NewDuration("deploy.hold.resume_window", 30*time.Second,
		config.Desc("Fetch answers after a restart", "If Kild was started again while an old version finished its steps, that version is asked for the answers it still has for this long."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setHoldCheck = config.NewDuration("deploy.hold.check_interval", time.Minute,
		config.Desc("Check old versions", "How often Kild looks for old versions that no workflow run needs any more, and ends them."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setHoldDigest = config.NewDuration("deploy.hold.digest_timeout", 10*time.Second,
		config.Desc("Look up an image's digest", "When a service with Workflows names its image by a tag, Kild asks the registry at every deployment which image that is, and the version keeps that one for good. The registry has this long to answer, then the image is started by its tag. 0: never asked."),
		config.UnitOf("ms"), config.Range(0, 120_000), config.IsAdvanced())
)

const (
	stepFinishing = "finishing"
	stepHeld      = "held"
	stepAwake     = "awake"
	stepEnding    = "ending"

	msgStopping  = "Stopping"
	msgFinishing = "Finishing the workflow steps that run in it"
	msgHeld      = "Kept asleep for its workflow runs"
	msgAwake     = "Awake for its workflow runs"
)

// Holder says which of an environment's replaced deployments a workflow run still needs.
type Holder func(ctx context.Context, projectID, envID string, ds []*domain.Deployment) (map[string]bool, error)

// SetHolder has replaced deployments kept for the workflow runs that began in them. rests is told when one has come
// to rest, from where it can be started again. Call it before Start.
func (e *Engine) SetHolder(h Holder, rests func(d *domain.Deployment)) {
	e.sleep.holder, e.sleep.rests = h, rests
}

// SetImageDigest has the images of services with workflows looked up: which one a
// tag names now. Call it before Start.
func (e *Engine) SetImageDigest(f func(ctx context.Context, projectID, ref string) (digest string, err error)) {
	e.sleep.digest = f
}

// renewer gives a text of an old version the tokens of key-value stores and queues that its service has, in place of older
// ones, which may have been revoked since. Those are the ones of the version that serves and of one that is built or starts:
// it has passed its gates. The old one gets no others: a store that its service gave up, or only reads by now, or has a
// revoked token of itself, stays closed to its old code as well. nil: d is no old version.
func (e *Engine) renewer(ctx context.Context, d *domain.Deployment) (func(text string) string, error) {
	if !Kept(d) {
		return nil, nil
	}
	f := store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployBuilding, domain.DeployDeploying, domain.DeployActive, domain.DeploySleeping}}
	l, err := e.st.ListDeployments(ctx, f, store.Page{Limit: 10})
	if err == nil && len(l.Items) == 0 { // the one that served has crashed (down)
		f.States = []domain.DeploymentState{domain.DeployCrashed}
		l, err = e.st.ListDeployments(ctx, f, store.Page{Limit: 1})
	}
	if err != nil {
		return nil, err
	}
	var texts []string
	for _, cur := range l.Items {
		snap := ReadSnapshot(cur)
		env, err := e.openEnv(ctx, cur, snap.Env, snap.SecretEnv)
		if err != nil {
			return nil, err
		}
		files, err := e.specFiles(ctx, cur, &snap)
		if err != nil {
			return nil, err
		}
		texts = slices.AppendSeq(texts, maps.Values(env))
		for _, f := range files {
			texts = append(texts, string(f.Content))
		}
	}

	type use struct{ of, verbs string } // what a token is for
	read := func(token string) (use, int64) {
		t, err := dataapi.Parse(token)
		if err != nil || t.Function {
			return use{}, -1
		}
		return use{t.Resource, strings.Join(t.Verbs, ",")}, t.Generation
	}
	now := map[use]string{}
	for _, token := range dataapi.InText.FindAllString(strings.Join(texts, "\n"), -1) {
		u, gen := read(token)
		if _, has := read(now[u]); gen > has {
			now[u] = token
		}
	}
	return func(text string) string {
		return dataapi.InText.ReplaceAllStringFunc(text, func(token string) string {
			u, gen := read(token)
			if _, has := read(now[u]); has > gen {
				return now[u]
			}
			return token
		})
	}, nil
}

// pin is the image of d with its digest, if its service has workflows and names
// it only by a tag. By the time an old version starts again the tag may name
// another image, and its runs would go on in other code. "": it has a digest,
// or nobody can tell. Cloud Run and Knative do this for every revision
// (https://docs.cloud.google.com/run/docs/deploying,
// https://knative.dev/docs/serving/tag-resolution/).
func (e *Engine) pin(ctx context.Context, d *domain.Deployment, snap *Snapshot) string {
	limit := setHoldDigest.Get(e.cfg, config.Instance)
	if e.sleep.digest == nil || limit == 0 || d.ImageDigest != "" || strings.Contains(snap.Image, "@") || isVM(snap) || !specOf(snap.Resource).Config.Workflows {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	digest, err := e.sleep.digest(ctx, snap.ProjectID, snap.Image)
	if err != nil {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Which image %s is could not be looked up, so it starts by its tag: %v. Workflow runs of this version may go on in other code if the tag names another image later. A tag of its own for each version, or a digest, prevents that", snap.Image, err)))
		return ""
	}
	return snap.Image + "@" + digest
}

// Kept reports whether d was replaced and stays for the workflow runs that began in it.
func Kept(d *domain.Deployment) bool {
	return d.State == domain.DeployDraining && (d.Step == stepHeld || d.Step == stepWaking || d.Step == stepAwake)
}

// unrouted reports whether nobody but its workflow runs may reach a replaced deployment that is still there. It is no
// draining one for the routers either: those get visitors when a port or a host has nothing else, and that is so for as
// long as its steps take when the new version has another port or domain.
func unrouted(d *domain.Deployment) bool {
	return Kept(d) || d.State == domain.DeployDraining && (d.Step == stepFinishing || d.Step == stepEnding)
}

// Awake reports whether a kept deployment runs or is being started.
func Awake(d *domain.Deployment) bool { return Kept(d) && d.Step != stepHeld }

// Standing says in one word what a workflow run can expect of its version d: serving, finishing, asleep,
// waking, awake, or gone (also when there is no such deployment).
func Standing(d *domain.Deployment) string {
	switch {
	case d == nil:
	case d.State == domain.DeployActive, d.State == domain.DeploySleeping:
		return "serving"
	case d.State == domain.DeployDraining:
		if s := map[string]string{stepOverlap: "serving", stepFinishing: "finishing", stepHeld: "asleep", stepWaking: "waking", stepAwake: "awake"}[d.Step]; s != "" {
			return s
		}
	}
	return "gone"
}

// keepable reports whether a deployment of snap can be kept.
func (e *Engine) keepable(snap *Snapshot) bool { return e.sleep.holder != nil && KeepsRuns(snap) }

// KeepsRuns reports whether a deployment of snap stays beside the one that replaces it, for the workflow runs that
// began in it. One with a volume cannot: the new version writes there. Nor one with a GPU: the new version needs it.
func KeepsRuns(snap *Snapshot) bool {
	cfg := specOf(snap.Resource).Config
	return cfg.Workflows && len(snap.Volumes) == 0 && GPUOf(snap.Resource).Count == 0 && strings.TrimSpace(cfg.CronSchedule) == "" && !isVM(snap) && !staticSite(snap)
}

// GoesOn says whether the workflow runs that began in d are asked there: now,
// or soon, when it has left the routes and is kept.
func (e *Engine) GoesOn(d *domain.Deployment) (now, soon bool) {
	switch {
	case d.State == domain.DeployActive, d.State == domain.DeploySleeping, Kept(d):
		return true, false
	case d.State != domain.DeployDraining || d.Step != stepOverlap && d.Step != stepFinishing:
		return false, false
	}
	switch snap := ReadSnapshot(d); {
	case !e.keepable(&snap):
		return false, false
	case isolate(&snap): // its runner has the new version in its place already
		return false, true
	case d.Step == stepOverlap:
		return true, false
	}
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	until, ok := e.sleep.leaving[d.ID]
	now = !ok || time.Now().Before(until) // not ok: Kild was just started, and the app may have answers for it
	return now, !now
}

// StateOf is the state of a service whose newest deployment is d. One that is only kept for its workflow runs was
// stopped, and nothing took its place.
func StateOf(d *domain.Deployment) domain.DeploymentState {
	if Kept(d) {
		return domain.DeployRemoved
	}
	return d.State
}

// recordStopped says of a crashed deployment that its service was stopped after the crash. It cannot say so itself, for it
// has ended.
const recordStopped = "deploy.stopped"

// ended are the states of a service of which nothing serves, and nothing is about to.
var ended = []domain.DeploymentState{domain.DeployCrashed, domain.DeployDraining, domain.DeployRemoved}

// down says why the old versions of a service rest now, whatever their runs want: it is paused, or it was stopped and
// nothing took its place. When the newest version has crashed they go on, until somebody stops the service: its mistake is
// not theirs. They go on too while the version before the one that starts has made room for it.
func (e *Engine) down(ctx context.Context, envID, resID string) (*activator.Failure, error) {
	f := store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused, domain.DeployDeploying}}
	l, err := e.st.ListDeployments(ctx, f, store.Page{Limit: 10})
	if err != nil {
		return nil, err
	}
	why := "the service is paused. Its runs go on when somebody resumes it"
	switch {
	case len(l.Items) == 0:
		f.States = ended
		if l, err = e.st.ListDeployments(ctx, f, store.Page{Limit: 1}); err != nil {
			return nil, err
		}
		if len(l.Items) > 0 && l.Items[0].State == domain.DeployCrashed {
			if _, err := e.st.GetRecord(ctx, recordStopped, l.Items[0].ID); errors.Is(err, store.ErrNotFound) {
				return nil, nil
			} else if err != nil {
				return nil, err
			}
		}
		why = "the service was stopped. Its runs go on when it is deployed again"
	case !slices.ContainsFunc(l.Items, func(d *domain.Deployment) bool { return d.State == domain.DeployPaused }):
		return nil, nil
	}
	return &activator.Failure{Reason: "paused", Visitor: "It is paused.", Err: errors.New(why)}, nil
}

// stopOld has the old versions among ds, the deployments of a service that is being stopped, put to rest, inside tx: at
// once those that are kept. Those whose steps end ask down, and so does the one that served until now when they have
// ended. When a version after it has crashed, only a record can tell them of the stop.
func (e *Engine) stopOld(ctx context.Context, tx store.Tx, envID, resID string, ds []*domain.Deployment) error {
	keeps := false
	for _, d := range ds {
		snap := ReadSnapshot(d)
		keeps = keeps || e.keepable(&snap)
		if !Kept(d) {
			continue
		}
		if err := e.enqueueDrain(ctx, tx, d.ID, 0); err != nil {
			return err
		}
	}
	if !keeps {
		return nil
	}
	l, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: ended}, store.Page{Limit: 1})
	if err != nil || len(l.Items) == 0 || l.Items[0].State != domain.DeployCrashed {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: recordStopped, ID: l.Items[0].ID, Scope: "environment", ScopeID: envID, Data: json.RawMessage(`{}`)})
}

// OldRun reports whether old versions of a service go on for their workflow runs although nothing of it serves, because
// the newest one has crashed.
func (e *Engine) OldRun(ctx context.Context, envID, resID string) (bool, error) {
	if stop, err := e.down(ctx, envID, resID); err != nil || stop != nil {
		return false, err
	}
	l, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: []domain.DeploymentState{domain.DeployDraining}}, store.Page{Limit: 500})
	return err == nil && slices.ContainsFunc(l.Items, func(d *domain.Deployment) bool { return Kept(d) || d.Step == stepFinishing }), err
}

// oldKey is the service a kept deployment is a version of.
func oldKey(envID, resID string) string { return envID + "/" + resID }

// ---- from the routes to its rest ----

// finish waits until the steps that run in d are done and then decides what
// becomes of it. ends: it is to be stopped for good. While steps run it goes on
// beside the job, of which there are few for all of Kild. again: a crash or an
// error cut it off before. If the app still runs then, it may have answers that
// nobody took.
func (e *Engine) finish(ctx context.Context, d *domain.Deployment, snap *Snapshot, again bool) (ends bool, err error) {
	s, now := &e.sleep, time.Now()
	var until time.Time
	if again && !isolate(snap) && e.dead(ctx, d, snap) == "" {
		until = now.Add(setHoldResume.Get(e.cfg, config.Instance))
	}
	s.mu.Lock()
	if _, ok := s.leaving[d.ID]; ok {
		s.mu.Unlock()
		return false, nil
	}
	if s.leaving == nil {
		s.leaving = map[string]time.Time{}
	}
	s.leaving[d.ID] = until
	s.mu.Unlock()
	left := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.leaving, d.ID)
	}
	away := e.unname(ctx, d, snap)
	e.releaseRemoved(ctx, d) // it has no share of the traffic any more
	busy, ends, err := e.settle(ctx, d, snap, until, "")
	if !busy {
		left()
		return ends, err
	}
	run := e.ctx
	if run == nil {
		run = context.Background()
	}
	if run.Err() != nil {
		left()
		return false, nil // the next start finds it (CheckKept)
	}
	limit := setHoldFinish.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	end := now.Add(limit)
	if until.After(now) {
		end = until.Add(limit)
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer left()
		ctx := store.WithActor(run, "system")
		for sleep(ctx, e.poll(snap)) {
			if away {
				away = e.unname(ctx, d, snap)
			}
			cut := ""
			if time.Now().After(end) {
				cut = fmt.Sprintf("after %s (deploy.hold.finish_timeout)", limit)
			}
			busy, ends, err := e.settle(ctx, d, snap, until, cut)
			if busy {
				continue
			}
			if ends {
				err = e.drain(ctx, d)
			}
			if err != nil && ctx.Err() == nil {
				e.log.Warn("an old version could not be put to rest (tried again soon)", "deployment", d.ID, "err", err)
			}
			return
		}
	}()
	return false, nil
}

// settle decides about a deployment that finishes: busy as long as steps run in
// it and its service is not stopped, else it is at rest or ends. cut says when, if
// they are not waited for any longer. A request to it counts as a step before it
// takes the same lock (Busy, wake), so none can slip in between.
func (e *Engine) settle(ctx context.Context, d *domain.Deployment, snap *Snapshot, until time.Time, cut string) (busy, ends bool, err error) {
	l := e.sleep.lock(d.ID)
	l.Lock()
	defer l.Unlock()
	cur, err := e.st.GetDeployment(ctx, d.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && (cur.State != domain.DeployDraining || cur.Step != stepFinishing) {
		return false, false, nil // deleted, or ended by somebody else, who stops it
	}
	if err != nil {
		return false, false, err
	}
	works := e.sleep.isBusy(d.ID)
	if cut == "" && (works || time.Now().Before(until)) {
		if stop, _ := e.down(ctx, d.EnvironmentID, d.ResourceID); stop == nil { // or nobody knows, and it is asked again
			return true, false, nil
		}
		cut = "when the service was stopped"
	}
	if e.needed(ctx, snap.ProjectID, d.EnvironmentID, []*domain.Deployment{cur})[d.ID] {
		if works {
			e.logs(d.ResourceID, d.ID, "system", "A step still ran "+cut+": it is cut off and runs again")
		}
		if err := e.rest(ctx, cur, snap, "Stopped, and kept: runs of its workflows began in this version. It starts again when one of them goes on"); err != nil {
			return false, false, err
		}
		if e.sleep.rests != nil {
			e.sleep.rests(cur)
		}
		return false, false, nil
	}
	ends, err = e.setStep(ctx, cur, stepStopping, msgStopping)
	*d = *cur
	return false, ends, err
}

// unname takes d's names on the private network away, so that whoever looks one
// up while it finishes gets the new version. away: a machine does not answer.
// The others forget the names at once, and it still knows them when it is back.
func (e *Engine) unname(ctx context.Context, d *domain.Deployment, snap *Snapshot) (away bool) {
	nid := snap.Bindings[KindNetwork]
	if snap.Hostname == "" || nid == "" || snap.Foreign || isolate(snap) {
		return false
	}
	at, err := e.attachments(ctx, nid)
	for i := range e.replicasOf(d.ID, specOf(snap.Resource).Config) {
		wid := workloadID(d.ID, i)
		if at[wid] == "" || err != nil {
			continue
		}
		if node := e.fleet.Node(wid); node != "" && e.fleet.Reach(node) != nil {
			e.fleet.Names(ctx, node, wid, aliasesFor(snap, i, false))
			away = true
			continue
		}
		_, _, err = e.attachAs(ctx, d, snap, wid, []string{}, false)
	}
	if err != nil && ctx.Err() == nil {
		e.log.Warn("an old version keeps its private name until it stops", "deployment", d.ID, "err", err)
	}
	return away
}

// rest stops what runs of a kept deployment. The caller holds its sleep lock.
// Cut off in the middle, it is at the same step as before and done once more.
func (e *Engine) rest(ctx context.Context, d *domain.Deployment, snap *Snapshot, why string) error {
	e.markRestarting(resting(d.ID), 1) // Ended
	defer e.markRestarting(resting(d.ID), -1)
	e.rememberNodes(ctx, d)
	if err := e.stopWorkloads(ctx, d, snap, nil); err != nil {
		return err
	}
	if err := e.callHook(ctx, "resting", d.ID); err != nil {
		return err
	}
	if _, err := e.setStep(ctx, d, stepHeld, msgHeld); err != nil {
		return err
	}
	e.sleep.forget(d.ID)
	e.logs(d.ResourceID, d.ID, "system", why)
	return nil
}

// needed asks which of these deployments a workflow run needs. All of them if that cannot be told.
func (e *Engine) needed(ctx context.Context, projectID, envID string, ds []*domain.Deployment) map[string]bool {
	if e.sleep.holder == nil {
		return nil
	}
	need, err := e.sleep.holder(ctx, projectID, envID, ds)
	if err == nil {
		return need
	}
	if ctx.Err() == nil {
		e.log.Warn("which old versions the runs of workflows need could not be read, so they are kept (tried again soon)", "environment", envID, "err", err)
	}
	need = map[string]bool{}
	for _, d := range ds {
		need[d.ID] = true
	}
	return need
}

// setStep changes the step of a deployment. ok is false when it is at another one by now.
func (e *Engine) setStep(ctx context.Context, d *domain.Deployment, step, msg string) (ok bool, err error) {
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		ok = false
		cur, err := tx.GetDeployment(ctx, d.ID)
		if err != nil || cur.State != d.State || cur.Step != d.Step {
			return err
		}
		ok = true
		*d = *cur
		return e.setStepTx(ctx, tx, d, step, msg)
	})
	return ok && err == nil, err
}

// setStepTx is setStep inside a transaction that has read d.
func (e *Engine) setStepTx(ctx context.Context, tx store.Tx, d *domain.Deployment, step, msg string) error {
	d.Step, d.Message = step, msg
	if err := tx.UpdateDeploymentProgress(ctx, d); err != nil {
		return err
	}
	evs, err := e.eventsFor(ctx, tx, "deployment.updated", d)
	if err != nil {
		return err
	}
	return tx.Emit(evs...)
}

func (e *Engine) enqueueDrain(ctx context.Context, ops store.Ops, depID string, after time.Duration) error {
	_, err := jobs.Enqueue(ctx, ops, e.cfg, JobDrain, jobArgs{DeploymentID: depID}, jobs.UniqueKey("drain:"+depID), jobs.After(after))
	return err
}

// ---- awake for a while ----

// Rouse has a kept deployment awake that is not asked at an address: a function in its runner.
func (e *Engine) Rouse(ctx context.Context, d *domain.Deployment) error {
	if err := e.wakeAllowed(ctx, d); err != nil {
		return err
	}
	return e.wakeOnce(ctx, d.ID, false)
}

// turn is what an old version has or waits for, since only some of a service may be awake at once.
type turn struct {
	of    string    // its service (oldKey)
	awake bool      // or it starts. Else it waits
	since time.Time // it is awake, or waits
	asked time.Time // last, while it waits
	gives bool      // its machine is being emptied
}

// takeTurn counts d among the old versions of its service that are awake, if there is room for one more. Whoever has
// waited longer comes first.
func (e *Engine) takeTurn(d *domain.Deployment, snap *Snapshot) *activator.Failure {
	s, key, c := &e.sleep, oldKey(d.EnvironmentID, d.ResourceID), e.chain(snap.ProjectID, d.EnvironmentID)
	every, most := setSleepCheck.Get(e.cfg, config.Instance), setHoldAwake.Get(e.cfg, c)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting(key, 3*every)
	me := s.turnOf(d.ID, key)
	if me.awake {
		return nil
	}
	n := 0
	for _, t := range s.turns {
		if t != me && t.of == key && (t.awake || t.since.Before(me.since)) {
			n++
		}
	}
	if n >= most {
		me.asked = time.Now()
		return &activator.Failure{Reason: "turn", Visitor: "Other versions of it are running.", Again: every,
			Err: fmt.Errorf("as many older versions of the service are awake for their runs as may be at once, or are next (deploy.hold.max_awake is %d). It is this one's turn when one has nothing to do, or has been awake for %s (deploy.hold.max_turn) and its steps have ended", most, shortDur(setHoldTurn.Get(e.cfg, c)))}
	}
	me.awake, me.since = true, time.Now()
	return nil
}

// yields says why an old version that is awake takes no new step, nil when it does: it has to make room. Those that
// have been awake for the longest make room, and no more of them than there are too many.
func (e *Engine) yields(d *domain.Deployment) *activator.Failure {
	s, every, n := &e.sleep, setSleepCheck.Get(e.cfg, config.Instance), 0
	s.mu.Lock()
	me := turn{}
	if t := s.turns[d.ID]; t != nil && t.awake {
		me, n = *t, len(s.waiting(t.of, 3*every))
		for _, o := range s.turns {
			if o.of == t.of && o.awake && !o.since.Before(t.since) {
				n++ // this one, and those that began later
			}
		}
	}
	s.mu.Unlock()
	why := "its machine is being emptied. It continues on another one when the steps that still run have ended"
	if !me.gives {
		if n < 2 {
			return nil
		}
		c := e.chain(ReadSnapshot(d).ProjectID, d.EnvironmentID)
		most, longest := setHoldAwake.Get(e.cfg, c), setHoldTurn.Get(e.cfg, c)
		if n <= most || time.Since(me.since) < longest {
			return nil
		}
		why = fmt.Sprintf("more older versions of the service have something to do than may be awake at once (deploy.hold.max_awake is %d), and this one has been for more than %s (deploy.hold.max_turn). It goes on when it is its turn again", most, shortDur(longest))
	}
	return &activator.Failure{Reason: "turn", Visitor: "Other versions of it are running.", Again: every, Err: errors.New(why)}
}

// turnOf is the turn of an old version, which waits from now on if it had none. The caller holds mu.
func (s *sleepState) turnOf(depID, key string) *turn {
	if s.turns == nil {
		s.turns = map[string]*turn{}
	}
	if s.turns[depID] == nil {
		s.turns[depID] = &turn{of: key, since: time.Now()}
	}
	return s.turns[depID]
}

// waiting are the old versions of a service that wait for their turn. Those that have not asked lately do not any more,
// and are forgotten. The caller holds mu.
func (s *sleepState) waiting(key string, lately time.Duration) (l []*turn) {
	for id, t := range s.turns {
		switch {
		case t.awake:
		case time.Since(t.asked) > lately:
			delete(s.turns, id)
		case t.of == key:
			l = append(l, t)
		}
	}
	return l
}

func (s *sleepState) forget(depID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.turns, depID)
}

// awake are the kept deployments that run or start, by id, and the service each belongs to.
func (s *sleepState) awake() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := map[string]string{}
	for id, t := range s.turns {
		if t.awake {
			l[id] = t.of
		}
	}
	return l
}

// idle is how long nothing used a deployment, and whether another version waits for its turn.
func (s *sleepState) idle(depID, key string, lately time.Duration) (idle time.Duration, wanted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x := s.seen[depID]; x != nil {
		idle = time.Since(x.active)
	}
	return idle, len(s.waiting(key, lately)) > 0
}

// RestIdle puts the old versions to rest in which no step ran for a while, and
// those whose process is gone: they start again when a run needs them (exported for tests).
func (e *Engine) RestIdle(ctx context.Context) {
	ctx = store.WithActor(ctx, "system")
	for id, key := range e.sleep.awake() {
		if e.Waking(id) {
			continue
		}
		if err := e.restIdle(ctx, id, key); err != nil && ctx.Err() == nil {
			e.log.Warn("an old version could not be put to rest (tried again soon)", "deployment", id, "err", err)
		}
	}
}

func (e *Engine) restIdle(ctx context.Context, id, key string) error {
	d, err := e.st.GetDeployment(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !Awake(d) {
		e.sleep.forget(id)
		return nil
	}
	if err != nil || d.Step != stepAwake { // it may work already, and only writing that down failed (calm)
		return err
	}
	snap := ReadSnapshot(d)
	every := setSleepCheck.Get(e.cfg, config.Instance)
	limit := setHoldIdle.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID))
	idle, wanted := e.sleep.idle(id, key, 3*every)
	if wanted {
		limit = min(limit, every)
	}
	room := e.yields(d)
	if room != nil {
		limit = 0
	}
	dead := e.dead(ctx, d, &snap)
	if dead == "" && (idle < limit || e.sleep.isBusy(id)) {
		return nil
	}
	l := e.sleep.lock(id)
	l.Lock()
	defer l.Unlock()
	if d, err = e.st.GetDeployment(ctx, id); err != nil || !Kept(d) || d.Step != stepAwake {
		return err
	}
	why := "Asleep again: no step ran in it for " + idle.Round(time.Second).String()
	if dead != "" {
		why = dead + ". It starts again when one of its workflow runs goes on"
	} else if e.sleep.isBusy(id) { // since it was looked at
		return nil
	} else if room != nil {
		why = "Asleep again: " + room.Error()
	}
	return e.rest(ctx, d, &snap, why)
}

// dead says why a kept deployment that is awake does not run, "" when it does or nobody knows.
func (e *Engine) dead(ctx context.Context, d *domain.Deployment, snap *Snapshot) string {
	cid := snap.Bindings[KindContainer]
	if isolate(snap) || cid == "" {
		return "" // its runner has it, and core/functions puts it back there
	}
	c, err := e.comps.Container(cid)
	if err != nil {
		return ""
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
	if err != nil {
		return ""
	}
	said := "Its process is gone"
	for _, w := range res.Msg.Workloads {
		switch {
		case Silent(w):
			node, _ := on(w.Handle)
			h := e.fleet.Health([]string{node})[node]
			if !h.Removed && (!h.Gone || time.Since(h.Since) < placement.SetLostAfter.Get(e.cfg, config.Instance)) {
				return ""
			}
			said = "The node it ran on does not answer"
		case !stopped(w):
			return ""
		case w.OomKilled:
			said = "It was " + lowerFirst(oomText(w, specOf(snap.Resource).Config.MemoryLimit))
		default:
			said = fmt.Sprintf("It exited with code %d", w.ExitCode)
		}
	}
	return said
}

// restOld stops the old versions of a service that are awake, because it was paused or stopped. One that is about to
// start has taken its turn before it asks whether the service is down (wake), so either it sees that or it is found here.
func (e *Engine) restOld(ctx context.Context, envID, resID string) error {
	for id, key := range e.sleep.awake() {
		if key != oldKey(envID, resID) {
			continue
		}
		if err := e.restNow(ctx, id, "Stopped with the service. It starts again when that runs and one of its workflow runs goes on"); err != nil {
			return err
		}
	}
	return nil
}

// restNow stops an old version that is awake or starts, also in the middle of a step.
func (e *Engine) restNow(ctx context.Context, id, why string) error {
	unlock, err := e.lockAwake(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	d, err := e.st.GetDeployment(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !Awake(d) {
		return nil
	}
	if err != nil {
		return err
	}
	snap := ReadSnapshot(d)
	return e.rest(ctx, d, &snap, why)
}

// clearOld has an old version that works leave its machine, which takes no new work (ClearNode). It gets no new step
// and rests when those that run have ended, with force at once. The next run that needs it starts it elsewhere. left says
// what became of it, "" while it is still there.
func (e *Engine) clearOld(ctx context.Context, d *domain.Deployment, force bool) (left string, err error) {
	const rests = "stopped there, and starts elsewhere when one of its workflow runs goes on"
	if force && d.State == domain.DeployDraining && d.Step == stepFinishing {
		snap := ReadSnapshot(d)
		busy, ends, err := e.settle(ctx, d, &snap, time.Time{}, "when its machine was emptied")
		switch {
		case ends:
			return "ended, no workflow run needs it any more", e.drain(ctx, d)
		case err != nil || busy:
			return "", err
		}
		return rests, nil
	}
	if !Awake(d) { // it sleeps, or ends its steps, and then rests by itself
		return "", nil
	}
	s, key := &e.sleep, oldKey(d.EnvironmentID, d.ResourceID)
	s.mu.Lock()
	t := s.turnOf(d.ID, key)
	t.awake, t.gives = true, true
	starts := s.waking[d.ID] != nil
	s.mu.Unlock()
	switch {
	case force:
		err = e.restNow(ctx, d.ID, "Stopped, because its machine is being emptied. It starts on another one when one of its workflow runs goes on")
	case !starts: // else RestIdle finds it
		err = e.restIdle(ctx, d.ID, key)
	}
	if err != nil || s.awake()[d.ID] != "" {
		return "", err
	}
	return rests, nil
}

// ---- who is still needed ----

// CheckKept is one pass over the replaced deployments that are kept: what a
// restart of Kild or an error cut off goes on, and what no run needs any more
// ends (exported for tests).
func (e *Engine) CheckKept(ctx context.Context) error {
	if e.sleep.holder == nil {
		return nil
	}
	ctx = store.WithActor(ctx, "system")
	type env struct{ project, id string }
	kept := map[env][]*domain.Deployment{}
	var errs []error
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployDraining}}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			switch d.Step {
			case stepFinishing, stepEnding, stepStopping: // their job knows how it goes on, and may be over
				e.sleep.mu.Lock()
				_, on := e.sleep.leaving[d.ID]
				e.sleep.mu.Unlock()
				if !on {
					errs = append(errs, e.enqueueDrain(ctx, e.st, d.ID, 0))
				}
				continue
			case stepHeld:
			case stepAwake, stepWaking:
				e.sleep.mu.Lock()
				e.sleep.turnOf(d.ID, oldKey(d.EnvironmentID, d.ResourceID)).awake = true
				waking := e.sleep.waking[d.ID] != nil
				seen := e.sleep.seen[d.ID] != nil
				e.sleep.mu.Unlock()
				if !seen {
					e.sleep.touch(d.ID)
				}
				if d.Step == stepWaking && !waking {
					errs = append(errs, e.calm(ctx, d))
				}
			default:
				continue
			}
			k := env{ReadSnapshot(d).ProjectID, d.EnvironmentID}
			kept[k] = append(kept[k], d)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	for k, ds := range kept {
		need := e.needed(ctx, k.project, k.id, ds)
		for _, d := range ds {
			if need[d.ID] || e.sleep.isBusy(d.ID) { // a step may still run in one whose runs were moved
				continue
			}
			errs = append(errs, e.st.Tx(ctx, func(tx store.Tx) error {
				cur, err := tx.GetDeployment(ctx, d.ID)
				if err != nil || !Kept(cur) {
					return err
				}
				if err := e.setStepTx(ctx, tx, cur, stepEnding, msgStopping); err != nil {
					return err
				}
				return e.enqueueDrain(ctx, tx, cur.ID, 0)
			}))
		}
	}
	return errors.Join(errs...)
}

// calm puts a kept deployment to rest whose start was cut off, by a restart of
// Kild or because its machine could not be told to stop it. The run that needed
// it asks again.
func (e *Engine) calm(ctx context.Context, d *domain.Deployment) error {
	l := e.sleep.lock(d.ID)
	if !l.TryLock() {
		return nil // somebody wakes it right now
	}
	defer l.Unlock()
	cur, err := e.st.GetDeployment(ctx, d.ID)
	if err != nil || !Kept(cur) || cur.Step != stepWaking {
		return err
	}
	if e.sleep.isBusy(d.ID) { // it has started, and only writing that down failed, or somebody is about to start it: the next request does both
		return nil
	}
	snap := ReadSnapshot(cur)
	return e.rest(ctx, cur, &snap, logmark.Step("Its start was cut off. It starts again when one of its workflow runs goes on"))
}

// dropKept forgets what is remembered of an old version of which nothing runs any more.
func (e *Engine) dropKept(ctx context.Context, d *domain.Deployment, snap *Snapshot) {
	e.sleep.forget(d.ID)
	if !e.keepable(snap) || !e.fleet.On() {
		return
	}
	if err := e.st.DeleteRecord(ctx, recordWakes, d.ID); err != nil && !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
		e.log.Warn("forget where an old version slept", "deployment", d.ID, "err", err)
	}
}

// works reports whether workflow runs are asked in a replaced deployment right now, or their steps end there.
func works(d *domain.Deployment) bool {
	return d.State == domain.DeployDraining && (d.Step == stepAwake || d.Step == stepFinishing)
}

// withOld adds the old versions that work now to the deployments that serve.
func (e *Engine) withOld(ctx context.Context, active map[string]*domain.Deployment) map[string]*domain.Deployment {
	ids := slices.Collect(maps.Keys(e.sleep.awake()))
	e.sleep.mu.Lock()
	ids = slices.AppendSeq(ids, maps.Keys(e.sleep.leaving))
	e.sleep.mu.Unlock()
	if len(ids) == 0 {
		return active
	}
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{IDs: ids}, store.Page{Limit: len(ids)})
	if err != nil {
		return active // looked at again in a moment
	}
	all := maps.Clone(active)
	for _, d := range list.Items {
		if works(d) {
			all[d.ID] = d
		}
	}
	return all
}
