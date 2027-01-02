package deploy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/store"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// KindRollout is the record kind of a release (id: the new deployment's id).
const KindRollout = "release.rollout"

// Record scopes: a rollout stays "live" while its split matters to the
// routes (until the side that lost is removed), then moves to "env". Both
// carry the environment id as ScopeID.
const (
	scopeLive = "release.live"
	scopeDone = "environment"
)

// JobReleaseTick moves a release on: applies its share, runs its analysis,
// ends its step. Args carry the generation it was made for.
const JobReleaseTick = "release.tick"

// Rollout states.
const (
	RolloutProgressing = "progressing" // a timed step runs
	RolloutPaused      = "paused"      // someone (or a failed analysis) paused it
	RolloutWaiting     = "waiting"     // an approval step waits for someone
	RolloutPromoting   = "promoting"   // going to 100% and retiring the old version
	RolloutAborting    = "aborting"    // the share goes to 0, then the new version drains
	RolloutDone        = "done"
	RolloutAborted     = "aborted"
)

// Rollout is one release, as stored and as the API shows it.
type Rollout struct {
	ID            string `json:"id" doc:"The new version's deployment id (the canary, or green)."`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Stable        string `json:"stable" doc:"The deployment it replaces."`
	Strategy      string `json:"strategy" enum:"blue-green,canary"`
	Router        string `json:"router" doc:"The router instance that splits the traffic."`

	Steps     []ReleaseStep  `json:"steps"`
	Analysis  []AnalysisSpec `json:"analysis,omitempty"`
	OnFailure string         `json:"onFailure" enum:"abort,pause"`
	Cookie    string         `json:"cookie,omitempty" doc:"Sticky cookie name; empty: not sticky."`
	CookieAge int            `json:"cookieMaxAge,omitempty"`
	Header    *ReleaseHeader `json:"header,omitempty" doc:"The tester header that reaches the new version at any share."`
	KeepS     float64        `json:"keepSeconds,omitempty" doc:"Blue-green: how long the old version is kept after the switch."`

	Replicas       int    `json:"replicas" doc:"The service's replicas: what the old version runs, and the new one once promoted."`
	Scale          string `json:"scale" enum:"proportional,full"`
	CanaryReplicas int    `json:"canaryReplicas" doc:"Replicas the new version runs now."`

	State      string    `json:"state" enum:"progressing,paused,waiting,promoting,aborting,done,aborted"`
	Step       int       `json:"step" doc:"Index of the current step."`
	Advancing  bool      `json:"advancing,omitempty" doc:"The next step's share is being applied; the step moves once the router confirms it."`
	StepStart  time.Time `json:"stepStart,omitzero" doc:"When the current step began (zero while its share is applied)."`
	ElapsedMs  int64     `json:"elapsedMs,omitempty" doc:"Paused: time the step had run."`
	ExtendedMs int64     `json:"extendedMs,omitempty" doc:"How long the step was extended because analysis was inconclusive."`
	Weight     int       `json:"weight" doc:"Permille of new requests the routers confirmed for the new version."`
	Target     int       `json:"target" doc:"Permille being applied; equals weight once settled."`
	Generation int64     `json:"generation" doc:"Bumped by every transition (compare-and-swap)."`

	Deadline time.Time `json:"deadline,omitzero" doc:"Approval step: when the failure action runs."`
	Noticed  bool      `json:"noticed,omitempty"`

	Message    string        `json:"message" doc:"What it is doing, in one sentence."`
	Error      string        `json:"error,omitempty" doc:"The last thing that failed, why, and how to fix it."`
	ApplyTries int           `json:"applyTries,omitempty"`
	Runs       []AnalysisRun `json:"runs,omitempty" doc:"Analysis results, newest last."`

	StableRestarts int       `json:"stableRestarts" doc:"The old version's restart count when the release began."`
	StartedAt      time.Time `json:"startedAt"`
	SwitchedAt     time.Time `json:"switchedAt,omitzero" doc:"Blue-green: when traffic switched."`
	FinishedAt     time.Time `json:"finishedAt,omitzero"`
	Reason         string    `json:"reason,omitempty" doc:"Why it ended."`
	By             string    `json:"by,omitempty" doc:"Who promoted, paused or aborted it last."`
}

