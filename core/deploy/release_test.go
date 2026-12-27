package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
)

// ---- harness: the deploy world with a router that can be made to fail ----

// relSpy wraps the spy: its router can refuse route changes, and it keeps
// the new version's share in every table it accepted.
type relSpy struct {
	*spy
	fail    atomic.Bool
	mu      sync.Mutex
	shares  map[string][]int // deployment id → its permille in each accepted table
	backend string           // the container backend's id, for a world with a supervisor
}

func (s *relSpy) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	s.mu.Lock()
	backend := s.backend
	s.mu.Unlock()
	if backend != "" {
		return supervised{s.spy, backend}.Instances(ctx, kind)
	}
	return s.spy.Instances(ctx, kind)
}

func (s *relSpy) Ingress(id string) (ingressv1connect.IngressServiceClient, error) {
	c, err := s.spy.Ingress(id)
	return &relIngress{c, s}, err
}

func (s *relSpy) sharesOf(id string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.shares[id]...)
}

type relIngress struct {
	ingressv1connect.IngressServiceClient
	s *relSpy
}

func (c *relIngress) ApplyRoutes(ctx context.Context, req *connect.Request[ingressv1.ApplyRoutesRequest]) (*connect.Response[ingressv1.ApplyRoutesResponse], error) {
	if c.s.fail.Load() {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("router restarting (test)"))
	}
	res, err := c.IngressServiceClient.ApplyRoutes(ctx, req)
	if err == nil {
		c.s.mu.Lock()
		for _, rt := range req.Msg.Snapshot.GetHttpRoutes() {
			for _, g := range rt.GetSplit().GetGroups() {
				c.s.shares[g.DeploymentId] = append(c.s.shares[g.DeploymentId], int(g.Permille))
			}
		}
		c.s.mu.Unlock()
	}
	return res, err
}

type relWorld struct {
	*world
	rs      *relSpy
	metrics atomic.Pointer[[2]deploy.Sample] // canary, stable error rates the analyzer reports
	gate    atomic.Bool                      // a deploy freeze: new deploys wait
	logs    func(resourceID, deploymentID, stream string, lines ...string)
}

// newRelWorld boots a world whose service runs v1, ready for a release.
func newRelWorld(t *testing.T, settings map[string]any) (*relWorld, *domain.Deployment) {
	t.Helper()
	w := &relWorld{world: newWorld(t)}
	w.rs = &relSpy{spy: w.spy, shares: map[string][]int{}}
	for k, v := range map[string]any{"release.analysis.interval": 1000, "release.analysis.min_requests": 50} {
		must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	for k, v := range settings {
		must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""))
	}
	w.relBoot()
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	return w, v1
}

func (w *relWorld) relBoot() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runner = jobs.New(w.st, w.cfg)
	w.eng = deploy.New(deploy.Options{Store: w.st, Config: w.cfg, Jobs: w.runner, Components: w.rs, Version: "test", Logger: slog.New(slog.DiscardHandler), Logs: w.logs})
	w.eng.SetReleaseAnalyzer(func(context.Context, *deploy.Rollout, deploy.AnalysisSpec, time.Time, time.Time) (deploy.Sample, deploy.Sample, error) {
		if m := w.metrics.Load(); m != nil {
			return m[0], m[1], nil
		}
		return deploy.Sample{Requests: 1000, OK: true}, deploy.Sample{Requests: 1000, OK: true}, nil
	})
	w.eng.SetGate(func(context.Context, *domain.Deployment, *deploy.Snapshot) (deploy.GateVerdict, error) {
		if w.gate.Load() {
			return deploy.GateVerdict{Wait: true, Reason: "Deploy freeze (test)"}, nil
		}
		return deploy.GateVerdict{}, nil
	})
	w.runner.Start(w.ctx)
	w.eng.Start(w.ctx)
}

func (w *relWorld) restart() {
	w.kill()
	w.relBoot()
}

// release sets the service's config.release for the next deploy.
func (w *relWorld) release(rel string) {
	w.t.Helper()
	w.doc.Resources[w.resID].Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","replicas":2,"domains":[{"host":"` + host + `","port":8080}],"release":` + rel + `}}`)
}

