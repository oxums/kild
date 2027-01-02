package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/store"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// releaseTickJob runs one tick of a release. A tick made for an older
// generation does nothing: whatever moved the release on scheduled its own
// (TestRolloutAdvanceIdempotent).
func (e *Engine) releaseTickJob(ctx context.Context, job *domain.Job) error {
	var a tickArgs
	if err := json.Unmarshal(job.Args, &a); err != nil || a.ID == "" {
		return jobs.Permanent(fmt.Errorf("bad release tick args %s: %v", job.Args, err))
	}
	ctx = store.WithActor(ctx, "system")
	r, err := e.loadRollout(ctx, e.st, a.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Generation != a.Gen || r.Terminal() || r.State == RolloutPaused {
		return nil
	}
	err = e.drive(ctx, r, time.Now())
	if errors.Is(err, store.ErrConflict) {
		return nil // an action (pause, abort) won the race; it scheduled what comes next
	}
	return err
}

// drive moves r on as far as it can now, one compare-and-swap at a time.
func (e *Engine) drive(ctx context.Context, r *Rollout, now time.Time) error {
	for range 8 { // each pass ends in a transition, a schedule or a return
		if r.Terminal() || r.State == RolloutPaused {
			return nil
		}
		if r.Target != r.Weight {
			next, err := e.applyShare(ctx, r, now)
			if err != nil || next == nil {
				return err
			}
			r = next
			continue
		}
		switch r.State {
		case RolloutAborting:
			return e.finishAbort(ctx, r)
		case RolloutPromoting:
			return e.finishPromote(ctx, r)
		case RolloutWaiting:
			return e.waitApproval(ctx, r, now)
		}
		next, err := e.runStep(ctx, r, now)
		if err != nil || next == nil {
			return err
		}
		r = next
	}
	return nil
}

// applyShare moves the routers to r.Target: first the new version gets the
// replicas the share needs and is healthy, then the routes change, and only
// once the bound router confirmed them does the step start
// (TestSplitApplyFailureKeepsStep). A failure is noted on the release (what,
// why, how to fix) and retried with backoff; the step does not move.
func (e *Engine) applyShare(ctx context.Context, r *Rollout, now time.Time) (*Rollout, error) {
	want := r.CanaryReplicas
	if r.Target > r.Weight && r.Strategy == StrategyCanary {
		want = max(want, canaryReplicas(r.Replicas, r.Scale, r.Target))
	}
	if want > r.CanaryReplicas {
		if msg, err := e.scaleUp(ctx, r, want); err != nil || msg != "" {
			if msg != "" {
				return nil, e.failed(ctx, r, "The new version did not become healthy at "+fmt.Sprint(want)+" replicas: "+msg)
			}
			return nil, e.noteRetry(ctx, r, "starting more replicas of the new version failed: "+err.Error()+". Kild retries; check the container backend in Settings → Components")
		}
	}
	if err := e.syncRoutes(ctx, firstOf(r.Router, "-")); err != nil {
		return nil, e.noteRetry(ctx, r, fmt.Sprintf("the router did not take the new share (%s): %v. Kild retries with backoff; "+
			"check that the router runs in Settings → Components, or abort the release", pct(r.Target), err))
	}
	return e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.Weight, x.CanaryReplicas, x.Error, x.ApplyTries = x.Target, max(want, x.CanaryReplicas), "", 0
		if x.Advancing {
			x.Step, x.Advancing, x.ExtendedMs = x.Step+1, false, 0
			x.StepStart = time.Time{}
		}
		if x.StepStart.IsZero() && (x.State == RolloutProgressing || x.State == RolloutWaiting) {
			x.StepStart = now.UTC()
			x.Message = e.stepMessage(x)
		}
		if x.Strategy == StrategyBlueGreen && x.Weight == 1000 && x.SwitchedAt.IsZero() {
			x.SwitchedAt = now.UTC()
		}
		e.setReplicas(x.ID, x.CanaryReplicas)
		return e.tick(ctx, tx, x, now, "applied")
	})
}

func pct(perMille int) string { return fmt.Sprintf("%g%%", float64(perMille)/10) }