// Terminal reports whether the rollout ended.
func (r *Rollout) Terminal() bool { return r.State == RolloutDone || r.State == RolloutAborted }

// permille of a step's weight.
func permille(pct float64) int { return int(math.Round(min(max(pct, 0), 100) * 10)) }

// stepDuration is a timed step's length (0 for approval steps).
func (r *Rollout) stepDuration() time.Duration {
	if r.Step >= len(r.Steps) || r.Steps[r.Step].Approval {
		return 0
	}
	return time.Duration(r.Steps[r.Step].Duration*float64(time.Second)) + time.Duration(r.ExtendedMs)*time.Millisecond
}

// elapsed is how long the current step has run at now: never negative,
// so a clock that went back makes a step longer, never shorter (TestStepClockSkew).
func (r *Rollout) elapsed(now time.Time) time.Duration {
	if r.State == RolloutPaused {
		return time.Duration(r.ElapsedMs) * time.Millisecond
	}
	if r.StepStart.IsZero() {
		return 0
	}
	return max(now.Sub(r.StepStart), 0)
}

// Remaining is the time left in the current timed step (0 when none).
func (r *Rollout) Remaining(now time.Time) time.Duration {
	if r.Terminal() || r.StepStart.IsZero() && r.State != RolloutPaused {
		return 0
	}
	return max(r.stepDuration()-r.elapsed(now), 0)
}

// ---- errors the API shows ----

// ErrRolloutState is an action the release's state does not allow.
var ErrRolloutState = errors.New("the release cannot do that now")

// SwitchBackGoneError: the old version of a blue-green release was removed.
type SwitchBackGoneError struct{ At time.Time }

func (e SwitchBackGoneError) Error() string {
	return "the old version was removed at " + e.At.UTC().Format("15:04") + " UTC; roll back to it instead"
}

// ---- state kept in memory ----

// relState is what the engine keeps of live releases: the replica count of
// each new version (the supervisor and the routes read it every tick).
type relState struct {
	mu       sync.Mutex
	replicas map[string]int // deployment id → replicas it runs now
	notify   func(ctx context.Context, r *Rollout, kind, text string)
	analyze  Analyzer
}

// replicasOf is how many replicas deployment depID runs: a canary's share
// (release.canary.scale), else the service's count.
func (e *Engine) replicasOf(depID string, cfg settings) int {
	e.rel.mu.Lock()
	defer e.rel.mu.Unlock()
	if n, ok := e.rel.replicas[depID]; ok && n > 0 {
		return n
	}
	return cfg.replicas()
}

func (e *Engine) setReplicas(depID string, n int) {
	e.rel.mu.Lock()
	defer e.rel.mu.Unlock()
	if e.rel.replicas == nil {
		e.rel.replicas = map[string]int{}
	}
	if n <= 0 {
		delete(e.rel.replicas, depID)
		return
	}
	e.rel.replicas[depID] = n
}

// SetReleaseNotify installs who hears about releases (core/notify through the API).
func (e *Engine) SetReleaseNotify(f func(ctx context.Context, r *Rollout, kind, text string)) {
	e.rel.notify = f
}

func (e *Engine) tell(ctx context.Context, r *Rollout, kind, text string) {
	if e.rel.notify != nil {
		e.rel.notify(context.WithoutCancel(ctx), r, kind, text)
	}
}

// canaryReplicas is the replicas a new version runs at a share: all of them
// with release.canary.scale full or at 100%, else proportional, at least one.
func canaryReplicas(n int, scale string, perMille int) int {
	if scale == "full" || perMille >= 1000 {
		return n
	}
	return min(n, max(1, int(math.Ceil(float64(n)*float64(perMille)/1000))))
}

// ---- the record ----

func (e *Engine) loadRollout(ctx context.Context, ops store.Ops, id string) (*Rollout, error) {
	rec, err := ops.GetRecord(ctx, KindRollout, id)
	if err != nil {
		return nil, err
	}
	var r Rollout
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, fmt.Errorf("release %s: %w", id, err)
	}
	return &r, nil
}