// rollout waits until release id matches ok.
func (w *relWorld) rollout(id string, within time.Duration, what string, ok func(*deploy.Rollout) bool) *deploy.Rollout {
	w.t.Helper()
	var r *deploy.Rollout
	var err error
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if r, err = w.engine().GetRollout(w.ctx, id); err == nil && ok(r) {
			return r
		}
	}
	if r != nil {
		w.t.Fatalf("release %s: want %s; it is %s at step %d (weight %d, target %d): %s %s", id, what, r.State, r.Step, r.Weight, r.Target, r.Message, r.Error)
	}
	w.t.Fatalf("release %s: want %s; read: %v", id, what, err)
	return nil
}

func state(s string) func(*deploy.Rollout) bool {
	return func(r *deploy.Rollout) bool { return r.State == s }
}

func (w *relWorld) act(id string, a deploy.ReleaseAction) *deploy.Rollout {
	w.t.Helper()
	r, err := w.engine().Act(w.ctx, id, a, "Ada")
	must(w.t, err)
	return r
}

const approvalSteps = `{"strategy":"canary","sticky":false,"steps":[{"weight":10,"approval":true},{"weight":50,"approval":true}]}`

// ---- the exit check: a three-step canary walks to done ----

// TestCanaryWalksToDone walks a three-step canary to done: each share is
// applied in order, the new version runs a proportional share of the
// replicas (at least one), then all of them, and the old version drains.
func TestCanaryWalksToDone(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(`{"strategy":"canary","steps":[{"weight":20,"duration":0.3},{"weight":50,"duration":0.3},{"weight":80,"duration":0.3}],
		"analysis":[{"metric":"error_rate"}]}`)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "step 1 at 20%", func(r *deploy.Rollout) bool { return r.Weight == 200 })
	if r.Stable != v1.ID || r.CanaryReplicas != 1 || r.Cookie != "kild_release" {
		t.Fatalf("started %+v: want stable %s, 1 canary replica, sticky", r, v1.ID)
	}
	if n := len(w.workloads(v2.ID)); n != 1 {
		t.Errorf("%d workloads for the canary at 20%%, want 1 (proportional, at least one)", n)
	}
	r = w.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
	if len(r.Runs) == 0 || r.Runs[len(r.Runs)-1].Verdict != deploy.VerdictPass {
		t.Errorf("analysis runs %+v: want passes", r.Runs)
	}
	got, want := w.rs.sharesOf(v2.ID), []int{200, 500, 800, 1000}
	var seen []int
	for i, p := range got {
		if i > 0 && p < got[i-1] {
			t.Fatalf("shares the router took %v: went down", got)
		}
		if len(seen) == 0 || seen[len(seen)-1] != p {
			seen = append(seen, p)
		}
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("shares the router took %v: want %v in order", seen, want)
	}
	w.converged(v2, v1)
	if rt := w.routeOf(); rt.GetSplit() != nil {
		t.Errorf("split %v left on the route after the release ended", rt.GetSplit())
	}
}

// ---- edge cases (docs/30-p3b-build.md, release) ----

func TestRolloutResumesAfterRestart(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(`{"strategy":"canary","sticky":false,"steps":[{"weight":30,"duration":1.5},{"weight":60,"duration":0.3}]}`)
	v2 := w.deploy("v2")
	before := w.rollout(v2.ID, 15*time.Second, "step 1 running", func(r *deploy.Rollout) bool { return !r.StepStart.IsZero() })
	w.restart()
	after, err := w.engine().GetRollout(w.ctx, v2.ID)
	must(t, err)
	if !after.StepStart.Equal(before.StepStart) || after.Step != 0 {
		t.Fatalf("after a restart the step is %d from %s, want 0 from %s (resumed, not restarted)", after.Step, after.StepStart, before.StepStart)
	}
	if w.engine().Replicas(v2.ID) != 1 {
		t.Errorf("after a restart the canary runs %d replicas, want its share (1)", w.engine().Replicas(v2.ID))
	}
	w.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
	w.converged(v2, v1)
}