func (e *Engine) stepMessage(r *Rollout) string {
	if r.Strategy == StrategyBlueGreen {
		if r.Weight >= 1000 {
			return "Blue-green: all traffic on the new version; the old one is kept to switch back"
		}
		return "Blue-green: the new version waits for the switch with no traffic"
	}
	return fmt.Sprintf("Canary step %d of %d: %s of requests on the new version", r.Step+1, len(r.Steps), pct(r.Weight))
}

// noteRetry records why applying failed and schedules the next try.
func (e *Engine) noteRetry(ctx context.Context, r *Rollout, why string) error {
	ch := e.chain(r.ProjectID, r.EnvironmentID)
	delay := min(jobs.Backoff(e.cfg, r.ApplyTries+1), setApplyRetryMax.Get(e.cfg, ch))
	_, err := e.update(ctx, r.ID, r.Generation, false, func(tx store.Tx, x *Rollout) error {
		x.ApplyTries++
		x.Error = upperFirst(why)
		return e.tick(ctx, tx, x, time.Now().Add(delay), "retry"+fmt.Sprint(x.ApplyTries))
	})
	if err == nil && r.ApplyTries == 0 {
		e.tell(ctx, r, "error", upperFirst(why))
	}
	return err
}

func upperFirst(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}

// scaleUp starts the new version's replicas up to n and waits until they
// are healthy. msg: why they are not (the release fails).
func (e *Engine) scaleUp(ctx context.Context, r *Rollout, n int) (string, error) {
	d, err := e.st.GetDeployment(ctx, r.ID)
	if err != nil {
		return "", err
	}
	snap := ReadSnapshot(d)
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return "", err
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Scaling the new version to %d of %d replicas for %s of requests", n, r.Replicas, pct(r.Target))))
	if held, err := e.place(ctx, d, &snap, n); err != nil || held != "" {
		return held, err
	}
	if msg, err := e.startReplicas(ctx, c, d, &snap, e.firstN(d.ID, n), false); err != nil || msg != "" {
		return msg, err
	}
	e.setReplicas(d.ID, n) // the supervisor keeps n from now on
	to, msg, err := e.waitReady(ctx, c, d, &snap, e.firstN(d.ID, n))
	if err != nil {
		return "", err
	}
	if to != domain.DeployActive {
		return firstOf(msg, string(to)), nil
	}
	return "", nil
}

// failed runs the release's failure action with the reason.
func (e *Engine) failed(ctx context.Context, r *Rollout, why string) error {
	if r.OnFailure == "pause" {
		return e.pauseWith(ctx, r, "system", why)
	}
	return e.abortWith(ctx, r, "system", why)
}

// runStep runs the analysis when due and ends the step when its time is
// up: the next share, or promoting after the last step. nil, nil: it
// scheduled its next tick.
func (e *Engine) runStep(ctx context.Context, r *Rollout, now time.Time) (*Rollout, error) {
	ch := e.chain(r.ProjectID, r.EnvironmentID)
	step := r.Steps[r.Step]
	if step.Approval {
		return e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
			x.State, x.Noticed = RolloutWaiting, false
			x.Deadline = now.Add(setGateTimeout.Get(e.cfg, ch)).UTC()
			x.Message = e.stepMessage(x) + ": waiting for someone to promote it"
			if x.Strategy == StrategyBlueGreen {
				x.Message = "Blue-green: the new version is healthy and waits for Switch traffic"
			}
			return nil
		})
	}
	interval := setAnalysisInterval.Get(e.cfg, ch)
	dur, el := r.stepDuration(), r.elapsed(now)
	verdict := ""
	if e.analysing(r) {
		last := time.Time{}
		if n := len(r.Runs); n > 0 && r.Runs[n-1].Step == r.Step {
			last = r.Runs[n-1].At
		}
		if el >= dur || now.Sub(last) >= interval || now.Before(last) {
			run := e.analyse(ctx, r, now)
			verdict = run.Verdict
			if _, err := e.update(ctx, r.ID, r.Generation, false, func(_ store.Tx, x *Rollout) error {
				x.Runs = append(x.Runs, run)
				if k := setRunsKept.Get(e.cfg, ch); len(x.Runs) > k {
					x.Runs = x.Runs[len(x.Runs)-k:]
				}
				return nil
			}); err != nil {
				return nil, err
			}
			r.Runs = append(r.Runs, run)
			if run.Verdict == VerdictFail {
				e.tell(ctx, r, "analysis", "Analysis failed: "+run.Why)
				return nil, e.failed(ctx, r, "Analysis failed at "+pct(r.Weight)+": "+run.Why)
			}
		} else if n := len(r.Runs); n > 0 {
			verdict = r.Runs[n-1].Verdict
		}
	}
	if el < dur {
		at := r.StepStart.Add(dur)
		if r.StepStart.IsZero() || now.Before(r.StepStart) {
			at = now.Add(dur - el) // a clock that went back: the full remainder from now
		}
		if e.analysing(r) {
			at = minTime(at, now.Add(interval))
		}
		return nil, e.tick(ctx, e.st, r, at, "t"+fmt.Sprint(at.UnixMilli()))
	}
	if e.analysing(r) && verdict == VerdictInconclusive {
		limit := setInconclusiveLimit.Get(e.cfg, ch)
		if time.Duration(r.ExtendedMs)*time.Millisecond < limit {
			ext := min(interval, limit-time.Duration(r.ExtendedMs)*time.Millisecond)
			_, err := e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
				x.ExtendedMs += ext.Milliseconds()
				x.Message = e.stepMessage(x) + ": too little traffic to judge yet, step extended"
				return e.tick(ctx, tx, x, now.Add(ext), "extend")
			})
			return nil, err
		}
		why := "Analysis stayed inconclusive (too little traffic) for " + limit.String() + " (release.analysis.inconclusive_limit)"
		switch setOnInconclusive.Get(e.cfg, ch) {
		case "abort":
			return nil, e.abortWith(ctx, r, "system", why)
		case "pause":
			return nil, e.pauseWith(ctx, r, "system", why+": paused. Promote it to go on, or abort it")
		}
	}
	return e.advance(ctx, r, "system", now)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// analysing reports whether r's analysis runs at its current step.