// GetRollout reads a release by its new deployment's id.
func (e *Engine) GetRollout(ctx context.Context, id string) (*Rollout, error) {
	return e.loadRollout(ctx, e.st, id)
}

// putRollout writes r inside tx and announces it (rollout.updated on env.<id>).
func (e *Engine) putRollout(ctx context.Context, tx store.Tx, r *Rollout, live bool) error {
	scope := scopeDone
	if live {
		scope = scopeLive
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindRollout, ID: r.ID, Scope: scope, ScopeID: r.EnvironmentID, Data: raw}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), "rollout.updated", r.ID, r))
}

// errStale: the rollout moved on since it was read (compare-and-swap lost).
var errStale = fmt.Errorf("%w: the release moved on meanwhile; read it again", store.ErrConflict)

// update changes a rollout by compare-and-swap on gen, in one transaction:
// fn edits the stored copy and may enqueue work through tx. bump: a
// transition (the generation moves, older jobs become no-ops); otherwise a
// note (an error, an analysis run) that keeps the generation.
func (e *Engine) update(ctx context.Context, id string, gen int64, bump bool, fn func(tx store.Tx, r *Rollout) error) (*Rollout, error) {
	var out *Rollout
	err := e.st.Tx(ctx, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, KindRollout, id)
		if err != nil {
			return err
		}
		var r Rollout
		if err := json.Unmarshal(rec.Data, &r); err != nil {
			return err
		}
		if r.Generation != gen {
			return errStale
		}
		if bump {
			r.Generation++
		}
		if err := fn(tx, &r); err != nil {
			return err
		}
		out = &r
		return e.putRollout(ctx, tx, &r, rec.Scope == scopeLive)
	})
	return out, err
}

type tickArgs struct {
	ID  string `json:"id"`
	Gen int64  `json:"gen"`
}

// tick enqueues a tick for r's current generation at at. tag tells
// apart ticks of one generation (a retry, an approval reminder).
func (e *Engine) tick(ctx context.Context, ops store.Ops, r *Rollout, at time.Time, tag string) error {
	// Jobs keep whole milliseconds and run once that millisecond starts: rounded down, a
	// step-end tick could run just before the end, schedule the same end again, and
	// its unique key would match itself (still running), so nothing would run again.
	if c := at.Truncate(time.Millisecond); c.Before(at) {
		at = c.Add(time.Millisecond)
	}
	_, err := jobs.Enqueue(ctx, ops, e.cfg, JobReleaseTick, tickArgs{ID: r.ID, Gen: r.Generation},
		jobs.UniqueKey("rollout:"+r.ID+":"+strconv.FormatInt(r.Generation, 10)+":"+tag), jobs.At(at))
	return err
}

// ---- starting ----

// takesOver reports whether d gets all requests at once when it is healthy. A rollback is instant, never a release.
func (e *Engine) takesOver(d *domain.Deployment, snap *Snapshot) bool {
	return releaseOf(snap.Resource).Strategy == StrategyRolling || d.RollbackOf != "" || snap.Trigger == TriggerPlacement || !FlagRelease.OnFor(e.cfg, snap.ProjectID)
}