func TestRolloutAdvanceIdempotent(t *testing.T) {
	t.Parallel()
	w, _ := newRelWorld(t, nil)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "waiting at step 1", state(deploy.RolloutWaiting))
	w.act(v2.ID, deploy.ActPromote)
	r2 := w.rollout(v2.ID, 15*time.Second, "waiting at step 2", func(x *deploy.Rollout) bool { return x.Step == 1 && x.State == deploy.RolloutWaiting })
	for range 3 { // the step-1 tick runs again (a lease that expired, a restart)
		must(t, w.engine().TickAt(w.ctx, v2.ID, r.Generation))
		must(t, w.engine().TickAt(w.ctx, v2.ID, r2.Generation))
	}
	r3, err := w.engine().GetRollout(w.ctx, v2.ID)
	must(t, err)
	if r3.Step != 1 || r3.Weight != 500 || r3.Generation != r2.Generation {
		t.Fatalf("after repeated ticks: step %d weight %d gen %d, want step 1 at 500 gen %d", r3.Step, r3.Weight, r3.Generation, r2.Generation)
	}
	if _, err := w.engine().Act(w.ctx, v2.ID, deploy.ActResume, "Ada"); !errors.Is(err, deploy.ErrRolloutState) {
		t.Errorf("resume of a release that is not paused: %v, want ErrRolloutState", err)
	}
}

// runAbort runs a canary whose analysis fails at its first step.
func runAbort(t *testing.T) (*relWorld, *domain.Deployment, *domain.Deployment, *deploy.Rollout) {
	w, v1 := newRelWorld(t, nil)
	w.metrics.Store(&[2]deploy.Sample{{Value: 12, Requests: 400, OK: true}, {Value: 0.5, Requests: 4000, OK: true}})
	w.release(`{"strategy":"canary","steps":[{"weight":25,"duration":0.3},{"weight":100,"duration":0.3}],"analysis":[{"metric":"error_rate"}]}`)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "aborted", state(deploy.RolloutAborted))
	return w, v1, v2, r
}

// TestCanaryAutoAborts is the second exit check: analysis fails, the
// release aborts by itself and the old version serves everything.
func TestCanaryAutoAborts(t *testing.T) {
	t.Parallel()
	w, v1, v2, r := runAbort(t)
	if !strings.Contains(r.Reason, "Analysis failed") || !strings.Contains(r.Reason, "error_rate") {
		t.Errorf("reason %q: want the failed metric", r.Reason)
	}
	w.converged(v1, v2)
}

func TestAbortZeroesWeightFirst(t *testing.T) {
	t.Parallel()
	w, v1, v2, _ := runAbort(t)
	w.waitState(v2.ID, domain.DeployRemoved, 10*time.Second)
	got := w.rs.sharesOf(v2.ID)
	if len(got) == 0 || got[len(got)-1] != 0 {
		t.Fatalf("the canary's shares the router took: %v; want 0 last, before it was stopped", got)
	}
	_ = v1
}

func TestAbortDrainsConnections(t *testing.T) {
	t.Parallel()
	w, v1, v2, _ := runAbort(t)
	w.converged(v1, v2) // fails on any SIGTERM to a replica the router still sent new requests to
}

func TestSplitApplyFailureKeepsStep(t *testing.T) {
	t.Parallel()
	w, _ := newRelWorld(t, nil)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	w.rs.fail.Store(true)
	w.act(v2.ID, deploy.ActPromote)
	r := w.rollout(v2.ID, 15*time.Second, "an apply error", func(r *deploy.Rollout) bool { return r.ApplyTries >= 2 })
	if r.Step != 0 || r.Weight != 100 || r.Target != 500 || !strings.Contains(r.Error, "router did not take") {
		t.Fatalf("while the router refuses: step %d weight %d target %d error %q; want step 1 kept at 100 with the reason", r.Step, r.Weight, r.Target, r.Error)
	}
	w.rs.fail.Store(false)
	r = w.rollout(v2.ID, 15*time.Second, "step 2", func(r *deploy.Rollout) bool { return r.Step == 1 && r.Weight == 500 })
	if r.Error != "" {
		t.Errorf("error %q kept after the router took the share", r.Error)
	}
}