func (e *Engine) analysing(r *Rollout) bool {
	for _, a := range r.Analysis {
		if a.FromStep <= r.Step+1 {
			return true
		}
	}
	return false
}

// advance ends the current step: the next one's share, or promoting.
func (e *Engine) advance(ctx context.Context, r *Rollout, by string, now time.Time) (*Rollout, error) {
	return e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.By, x.Deadline, x.ElapsedMs = by, time.Time{}, 0
		if x.Step+1 >= len(x.Steps) {
			x.State, x.Target, x.Advancing = RolloutPromoting, 1000, false
			x.Message = "Promoting: the new version takes all traffic, then the old one stops"
		} else {
			x.State, x.Target, x.Advancing = RolloutProgressing, permille(x.Steps[x.Step+1].Weight), true
			x.Message = "Moving to " + pct(permille(x.Steps[x.Step+1].Weight)) + " of requests"
		}
		return e.tick(ctx, tx, x, now, "advance")
	})
}

// waitApproval handles an approval step's reminder and timeout (TestGateTimeout).
func (e *Engine) waitApproval(ctx context.Context, r *Rollout, now time.Time) error {
	ch := e.chain(r.ProjectID, r.EnvironmentID)
	if !now.Before(r.Deadline) {
		why := fmt.Sprintf("Nobody promoted step %d within %s (release.gate.timeout)", r.Step+1, setGateTimeout.Get(e.cfg, ch))
		e.tell(ctx, r, "timeout", why)
		return e.failed(ctx, r, why)
	}
	notice := setGateNotice.Get(e.cfg, ch)
	if remind := r.Deadline.Add(-notice); notice > 0 && !r.Noticed && !now.Before(remind) {
		if _, err := e.update(ctx, r.ID, r.Generation, false, func(tx store.Tx, x *Rollout) error {
			x.Noticed = true
			return nil
		}); err != nil {
			return err
		}
		e.tell(ctx, r, "reminder", fmt.Sprintf("Step %d waits for approval: at %s UTC the release runs its failure action (%s)",
			r.Step+1, r.Deadline.UTC().Format("15:04"), r.OnFailure))
	}
	at := r.Deadline
	if remind := r.Deadline.Add(-notice); notice > 0 && !r.Noticed && now.Before(remind) {
		at = remind
	}
	return e.tick(ctx, e.st, r, at, "gate"+fmt.Sprint(at.UnixMilli()))
}