// goLive makes a healthy deployment serve: a rolling cutover, or the start
// of a release next to the deployment it replaces (D196).
func (e *Engine) goLive(ctx context.Context, d *domain.Deployment, snap *Snapshot) error {
	rc := releaseOf(snap.Resource)
	if e.takesOver(d, snap) {
		return e.cutover(ctx, d, snap, "Running")
	}
	stable, err := e.stableFor(ctx, d)
	if err != nil {
		return err
	}
	if stable == nil {
		e.logs(d.ResourceID, d.ID, "system", "Nothing serves this service yet, so there is nothing to release next to: switching traffic at once")
		return e.cutover(ctx, d, snap, "Running")
	}
	if why := releaseBlocker(snap.Resource, RouterCaps{WeightedBackends: true}); why != "" || len(snap.Volumes) > 0 {
		if why == "" {
			why = "the traffic of a service with a volume is not split between two versions (a volume has one writer)"
		}
		e.logs(d.ResourceID, d.ID, "system", "Warning: deploying rolling instead of "+rc.Strategy+": "+why)
		return e.cutover(ctx, d, snap, "Running")
	}
	router := snap.Bindings[KindIngress]
	if msg := e.routerCan(ctx, router, rc); msg != "" {
		_, ferr := e.fail(ctx, d, domain.DeployFailed, msg+" The old version keeps serving.")
		e.cleanup(context.WithoutCancel(ctx), d, snap)
		return ferr
	}
	r := e.newRollout(d, snap, stable, rc, router)
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := e.transitionTx(ctx, tx, d, domain.DeployActive, "", r.Message); err != nil {
			return err
		}
		if err := e.putRollout(ctx, tx, r, true); err != nil {
			return err
		}
		return e.tick(ctx, tx, r, time.Now(), "start")
	})
	if err != nil {
		return err
	}
	// shortcut: prunes by age, so a release paused longer than release.retention loses its record; prune by scope if that matters.
	_, _ = e.st.PruneRecords(ctx, KindRollout, time.Now().Add(-setRolloutRetention.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)))) // history past release.retention
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(r.Message))
	e.tell(ctx, r, "started", r.Message)
	if err := e.syncRoutes(ctx, ""); err != nil { // the tick confirms the share; this is only quicker
		e.routes.request()
	}
	return nil
}

// newRollout is the record a release starts with: its first share pending.
func (e *Engine) newRollout(d *domain.Deployment, snap *Snapshot, stable *domain.Deployment, rc ReleaseConfig, router string) *Rollout {
	ch := e.chain(snap.ProjectID, d.EnvironmentID)
	n, scale := specOf(snap.Resource).Config.replicas(), setCanaryScale.Get(e.cfg, ch)
	if e.rooted(snap) { // each replica answers for its node, so all of them are there from the start
		n, scale = len(e.replicaSet(d.ID, specOf(snap.Resource).Config)), "full"
	}
	r := &Rollout{ID: d.ID, ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, Stable: stable.ID,
		Strategy: rc.Strategy, Router: router, Analysis: rc.Analysis, OnFailure: firstOf(rc.OnFailure, "abort"), Header: rc.Header,
		Replicas: n, Scale: scale, State: RolloutProgressing, Generation: 1, StableRestarts: stable.Attempt, StartedAt: time.Now().UTC()}
	if rc.sticky() {
		r.Cookie, r.CookieAge = setStickyCookie.Get(e.cfg, ch), int(setStickyMaxAge.Get(e.cfg, ch).Seconds())
	}
	if rc.Strategy == StrategyBlueGreen {
		keep := setBlueGreenKeep.Get(e.cfg, ch).Seconds()
		auto := false
		if bg := rc.BlueGreen; bg != nil {
			if bg.Keep > 0 {
				keep = bg.Keep
			}
			auto = bg.AutoSwitch
		}
		r.KeepS, r.Scale = keep, "full" // green starts at full size (Argo's blue-green)
		r.Steps = []ReleaseStep{{Weight: 0, Approval: !auto}, {Weight: 100, Duration: keep}}
		switch {
		case !rc.preview():
			r.Header = nil
		case r.Header == nil: // the preview: a private header only its page and CLI show
			r.Header = &ReleaseHeader{Name: "X-Kild-Preview", Value: rand.Text()}
		}
		r.Message = "Blue-green: the new version runs next to the old one with no traffic"
	} else {
		r.Steps = rc.Steps
		r.Message = fmt.Sprintf("Canary: sending %g%% of requests to the new version", rc.Steps[0].Weight)
	}
	r.Target = permille(r.Steps[0].Weight)
	r.CanaryReplicas = canaryReplicas(n, r.Scale, max(r.Target, 1))
	return r
}