func TestAnalysisInconclusiveOnLowTraffic(t *testing.T) {
	t.Parallel()
	a := deploy.AnalysisSpec{Metric: deploy.MetricErrorRate}
	res := deploy.Judge(a, deploy.Sample{Value: 50, Requests: 10, OK: true}, deploy.Sample{Value: 0, Requests: 5000, OK: true}, 50)
	if res.Verdict != deploy.VerdictInconclusive || !strings.Contains(res.Why, "min_requests") {
		t.Fatalf("10 requests at 50%% errors: %+v, want inconclusive (never a fail or a pass on so little)", res)
	}
	// Through the machine: inconclusive_limit 0 pauses at once (release.on_inconclusive pause).
	w, _ := newRelWorld(t, map[string]any{"release.analysis.inconclusive_limit": 0})
	w.metrics.Store(&[2]deploy.Sample{{Requests: 3, OK: true}, {Requests: 3, OK: true}})
	w.release(`{"strategy":"canary","steps":[{"weight":25,"duration":0.3},{"weight":100,"duration":0.3}],"analysis":[{"metric":"error_rate"}]}`)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "paused", state(deploy.RolloutPaused))
	if !strings.Contains(r.Message, "inconclusive") || r.Weight != 250 {
		t.Fatalf("paused %q at %d, want the inconclusive reason at 250", r.Message, r.Weight)
	}
	w.act(v2.ID, deploy.ActPromoteFull)
	w.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
}