// finishPromote retires the old version once the new one has all traffic.
func (e *Engine) finishPromote(ctx context.Context, r *Rollout) error {
	old, err := e.st.GetDeployment(ctx, r.Stable)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	d, err := e.st.GetDeployment(ctx, r.ID)
	if err != nil {
		return err
	}
	snap := ReadSnapshot(d)
	overlap := e.overlap(&snap, d.EnvironmentID)
	if r.Strategy == StrategyBlueGreen {
		overlap = 0 // it was kept for keep already
	}
	out, err := e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.State, x.FinishedAt, x.Reason = RolloutDone, time.Now().UTC(), firstOf(x.Reason, "promoted")
		x.Message = "Released: the new version serves every request"
		if old != nil && (old.State == domain.DeployActive || old.State == domain.DeploySleeping || old.State == domain.DeployPaused) {
			if err := e.retire(ctx, tx, old, overlap, "Replaced by "+x.ID+" (release done)"); err != nil {
				return err
			}
		}
		e.setReplicas(x.ID, 0) // the full count again
		return nil
	})
	if err != nil {
		return err
	}
	if old == nil || old.State.Terminal() {
		e.settled(ctx, out) // nothing left to drain: the split stops mattering now
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step("Release done: the new version serves every request; the old one drains"))
	e.tell(ctx, r, "done", "Released "+r.ID+": it serves every request")
	return nil
}

// finishAbort drains the new version once it has no share any more (TestAbortZeroesWeightFirst).
func (e *Engine) finishAbort(ctx context.Context, r *Rollout) error {
	d, err := e.st.GetDeployment(ctx, r.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	out, err := e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.State, x.FinishedAt = RolloutAborted, time.Now().UTC()
		x.Message = "Aborted: the old version serves every request"
		if d != nil && (d.State == domain.DeployActive || d.State == domain.DeploySleeping || d.State == domain.DeployPaused) {
			// No overlap: it has no share, so nothing new reaches it; in-flight
			// requests and long-lived connections end at the drain deadline (TestAbortDrainsConnections).
			if err := e.retire(ctx, tx, d, 0, "Release aborted: "+x.Reason); err != nil {
				return err
			}
		}
		e.setReplicas(x.ID, 0)
		return nil
	})
	if err == nil && (d == nil || d.State.Terminal()) {
		e.settled(ctx, out)
	}
	if err == nil && d != nil {
		e.logs(d.ResourceID, d.ID, "system", logmark.Step("Release aborted ("+r.Reason+"): this version had no traffic left and now stops"))
	}
	return err
}

// ---- actions ----

// ReleaseAction is what someone asks of a release.
type ReleaseAction string

const (
	ActPromote     ReleaseAction = "promote"      // end this step now
	ActPromoteFull ReleaseAction = "promote-full" // skip every step left
	ActPause       ReleaseAction = "pause"
	ActResume      ReleaseAction = "resume"
	ActAbort       ReleaseAction = "abort"
	ActSwitch      ReleaseAction = "switch"      // blue-green: traffic to the new version
	ActSwitchBack  ReleaseAction = "switch-back" // blue-green: traffic back to the old one
)

// Act runs an action on the release of deployment id. It retries a lost
// compare-and-swap with what it reads again.
func (e *Engine) Act(ctx context.Context, id string, act ReleaseAction, by string) (*Rollout, error) {
	for try := 0; ; try++ {
		r, err := e.loadRollout(ctx, e.st, id)
		if err != nil {
			return nil, err
		}
		out, err := e.act(ctx, r, act, by)
		if errors.Is(err, store.ErrConflict) && errors.Is(err, errStale) && try < 3 {
			continue
		}
		if err != nil {
			return nil, err
		}
		if out == nil {
			out, err = e.loadRollout(ctx, e.st, id)
		}
		return out, err
	}
}