// releaseReplicas is how many replicas a new deployment starts with: a
// canary's first share of them (release.canary.scale), else all.
func (e *Engine) releaseReplicas(ctx context.Context, d *domain.Deployment, snap *Snapshot, n int) int {
	rc := releaseOf(snap.Resource)
	if rc.Strategy != StrategyCanary || e.rooted(snap) || len(rc.Steps) == 0 || d.RollbackOf != "" || snap.Trigger == TriggerPlacement || !FlagRelease.OnFor(e.cfg, snap.ProjectID) {
		return n
	}
	if s, err := e.stableFor(ctx, d); err != nil || s == nil {
		return n
	}
	k := canaryReplicas(n, setCanaryScale.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)), max(permille(rc.Steps[0].Weight), 1))
	e.setReplicas(d.ID, k)
	return k
}

// stableFor is the deployment a new one would release next to: the
// resource's Active deployment that is not itself the new version of a
// release still running.
func (e *Engine) stableFor(ctx context.Context, d *domain.Deployment) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployActive}}, store.Page{Limit: 100})
	if err != nil {
		return nil, err
	}
	live, err := e.liveRollouts(ctx, d.EnvironmentID)
	if err != nil {
		return nil, err
	}
	canary := map[string]bool{}
	for _, r := range live {
		if r.State != RolloutDone {
			canary[r.ID] = true
		}
	}
	var best *domain.Deployment
	for _, o := range list.Items {
		if o.ID != d.ID && !canary[o.ID] && (best == nil || o.ID > best.ID) {
			best = o
		}
	}
	return best, nil
}

// liveRollouts lists the releases whose split still matters, of one
// environment ("" for all), in one query.
func (e *Engine) liveRollouts(ctx context.Context, envID string) ([]*Rollout, error) {
	f := store.RecordFilter{Kind: KindRollout, Scope: scopeLive}
	if envID != "" {
		f.ScopeIDs = []string{envID}
	}
	var out []*Rollout
	for p := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range list.Items {
			var r Rollout
			if json.Unmarshal(rec.Data, &r) == nil {
				out = append(out, &r)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		p.After = list.Next
	}
}

// ListRollouts lists an environment's live releases (running, or ended with
// the losing side still draining).
func (e *Engine) ListRollouts(ctx context.Context, envID string) ([]*Rollout, error) {
	return e.liveRollouts(ctx, envID)
}

// routerCan explains what the router lacks for rc ("" when it can).
func (e *Engine) routerCan(ctx context.Context, router string, rc ReleaseConfig) string {
	caps, err := e.RouterCaps(ctx, router)
	if err != nil {
		return "Could not ask the router (" + router + ") whether it can split traffic: " + err.Error() + ". Start the router in Settings → Components, then deploy again."
	}
	if !caps.WeightedBackends {
		return caps.Name + " cannot split traffic between two versions (no weighted_backends capability): bind a router that can (n/caddy, n/nginx, n/traefik, n/envoy) or set the release strategy to rolling."
	}
	if rc.needsSticky() && !caps.SplitSticky {
		return caps.Name + " cannot keep visitors on one version or honour a tester header (no split_sticky capability): turn those off in the release settings or bind a router that has it."
	}
	return ""
}

// RouterCaps asks a router instance what it can do for releases.
func (e *Engine) RouterCaps(ctx context.Context, router string) (RouterCaps, error) {
	if router == "" {
		return RouterCaps{}, errors.New("the service has no router")
	}
	name := router
	if list, err := e.comps.Instances(ctx, KindIngress); err == nil {
		for _, ci := range list {
			if ci.ID == router {
				name = firstOf(ci.Component, ci.Name)
			}
		}
	}
	in, err := e.comps.Ingress(router)
	if err != nil {
		return RouterCaps{Name: name}, err
	}
	res, err := in.GetCapabilities(ctx, connect.NewRequest(&ingressv1.GetCapabilitiesRequest{}))
	if err != nil {
		return RouterCaps{Name: name}, err
	}
	c := res.Msg.GetCapabilities()
	return RouterCaps{Name: name, WeightedBackends: c.GetWeightedBackends(), SplitSticky: c.GetSplitSticky()}, nil
}