func TestAnalysisRelativeToStable(t *testing.T) {
	t.Parallel()
	f := func(v float64) *float64 { return &v }
	s := func(v float64) deploy.Sample { return deploy.Sample{Value: v, Requests: 1000, OK: true} }
	for _, c := range []struct {
		name           string
		a              deploy.AnalysisSpec
		canary, stable float64
		want           string
	}{
		{"both slow (a slow database)", deploy.AnalysisSpec{Metric: deploy.MetricLatency}, 900, 800, deploy.VerdictPass},
		{"only the canary slow", deploy.AnalysisSpec{Metric: deploy.MetricLatency}, 900, 500, deploy.VerdictFail},
		{"errors within 1 point", deploy.AnalysisSpec{Metric: deploy.MetricErrorRate}, 5.5, 4.8, deploy.VerdictPass},
		{"errors 2 points worse", deploy.AnalysisSpec{Metric: deploy.MetricErrorRate}, 7, 5, deploy.VerdictFail},
		{"threshold set", deploy.AnalysisSpec{Metric: deploy.MetricErrorRate, Threshold: f(3)}, 7, 5, deploy.VerdictPass},
		{"max caps it", deploy.AnalysisSpec{Metric: deploy.MetricLatency, Max: f(600)}, 650, 600, deploy.VerdictFail},
	} {
		if got := deploy.Judge(c.a, s(c.canary), s(c.stable), 50); got.Verdict != c.want {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
	}
	// Restarts count no requests: never inconclusive for traffic.
	if got := deploy.Judge(deploy.AnalysisSpec{Metric: deploy.MetricRestarts}, deploy.Sample{Value: 2, OK: true}, deploy.Sample{OK: true}, 50); got.Verdict != deploy.VerdictFail {
		t.Errorf("2 restarts vs 0: %+v, want fail", got)
	}
}

func TestNewDeploySupersedes(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	v3 := w.deploy("v3")
	r2 := w.rollout(v2.ID, 15*time.Second, "aborted", state(deploy.RolloutAborted))
	if !strings.Contains(r2.Reason, "superseded by "+v3.ID) {
		t.Errorf("reason %q", r2.Reason)
	}
	r3 := w.rollout(v3.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	if r3.Stable != v1.ID {
		t.Fatalf("v3 released next to %s, want the old version %s (never the aborted canary)", r3.Stable, v1.ID)
	}
	w.waitState(v2.ID, domain.DeployRemoved, 10*time.Second)

	// release.on_new_deploy wait: the next deploy holds until the release ends.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "release.on_new_deploy", "wait", ""))
	v4 := w.waitState(w.deploy("v4").ID, domain.DeployWaiting, 15*time.Second)
	if !strings.Contains(v4.Message, "release.on_new_deploy") {
		t.Errorf("waiting message %q", v4.Message)
	}
	if r, _ := w.engine().GetRollout(w.ctx, v3.ID); r.State != deploy.RolloutWaiting {
		t.Errorf("the running release is %s, want left alone", r.State)
	}
}

func TestGateTimeout(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	must(t, w.engine().DriveAt(w.ctx, v2.ID, r.Deadline.Add(-30*time.Minute))) // inside release.gate.notice
	if r, _ := w.engine().GetRollout(w.ctx, v2.ID); !r.Noticed || r.State != deploy.RolloutWaiting {
		t.Fatalf("an hour before the timeout: noticed %v, %s; want reminded, still waiting", r.Noticed, r.State)
	}
	must(t, w.engine().DriveAt(w.ctx, v2.ID, r.Deadline.Add(time.Second)))
	r = w.rollout(v2.ID, 15*time.Second, "aborted", state(deploy.RolloutAborted))
	if !strings.Contains(r.Reason, "release.gate.timeout") {
		t.Errorf("reason %q", r.Reason)
	}
	w.converged(v1, v2)
}

func TestStrategyNeedsCapability(t *testing.T) {
	t.Parallel()
	res := &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"release":{"strategy":"canary","steps":[{"weight":50,"duration":60}]}}}`)}
	lim := deploy.ReleaseLimits{MaxSteps: 20, MinStep: 10 * time.Second}
	errs := deploy.CheckRelease(res, deploy.RouterCaps{Name: "n/old"}, lim)
	if len(errs) == 0 || errs[0].Path != "config.release.strategy" || !strings.Contains(errs[0].Message, "weighted_backends") {
		t.Fatalf("a router without weighted_backends: %v", errs)
	}
	errs = deploy.CheckRelease(res, deploy.RouterCaps{Name: "n/half", WeightedBackends: true}, lim)
	if len(errs) != 1 || errs[0].Path != "config.release.sticky" {
		t.Fatalf("a router without split_sticky and a sticky release: %v", errs)
	}
	if errs := deploy.CheckRelease(res, deploy.RouterCaps{WeightedBackends: true, SplitSticky: true}, lim); len(errs) != 0 {
		t.Fatalf("a capable router: %v", errs)
	}
	for _, s := range deploy.Strategies(res, deploy.RouterCaps{Name: "n/old"}) {
		if s.Strategy != deploy.StrategyRolling && (s.Available || s.Reason == "") {
			t.Errorf("%s offered on a router that cannot split: %+v", s.Strategy, s)
		}
	}
	tcp := &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":[{"kind":"tcp","port":5432}]}}`)}
	for _, s := range deploy.Strategies(tcp, deploy.RouterCaps{WeightedBackends: true, SplitSticky: true}) {
		if (s.Strategy == deploy.StrategyCanary) == s.Available {
			t.Errorf("TCP service: %+v; want canary unavailable, blue-green available", s)
		}
	}
}

func TestSwitchBackAfterDrain(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(`{"strategy":"blue-green","blueGreen":{"keep":0.3}}`)
	v2 := w.deploy("v2")
	r := w.rollout(v2.ID, 15*time.Second, "waiting for the switch", state(deploy.RolloutWaiting))
	if r.Weight != 0 || r.Header == nil || r.Header.Value == "" || r.CanaryReplicas != 2 {
		t.Fatalf("blue-green before the switch: %+v; want no traffic, a preview header, full size", r)
	}
	if rt := w.routeOf(); rt.GetSplit().GetHeader().GetDeploymentId() != v2.ID {
		t.Errorf("route split %v: want the preview header to reach %s", rt.GetSplit(), v2.ID)
	}
	w.act(v2.ID, deploy.ActSwitch)
	w.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
	w.converged(v2, v1)
	_, err := w.engine().Act(w.ctx, v2.ID, deploy.ActSwitchBack, "Ada")
	var gone deploy.SwitchBackGoneError
	if !errors.As(err, &gone) || !strings.Contains(err.Error(), "roll back") {
		t.Fatalf("switch back after the old version drained: %v; want a SwitchBackGoneError pointing at rollback", err)
	}
}