func (e *Engine) act(ctx context.Context, r *Rollout, act ReleaseAction, by string) (*Rollout, error) {
	now := time.Now()
	running := r.State == RolloutProgressing || r.State == RolloutWaiting || r.State == RolloutPaused
	bad := func(what string) error {
		return fmt.Errorf("%w: it is %s, so it cannot %s", ErrRolloutState, r.State, what)
	}
	switch act {
	case ActSwitch:
		if r.Strategy != StrategyBlueGreen {
			return nil, fmt.Errorf("%w: switch is for blue-green releases; promote a canary instead", ErrRolloutState)
		}
		if r.Step != 0 || !running {
			return nil, bad("switch (it switched already, or ended)")
		}
		fallthrough
	case ActPromote:
		if !running {
			return nil, bad("move on")
		}
		out, err := e.advance(ctx, r, by, now)
		if err == nil {
			e.tell(ctx, out, "promoted", "Promoted by "+by+": "+out.Message)
		}
		return out, err
	case ActPromoteFull:
		if !running && r.State != RolloutPromoting {
			return nil, bad("promote")
		}
		return e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
			x.State, x.Target, x.Advancing, x.By, x.ElapsedMs = RolloutPromoting, 1000, false, by, 0
			x.Message = "Promoting fully: the new version takes all traffic, then the old one stops"
			return e.tick(ctx, tx, x, now, "full")
		})
	case ActPause:
		if r.State != RolloutProgressing && r.State != RolloutWaiting {
			return nil, bad("pause")
		}
		return nil, e.pauseWith(ctx, r, by, "Paused by "+by)
	case ActResume:
		if r.State != RolloutPaused {
			return nil, bad("resume")
		}
		return e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
			x.State, x.By, x.Error = RolloutProgressing, by, ""
			if !x.StepStart.IsZero() {
				x.StepStart = now.Add(-time.Duration(x.ElapsedMs) * time.Millisecond).UTC() // the remainder, not a fresh step
			}
			x.ElapsedMs = 0
			x.Message = e.stepMessage(x)
			return e.tick(ctx, tx, x, now, "resume")
		})
	case ActSwitchBack:
		if r.Strategy != StrategyBlueGreen {
			return nil, fmt.Errorf("%w: switch back is for blue-green releases; abort a canary instead", ErrRolloutState)
		}
		if r.State == RolloutDone {
			at := r.FinishedAt
			if old, err := e.st.GetDeployment(ctx, r.Stable); err == nil && old.State.Terminal() {
				at = old.UpdatedAt
			}
			return nil, fmt.Errorf("%w: %w", ErrRolloutState, SwitchBackGoneError{At: at})
		}
		fallthrough
	case ActAbort:
		if r.Terminal() || r.State == RolloutAborting {
			return nil, bad("abort")
		}
		why := "aborted by " + by
		if act == ActSwitchBack {
			why = "switched back by " + by
		}
		return nil, e.abortWith(ctx, r, by, why)
	}
	return nil, fmt.Errorf("%w: unknown action %q", ErrRolloutState, act)
}

// abortWith starts the abort: share to 0 first; the tick drains after.
func (e *Engine) abortWith(ctx context.Context, r *Rollout, by, why string) error {
	out, err := e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.State, x.Target, x.Advancing, x.By, x.Reason = RolloutAborting, 0, false, by, why
		x.Message = "Aborting: the new version's share goes to 0, then it stops"
		return e.tick(ctx, tx, x, time.Now(), "abort")
	})
	if err == nil {
		e.tell(ctx, out, "aborted", upperFirst(why))
	}
	return err
}

func (e *Engine) pauseWith(ctx context.Context, r *Rollout, by, why string) error {
	now := time.Now()
	out, err := e.update(ctx, r.ID, r.Generation, true, func(tx store.Tx, x *Rollout) error {
		x.ElapsedMs = x.elapsed(now).Milliseconds()
		if x.State == RolloutWaiting {
			x.ElapsedMs = 0
		}
		x.State, x.By, x.Message, x.Deadline = RolloutPaused, by, upperFirst(why), time.Time{}
		return nil
	})
	if err == nil {
		e.tell(ctx, out, "paused", upperFirst(why))
	}
	return err
}

// ---- seams: other paths that meet a release ----

