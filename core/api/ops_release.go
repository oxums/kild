package api

// Blue-green and canary releases (D196, core/deploy/release*.go): the
// rollout of a deployment, its actions, the strategies a service can use,
// and the metrics its analysis reads (kQL, D155).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry/ql"
)

// RolloutView is a release as the rollout bar shows it.
type RolloutView struct {
	deploy.Rollout
	RemainingMs int64 `json:"remainingMs" doc:"Time left in the current timed step (0 when none)."`
	ServerTime  int64 `json:"serverTime" doc:"The server's clock (ms since the epoch), so a countdown is right whatever the client's clock says."`
}

func rolloutView(r *deploy.Rollout) RolloutView {
	now := time.Now()
	return RolloutView{Rollout: *r, RemainingMs: r.Remaining(now).Milliseconds(), ServerTime: now.UnixMilli()}
}

// ReleaseSupport is what a service can do for releases with its router.
type ReleaseSupport struct {
	Strategies []deploy.StrategySupport `json:"strategies"`
	Router     string                   `json:"router,omitempty" doc:"The router component that would split the traffic."`
	MaxSteps   int                      `json:"maxSteps" doc:"release.steps.max"`
	MinStepMs  int64                    `json:"minStepMs" doc:"release.step.min_duration"`
	Notice     string                   `json:"notice" doc:"Shown next to the strategy: both versions share the service's data while a release runs."`
}

const releaseNotice = "During a release both versions run at once and share the same databases, buckets and queues: keep schema changes backwards compatible (expand, then contract)."