// TestScaleDuringRollout: a replica change is a new deploy, so it meets the
// running release through release.on_new_deploy (TestNewDeploySupersedes);
// a release keeps the count it started with and its canary share follows it.
func TestScaleDuringRollout(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ n, permille, want int }{
		{2, 50, 1}, {2, 500, 1}, {2, 501, 2}, {10, 250, 3}, {10, 1, 1}, {1, 1000, 1}, {5, 1000, 5}, {4, 0, 1},
	} {
		if got := deploy.CanaryReplicas(c.n, "proportional", max(c.permille, 1)); got != c.want {
			t.Errorf("%d replicas at %d permille: %d, want %d", c.n, c.permille, got, c.want)
		}
	}
	if got := deploy.CanaryReplicas(6, "full", 100); got != 6 {
		t.Errorf("full scale: %d, want 6", got)
	}
}

func TestSleepAbortsRollout(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	d, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	if d.ID != v1.ID || d.State != domain.DeploySleeping {
		t.Fatalf("slept %s %s, want the old version %s asleep", d.ID, d.State, v1.ID)
	}
	r := w.rollout(v2.ID, 15*time.Second, "aborted", state(deploy.RolloutAborted))
	if !strings.Contains(r.Reason, "sleep") {
		t.Errorf("reason %q", r.Reason)
	}
	w.waitState(v2.ID, domain.DeployRemoved, 10*time.Second)
	if got := w.rs.sharesOf(v2.ID); len(got) == 0 || got[len(got)-1] != 0 {
		t.Errorf("shares %v: want 0 before the new version stopped", got)
	}
}

func TestStepClockSkew(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	r := &deploy.Rollout{State: deploy.RolloutProgressing, StepStart: start, Steps: []deploy.ReleaseStep{{Weight: 10, Duration: 60}}}
	if got := r.Remaining(start.Add(-time.Hour)); got != time.Minute {
		t.Errorf("clock an hour behind the step start: %s left, want the whole minute (never shorter)", got)
	}
	if got := r.Remaining(start.Add(30 * time.Second)); got != 30*time.Second {
		t.Errorf("halfway: %s left", got)
	}
	// Through the machine: a tick that reads a clock before the step began does not end it.
	w, _ := newRelWorld(t, nil)
	w.release(`{"strategy":"canary","sticky":false,"steps":[{"weight":10,"duration":30},{"weight":100,"duration":30}]}`)
	v2 := w.deploy("v2")
	x := w.rollout(v2.ID, 15*time.Second, "step 1 running", func(r *deploy.Rollout) bool { return !r.StepStart.IsZero() })
	must(t, w.engine().DriveAt(w.ctx, v2.ID, x.StepStart.Add(-time.Hour)))
	if y, _ := w.engine().GetRollout(w.ctx, v2.ID); y.Step != 0 || y.Weight != 100 {
		t.Fatalf("after a tick with the clock behind: step %d weight %d, want step 1 kept", y.Step, y.Weight)
	}
}