// releaseOnNewDeploy runs when a newer deployment of a service passes its
// gate while a release runs (release.on_new_deploy, TestNewDeploySupersedes):
// supersede aborts the release (its share goes to 0 first) and the new one
// starts from the old version; wait holds the new one.
func (e *Engine) releaseOnNewDeploy(ctx context.Context, d *domain.Deployment, snap *Snapshot) (GateVerdict, error) {
	live, err := e.liveRollouts(ctx, d.EnvironmentID)
	if err != nil {
		return GateVerdict{}, err
	}
	ch := e.chain(snap.ProjectID, d.EnvironmentID)
	for _, r := range live {
		if r.ResourceID != d.ResourceID || r.ID == d.ID || r.Terminal() || r.State == RolloutAborting {
			continue
		}
		if snap.Trigger == TriggerPlacement { // the same version on other machines is no reason to end a release
			return GateVerdict{Wait: true, Reason: "Waiting for the release of " + r.ID + " to end before this service moves to other machines: promote or abort it to go on",
				Until: time.Now().Add(setAnalysisInterval.Get(e.cfg, ch))}, nil
		}
		if setOnNewDeploy.Get(e.cfg, ch) == "wait" {
			return GateVerdict{Wait: true, Reason: "Waiting for the release of " + r.ID + " to end (release.on_new_deploy is wait): promote or abort it to go on",
				Until: time.Now().Add(setAnalysisInterval.Get(e.cfg, ch))}, nil
		}
		if err := e.abortWith(ctx, r, "system", "superseded by "+d.ID); err != nil && !errors.Is(err, store.ErrConflict) {
			return GateVerdict{}, err
		}
		e.logs(d.ResourceID, d.ID, "system", "A release of "+r.ID+" was running: it is aborted (its share goes to 0) and this deploy starts from the old version (release.on_new_deploy)")
	}
	return GateVerdict{}, nil
}