func init() {
	for _, e := range []notify.EventType{
		{Name: "release.progress", Group: "Deployments", Title: "Release progress", Description: "A blue-green or canary release started, was promoted or finished.", Severity: notify.Info},
		{Name: "release.attention", Group: "Deployments", Title: "A release needs you", Description: "A release waits for approval, paused, cannot apply its traffic share or failed its analysis.", Severity: notify.Warning},
		{Name: "release.aborted", Group: "Deployments", Title: "Release aborted", Description: "A release was aborted: the old version serves every request again.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(e)
	}
}

func (s *Server) registerRelease() {
	tags := []string{"Releases"}
	s.deploy.SetReleaseNotify(s.releaseNotify)
	s.deploy.SetReleaseAnalyzer(s.releaseAnalyze)

	huma.Register(s.api, huma.Operation{OperationID: "get-rollout", Method: http.MethodGet, Path: "/v1/deployments/{id}/rollout", Tags: tags,
		Summary: "A deployment's blue-green or canary release",
		Description: "Steps, the share the routers confirmed (`weight`, permille) and the one being applied (`target`), state, analysis runs, and what failed. " +
			"404 when the deployment was not released next to an older one (a rolling deploy). Live: `rollout.updated` events on the `env.<id>` topic of GET /v1/live, carrying the rollout."},
		func(ctx context.Context, in *idPath) (*struct{ Body RolloutView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.deployment(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			r, err := s.deploy.GetRollout(ctx, in.ID)
			if err != nil {
				return nil, s.releaseErr(err)
			}
			return &struct{ Body RolloutView }{rolloutView(r)}, nil
		})

	type actIn struct {
		ID     string `path:"id" doc:"The new version's deployment id."`
		Action string `path:"action" enum:"promote,promote-full,pause,resume,abort,switch,switch-back" doc:"promote: end this step now. promote-full: skip every step left. switch and switch-back: blue-green."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "act-rollout", Method: http.MethodPost, Path: "/v1/deployments/{id}/rollout/{action}", Tags: tags,
		Summary: "Promote, pause, resume, abort or switch a release",
		Description: "Needs deploy permission. 409 `release_state` when the release's state does not allow it (the detail says why); 409 `switch_back_gone` when a blue-green release's old version was already removed (roll back to it instead). " +
			"Every action is in the audit log as release.<action>."},
		func(ctx context.Context, in *actIn) (*struct{ Body RolloutView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			by := "someone"
			if p.User != nil {
				by = firstNonEmpty(p.User.Name, p.User.Email)
			}
			r, err := s.deploy.Act(ctx, d.ID, deploy.ReleaseAction(in.Action), by)
			if err != nil {
				return nil, s.releaseErr(err)
			}
			if err := audit.Record(ctx, s.st, audit.Entry{Action: "release." + in.Action, TargetKind: "deployment", TargetID: d.ID, ProjectID: r.ProjectID,
				Meta: map[string]any{"environmentId": r.EnvironmentID, "resourceId": r.ResourceID, "step": r.Step, "weight": r.Weight, "state": r.State}}); err != nil {
				s.log.Warn("audit release action", "err", err)
			}
			return &struct{ Body RolloutView }{rolloutView(r)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-environment-rollouts", Method: http.MethodGet, Path: "/v1/environments/{id}/rollouts", Tags: tags,
		Summary:     "An environment's running releases",
		Description: "Releases whose traffic split still shapes the routes: running ones, and ended ones until the losing version is removed. One query."},
		func(ctx context.Context, in *idPath) (*struct{ Body []RolloutView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.deploy.ListRollouts(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := make([]RolloutView, 0, len(list))
			for _, r := range list {
				out = append(out, rolloutView(r))
			}
			return &struct{ Body []RolloutView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-release-support", Method: http.MethodGet, Path: "/v1/resources/{id}/release", Tags: tags,
		Summary:     "The release strategies a service can use",
		Description: "Rolling, blue-green and canary, each available or not with the reason and what to change (the router's weighted_backends and split_sticky capabilities, TCP and UDP ports, sleep when idle, cron), and the step limits."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body ReleaseSupport }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, head, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			caps := s.routerCapsFor(ctx, e, head.Document, r)
			lim := deploy.ReleaseLimitsFor(s.cfg, e.ProjectID, e.ID)
			return &struct{ Body ReleaseSupport }{ReleaseSupport{Strategies: deploy.Strategies(r, caps), Router: caps.Name,
				MaxSteps: lim.MaxSteps, MinStepMs: lim.MinStep.Milliseconds(), Notice: releaseNotice}}, nil
		})
}

// releaseErr maps the release machine's errors to problems people can act on.
func (s *Server) releaseErr(err error) error {
	var gone deploy.SwitchBackGoneError
	switch {
	case errors.As(err, &gone):
		return problem(http.StatusConflict, "switch_back_gone", "The old version is gone", upperFirst(gone.Error())+".")
	case errors.Is(err, deploy.ErrRolloutState):
		return problem(http.StatusConflict, "release_state", "Not now", upperFirst(err.Error())+".")
	case errors.Is(err, store.ErrNotFound):
		return problem(http.StatusNotFound, "no_release", "No release",
			"This deployment was not released next to an older version: it deployed rolling (the service's release strategy, or nothing was running yet). Set Settings → Deploy → Release to blue-green or canary for the next deploy.")
	}
	return s.fail(err)
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// routerCapsFor asks the router a resource deploys to what it can do; a
// router that does not answer counts as unable, with its error in the name.
func (s *Server) routerCapsFor(ctx context.Context, e *domain.Environment, doc *domain.Document, r *domain.Resource) deploy.RouterCaps {
	router, err := s.deploy.RouterFor(ctx, e.ProjectID, e.ID, doc, r)
	if err != nil || router == "" {
		return deploy.RouterCaps{Name: "no router"}
	}
	caps, err := s.deploy.RouterCaps(ctx, router)
	if err != nil {
		s.log.Debug("router capabilities", "router", router, "err", err)
	}
	return caps
}

// checkReleaseStage refuses at stage a release the service or its router
// cannot run (TestStrategyNeedsCapability), with the merged config: a patch
// that only turns on sleep when idle is refused too while a canary is set.
func (s *Server) checkReleaseStage(ctx context.Context, e *domain.Environment, doc *domain.Document, cur *domain.Resource, patch map[string]any) error {
	touches := false
	for _, k := range []string{"release", "sleepWhenIdle", "cronSchedule", "domains"} {
		_, ok := patch[k]
		touches = touches || ok
	}
	if !touches {
		return nil
	}
	var spec map[string]any
	_ = json.Unmarshal(cur.Spec, &spec)
	if spec == nil {
		spec = map[string]any{}
	}
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	for k, v := range patch {
		if v == nil {
			delete(cfg, k)
		} else {
			cfg[k] = v
		}
	}
	spec["config"] = cfg
	merged := *cur
	merged.Spec = mustJSON(spec)
	if deploy.ReleaseOf(&merged).Strategy == deploy.StrategyRolling {
		return nil
	}
	caps := s.routerCapsFor(ctx, e, doc, &merged)
	errs := deploy.CheckRelease(&merged, caps, deploy.ReleaseLimitsFor(s.cfg, e.ProjectID, e.ID))
	if len(errs) == 0 {
		return nil
	}
	msgs := make([]string, len(errs))
	for i, fe := range errs {
		msgs[i] = fe.Error()
	}
	return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(msgs, "; "))
}

// checkReleaseConfig checks config.release field by field at the instance's
// limits, where no environment is known (checkConfig).
func (s *Server) checkReleaseConfig(cfg map[string]any) error {
	raw, ok := cfg["release"]
	if !ok || raw == nil {
		return nil
	}
	var rc deploy.ReleaseConfig
	if err := remarshal(raw, &rc); err != nil {
		return fmt.Errorf("%w: config.release: %v. Write it as {\"strategy\": \"canary\", \"steps\": [{\"weight\": 5, \"duration\": 600}]}", store.ErrInvalid, err)
	}
	for i, a := range rc.Analysis {
		if err := oneReleaseQuery(a.Query); a.Metric == deploy.MetricQuery && err != nil {
			return fmt.Errorf("%w: config.release.analysis.%d.query: %v", store.ErrInvalid, i, err)
		}
	}
	errs := deploy.ValidateRelease(rc, deploy.ReleaseBounds) // the project's limits: checkReleaseStage
	if len(errs) == 0 {
		return nil
	}
	msgs := make([]string, len(errs))
	for i, fe := range errs {
		msgs[i] = fe.Error()
	}
	return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(msgs, "; "))
}

// oneReleaseQuery refuses a query with several graphs: the check reads one number per version.
func oneReleaseQuery(q string) error {
	return ql.One(q, "a release check compares", "Add a check for each of the others.")
}

// releaseNotify sends a release's news through core/notify.
func (s *Server) releaseNotify(ctx context.Context, r *deploy.Rollout, kind, text string) {
	if s.p2.notify == nil {
		return
	}
	ev, sev := "release.progress", notify.Info
	switch kind {
	case "aborted":
		ev, sev = "release.aborted", notify.Warning
	case "paused", "reminder", "error", "analysis", "timeout":
		ev, sev = "release.attention", notify.Warning
	}
	name := r.ResourceID
	if head, err := s.st.GetRevision(ctx, r.EnvironmentID, 0); err == nil {
		if res := head.Document.Resources[r.ResourceID]; res != nil {
			name = res.Name
		}
	}
	strategy := "Canary"
	if r.Strategy == deploy.StrategyBlueGreen {
		strategy = "Blue-green"
	}
	n := notify.Notification{Event: ev, Severity: sev, ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, ResourceID: r.ResourceID,
		Title: fmt.Sprintf("%s release of %s: %s", strategy, name, kind), Body: text, Link: "/p/" + r.ProjectID + "/e/" + r.EnvironmentID,
		DedupKey: fmt.Sprintf("release:%s:%s:%d", r.ID, kind, r.Generation),
		Fields:   map[string]string{"Share": fmt.Sprintf("%g%%", float64(r.Weight)/10), "Step": fmt.Sprintf("%d of %d", r.Step+1, len(r.Steps))}}
	if err := s.p2.notify.Send(ctx, n); err != nil {
		s.log.Warn("release notification not sent", "release", r.ID, "err", err)
	}
}

// releaseAnalyze measures one analysis metric for both versions over the
// same window, grouped by deployment: a request count, then the metric.
func (s *Server) releaseAnalyze(ctx context.Context, r *deploy.Rollout, a deploy.AnalysisSpec, from, to time.Time) (deploy.Sample, deploy.Sample, error) {
	byDep := func(q string) (map[string]float64, error) {
		res, err := s.runQuery(ctx, r.ProjectID, r.ResourceID, QueryInput{Query: q, Environment: r.EnvironmentID, Start: from.UnixMilli(), End: max(to.UnixMilli(), from.UnixMilli()+1), Whole: true})
		if err != nil {
			return nil, err
		}
		out := map[string]float64{}
		for _, se := range res.Series {
			if n := len(se.Points); n > 0 {
				out[se.Labels["deployment"]] += se.Points[n-1][1]
			}
		}
		return out, nil
	}
	counts, err := byDep("http rollup count by deployment")
	if err != nil {
		return deploy.Sample{}, deploy.Sample{}, err
	}
	var values map[string]float64
	switch a.Metric {
	case deploy.MetricErrorRate:
		errs, err := byDep("http{http_status>=500} rollup count by deployment")
		if err != nil {
			return deploy.Sample{}, deploy.Sample{}, err
		}
		values = map[string]float64{}
		for dep, n := range counts {
			if n > 0 {
				values[dep] = errs[dep] / n * 100
			}
		}
	case deploy.MetricLatency:
		p := a.Percentile
		if p == 0 {
			p = 95
		}
		if values, err = byDep(fmt.Sprintf("http rollup histogram(total_duration) by deployment | quantile(%g)", p)); err != nil {
			return deploy.Sample{}, deploy.Sample{}, err
		}
	default: // query: the user's own, grouped by deployment
		q := a.Query
		if a.SavedQuery != "" { // by id, so a rename never breaks it (D280)
			if q, err = s.savedQueryText(ctx, a.SavedQuery, r.ProjectID, "", true); err != nil {
				return deploy.Sample{}, deploy.Sample{}, err
			}
		}
		if err := oneReleaseQuery(q); err != nil { // a saved query may have grown graphs since
			return deploy.Sample{}, deploy.Sample{}, err
		}
		if values, err = byDep(q); err != nil {
			return deploy.Sample{}, deploy.Sample{}, err
		}
	}
	sample := func(dep string) deploy.Sample {
		v, ok := values[dep]
		return deploy.Sample{Value: v, Requests: int64(counts[dep]), OK: ok}
	}
	return sample(r.ID), sample(r.Stable), nil
}

// The service form's Release field (Settings → Deploy). The web widget
// "release" draws it (web/src/release/ReleaseField.tsx); checkReleaseConfig
// and checkReleaseStage check it with the instance's limits.
var releaseProp = x{"x-kild-impact": "none", "type": "object", "title": "Release",
	"description": "How a new version takes traffic: rolling (all at once, once healthy), blue-green (next to the old one, then switched) or canary (a share in steps, checked against the old one).",
	"properties": x{
		"strategy":  x{"type": "string", "enum": []string{"rolling", "blue-green", "canary"}, "default": "rolling"},
		"steps":     x{"type": "array", "items": x{"type": "object"}},
		"analysis":  x{"type": "array", "items": x{"type": "object"}},
		"onFailure": x{"type": "string", "enum": []string{"abort", "pause"}},
		"sticky":    x{"type": "boolean"},
		"header":    x{"type": "object"},
		"blueGreen": x{"type": "object"},
	},
	"x-ui": x{"widget": "release", "group": "Deploy", "order": 0.5, "docs": docs + "#releases"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"release": releaseProp}) }