func TestStepsValidation(t *testing.T) {
	t.Parallel()
	lim := deploy.ReleaseLimits{MaxSteps: 3, MinStep: 10 * time.Second}
	for _, c := range []struct {
		rel, path string
	}{
		{`{"strategy":"canary"}`, "config.release.steps"},
		{`{"strategy":"canary","steps":[{"weight":10,"duration":60},{"weight":20,"duration":60},{"weight":30,"duration":60},{"weight":40,"duration":60}]}`, "config.release.steps"},
		{`{"strategy":"canary","steps":[{"weight":0,"duration":60}]}`, "config.release.steps.0.weight"},
		{`{"strategy":"canary","steps":[{"weight":101,"duration":60}]}`, "config.release.steps.0.weight"},
		{`{"strategy":"canary","steps":[{"weight":12.25,"duration":60}]}`, "config.release.steps.0.weight"},
		{`{"strategy":"canary","steps":[{"weight":50,"duration":60},{"weight":25,"duration":60}]}`, "config.release.steps.1.weight"},
		{`{"strategy":"canary","steps":[{"weight":50,"duration":5}]}`, "config.release.steps.0.duration"},
		{`{"strategy":"canary","steps":[{"weight":50}]}`, "config.release.steps.0.duration"},
		{`{"strategy":"canary","steps":[{"weight":50,"duration":60}],"header":{"name":"X-Test","value":"short"}}`, "config.release.header.value"},
		{`{"strategy":"canary","steps":[{"weight":50,"duration":60}],"analysis":[{"metric":"cpu"}]}`, "config.release.analysis.0.metric"},
		{`{"strategy":"canary","steps":[{"weight":50,"duration":60}],"analysis":[{"metric":"error_rate","fromStep":2}]}`, "config.release.analysis.0.fromStep"},
		{`{"strategy":"sideways"}`, "config.release.strategy"},
		{`{"strategy":"blue-green","onFailure":"explode"}`, "config.release.onFailure"},
	} {
		var rc deploy.ReleaseConfig
		must(t, json.Unmarshal([]byte(c.rel), &rc))
		errs := deploy.ValidateRelease(rc, lim)
		found := false
		for _, e := range errs {
			found = found || e.Path == c.path
		}
		if !found {
			t.Errorf("%s: %v, want an error at %s", c.rel, errs, c.path)
		}
	}
	var ok deploy.ReleaseConfig
	must(t, json.Unmarshal([]byte(`{"strategy":"canary","steps":[{"weight":5,"duration":600},{"weight":25,"approval":true},{"weight":100,"duration":10}]}`), &ok))
	if errs := deploy.ValidateRelease(ok, lim); len(errs) != 0 {
		t.Errorf("a valid canary: %v", errs)
	}
}

func TestDefaultRolling(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{``, `{}`, `{"config":{}}`, `{"config":{"release":null}}`, `{"config":{"release":{}}}`, `{"config":{"release":"nope"}}`} {
		if got := deploy.ReleaseOf(&domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(spec)}).Strategy; got != deploy.StrategyRolling {
			t.Errorf("spec %q: %s, want rolling", spec, got)
		}
	}
	// A service with no release deploys as before: no release record.
	w, v1 := newRelWorld(t, nil)
	v2 := w.waitState(w.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	w.converged(v2, v1)
	if _, err := w.engine().GetRollout(w.ctx, v2.ID); err == nil {
		t.Error("a rolling deploy made a release record")
	}
}

func TestCanaryNeedsAlwaysOn(t *testing.T) {
	t.Parallel()
	caps := deploy.RouterCaps{WeightedBackends: true, SplitSticky: true}
	for _, spec := range []string{`{"config":{"sleepWhenIdle":true}}`, `{"config":{"cronSchedule":"*/5 * * * *"}}`} {
		for _, s := range deploy.Strategies(&domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(spec)}, caps) {
			if s.Strategy != deploy.StrategyRolling && s.Available {
				t.Errorf("%s: %s offered; a service that is not always on cannot split traffic", spec, s.Strategy)
			}
		}
	}
	if s := deploy.Strategies(&domain.Resource{Kind: domain.KindFunction}, caps); s[2].Available || !strings.Contains(s[2].Reason, "functions") {
		t.Errorf("a function: %+v, want rolling only, with the reason", s)
	}
}

// TestFreezeDuringRollout: the deploy gate (a freeze, a window) is asked once,
// before the deploy starts; a freeze that begins mid-release does not strand
// it half-way.
func TestFreezeDuringRollout(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	w.release(`{"strategy":"canary","sticky":false,"steps":[{"weight":30,"duration":0.3},{"weight":60,"duration":0.3}]}`)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "started", func(r *deploy.Rollout) bool { return r.Weight > 0 })
	w.gate.Store(true)
	w.rollout(v2.ID, 15*time.Second, "done during the freeze", state(deploy.RolloutDone))
	w.converged(v2, v1)
	v3 := w.waitState(w.deploy("v3").ID, domain.DeployWaiting, 15*time.Second) // new deploys do wait
	if v3.Message != "Deploy freeze (test)" {
		t.Errorf("v3 waits for %q", v3.Message)
	}
}