// releaseStop ends a resource's running release before its deployments
// sleep, pause or stop: the share goes to 0 and the router confirms it,
// then the new version drains (TestSleepAbortsRollout).
func (e *Engine) releaseStop(ctx context.Context, envID, resID, why string) error {
	live, err := e.liveRollouts(ctx, envID)
	if err != nil {
		return err
	}
	for _, r := range live {
		if r.ResourceID != resID || r.Terminal() {
			continue
		}
		if r.State != RolloutAborting {
			if err := e.abortWith(ctx, r, "system", why); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		}
		// Drive it to the end here (the tick job may race us: a lost swap reads again).
		for try := 0; ; try++ {
			if r, err = e.loadRollout(ctx, e.st, r.ID); err != nil || r.Terminal() {
				break
			}
			err = e.drive(ctx, r, time.Now())
			if err != nil && (!errors.Is(err, store.ErrConflict) || try >= 5) {
				return err
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// releaseEndTx ends a resource's releases inside tx, when everything of it
// stops anyway (a deleted service): no share to move first.
func (e *Engine) releaseEndTx(ctx context.Context, tx store.Tx, envID, resID, why string) error {
	list, err := tx.ListRecords(ctx, store.RecordFilter{Kind: KindRollout, Scope: scopeLive, ScopeIDs: []string{envID}}, store.Page{Limit: 500})
	if err != nil {
		return err
	}
	for _, rec := range list.Items {
		var r Rollout
		if json.Unmarshal(rec.Data, &r) != nil || r.ResourceID != resID {
			continue
		}
		if !r.Terminal() {
			r.Generation++
			r.State, r.Target, r.Reason, r.FinishedAt, r.Message = RolloutAborted, 0, why, time.Now().UTC(), "Aborted: "+why
		}
		e.setReplicas(r.ID, 0)
		if err := e.putRollout(ctx, tx, &r, false); err != nil {
			return err
		}
	}
	return nil
}

// releaseCrashed: the new version crashed for good. Its share goes to 0 and
// the router confirms it before the crash path stops anything (TestAbortZeroesWeightFirst).
func (e *Engine) releaseCrashed(ctx context.Context, d *domain.Deployment, msg string) {
	r, err := e.loadRollout(ctx, e.st, d.ID)
	if err != nil || r.Terminal() || r.State == RolloutAborting {
		return
	}
	if err := e.abortWith(ctx, r, "system", "the new version crashed: "+msg); err != nil {
		e.log.Warn("abort release after a crash", "deployment", d.ID, "err", err)
		return
	}
	if r, err = e.loadRollout(ctx, e.st, d.ID); err == nil {
		if _, err := e.applyShare(ctx, r, time.Now()); err != nil {
			e.log.Warn("share to 0 after a crash (the tick retries)", "deployment", d.ID, "err", err)
		}
	}
}

// releaseRemoved: deployment d was removed. A finished release it was part
// of stops shaping the routes; a running one is aborted.
func (e *Engine) releaseRemoved(ctx context.Context, d *domain.Deployment) {
	live, err := e.liveRollouts(ctx, d.EnvironmentID)
	if err != nil {
		return
	}
	for _, r := range live {
		if r.ID != d.ID && r.Stable != d.ID {
			continue
		}
		switch {
		case !r.Terminal() && r.ID == d.ID:
			if r.State != RolloutAborting {
				_ = e.abortWith(ctx, r, "system", "the new version stopped")
			}
			continue
		case !r.Terminal() && r.State != RolloutPromoting: // the old version is gone: the new one is all there is
			_, _ = e.act(ctx, r, ActPromoteFull, "system")
			continue
		case !r.Terminal():
			continue
		}
		e.settled(ctx, r)
	}
}

// settled moves an ended release out of the routes' way (scope env).
func (e *Engine) settled(ctx context.Context, r *Rollout) {
	if err := e.st.Tx(ctx, func(tx store.Tx) error { return e.putRollout(ctx, tx, r, false) }); err != nil {
		e.log.Warn("settle a release (its split stays until the next removal)", "release", r.ID, "err", err)
	}
	e.routes.request()
}

// loadReleases restores what the engine keeps in memory of live releases.
func (e *Engine) loadReleases(ctx context.Context) {
	live, err := e.liveRollouts(ctx, "")
	if err != nil {
		e.log.Warn("load releases", "err", err)
		return
	}
	for _, r := range live {
		if !r.Terminal() && r.Scale == "proportional" {
			e.setReplicas(r.ID, r.CanaryReplicas)
		}
	}
}

// ---- routes ----

// applySplits puts each live release's split on its service's routes:
// HTTP routes get groups by share; TCP and UDP routes (blue-green only)
// keep the endpoints of the side with the larger share.
func (e *Engine) applySplits(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot) map[string]*Rollout {
	live, err := e.liveRollouts(ctx, "")
	if err != nil {
		e.log.Warn("releases for the routes (the next sync retries)", "err", err)
		return nil
	}
	byRes := map[string]*Rollout{}
	for _, r := range live {
		if o := byRes[r.ResourceID]; o == nil || r.ID > o.ID {
			byRes[r.ResourceID] = r
		}
	}
	if len(byRes) == 0 {
		return nil
	}
	for _, t := range tables {
		for _, rt := range t.HttpRoutes {
			if r := byRes[rt.ResourceId]; r != nil && !newer(r, rt.Endpoints) {
				rt.Split = r.split()
			}
		}
		for _, rt := range t.L4Routes {
			r := byRes[rt.ResourceId]
			if r == nil || newer(r, rt.Endpoints) {
				continue
			}
			keep := r.Stable
			if r.takesPorts() {
				keep = r.ID
			}
			var eps []*ingressv1.Endpoint
			for _, ep := range rt.Endpoints {
				if ep.DeploymentId == keep {
					eps = append(eps, ep)
				}
			}
			if len(eps) > 0 {
				rt.Endpoints = eps
			}
		}
	}
	return byRes
}

// takesPorts reports whether connections to public ports go to the new version: one port is all or nothing.
func (r *Rollout) takesPorts() bool { return r.Target >= 500 }

// PortsWait reports whether a release keeps the public ports with the version before deployment id for now.
func (e *Engine) PortsWait(ctx context.Context, id string) (bool, error) {
	r, err := e.GetRollout(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil && !r.takesPorts(), err
}

// newer reports a deployment newer than r's among eps: a later rolling
// deploy took over, so r's split no longer applies.
func newer(r *Rollout, eps []*ingressv1.Endpoint) bool {
	for _, ep := range eps {
		if ep.DeploymentId > r.ID {
			return true
		}
	}
	return false
}

// split is the route split of r at its wanted share.
func (r *Rollout) split() *ingressv1.Split {
	t := min(max(r.Target, 0), 1000)
	s := &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: r.Stable, Permille: uint32(1000 - t)}, {DeploymentId: r.ID, Permille: uint32(t)}}} //nolint:gosec // 0..1000
	if r.Cookie != "" {
		s.Sticky = &ingressv1.SplitSticky{Cookie: r.Cookie, MaxAgeS: uint32(max(r.CookieAge, 0))} //nolint:gosec // capped by its setting
	}
	if h := r.Header; h != nil && !r.Terminal() && r.State != RolloutAborting {
		s.Header = &ingressv1.SplitHeader{Name: h.Name, Value: h.Value, DeploymentId: r.ID}
	}
	return s
}
