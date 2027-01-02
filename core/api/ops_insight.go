package api

// Right-sizing and the capacity planner (D214, D267 to D270): the API around
// core/insight. Suggestions are computed per environment by a background job
// (insight.interval) and on demand when the kept ones are older than
// insight.cache.max_age, from four metrics queries grouped by service
// (insight.Gather), and kept in one insight.suggestion record per
// environment. Staging is the ordinary draft edit (s.stage), so review,
// instant apply rules, quotas at admission and confirmation all hold; a
// suggestion never applies itself. Capacity is for instance admins: per
// node, capacity against limits, reservations and use, will-it-fit and the
// disk forecast. Live: insight.updated on env.<id>.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/insight"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/quota"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	telemetryv1 "github.com/oxums/kild/gen/kild/telemetry/v1"
)

const (
	kindInsightResult    = "insight.suggestion" // id: environment id; scope project
	kindInsightDismissal = "insight.dismissal"  // id: suggestion id; scope environment
	kindInsightOOM       = "insight.oom"        // id: resource id; scope environment: kills the deploy engine saw
	jobInsightTick       = "insight.tick"       // self-rebooking: every environment's suggestions
	insightOOMKeep       = 50                   // kill times kept per resource (the window needs only the recent ones)
)

var (
	setInsightRecent = config.NewDuration("insight.capacity.recent", 5*time.Minute, config.GroupOf("Right-sizing and capacity"), config.UnitOf("ms"), config.Range(30_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Current use over", "Capacity reads each workload's latest sample within this long. Raise it when metrics are stored less often (telemetry.metrics.store_interval)."))
	setInsightTimeout = config.NewDuration("insight.capacity.timeout", 5*time.Second, config.GroupOf("Right-sizing and capacity"), config.UnitOf("ms"), config.Range(500, 60_000), config.IsAdvanced(),
		config.Desc("Node answer timeout", "How long each container backend may take to report its host's size before Capacity shows it as unknown."))
)

// insightMetricsOverride replaces the telemetry store in tests (insight_export_test.go).
var insightMetricsOverride insight.Metrics

func (s *Server) insightMetrics() (insight.Metrics, bool) {
	if insightMetricsOverride != nil {
		return insightMetricsOverride, true
	}
	c, ok := s.telemetryClient()
	if !ok {
		return nil, false
	}
	return qlStore{c}, true
}

// insightState is the per-server state: one computation per environment at a time, and folder sizes.
type insightState struct {
	mu      sync.Mutex
	running map[string]chan struct{}
	dirs    map[string]dirSize
}

type dirSize struct {
	bytes   float64
	at      time.Time
	err     string
	walking bool
}

var insightStates sync.Map // *Server → *insightState (no field on Server: api.go is shared)

func (s *Server) insight() *insightState {
	v, _ := insightStates.LoadOrStore(s, &insightState{running: map[string]chan struct{}{}, dirs: map[string]dirSize{}})
	return v.(*insightState)
}

func (s *Server) registerInsight() {
	if s.jobs != nil {
		s.jobs.Handle(jobInsightTick, s.insightTickJob)
	}
	s.registerInsightOps()
}

// startInsight books the first background computation.
func (s *Server) startInsight(ctx context.Context) {
	if s.jobs == nil {
		return
	}
	if err := s.bookInsightTick(ctx, time.Now()); err != nil {
		s.log.Warn("insight: first refresh not booked; suggestions are computed when opened", "err", err)
	}
}

func (s *Server) bookInsightTick(ctx context.Context, now time.Time) error {
	every := insight.SetTick.Get(s.cfg, config.Instance)
	next := now.Truncate(every).Add(every)
	_, err := jobs.Enqueue(ctx, s.st, s.cfg, jobInsightTick, nil, jobs.UniqueKey("insight:tick:"+strconv.FormatInt(next.Unix(), 10)), jobs.At(next), jobs.MaxAttempts(1))
	return err
}

func (s *Server) insightTickJob(ctx context.Context, _ *domain.Job) error {
	now := time.Now()
	defer func() {
		if err := s.bookInsightTick(context.WithoutCancel(ctx), now); err != nil {
			s.log.Error("insight: booking the next refresh failed", "err", err)
		}
	}()
	if !insight.Flag.On(s.cfg, config.Instance) {
		return nil
	}
	for _, env := range s.index.envIDs(ctx) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !insight.Flag.OnFor(s.cfg, s.projectOf(ctx, env)) {
			continue
		}
		if _, err := s.computeInsight(store.WithActor(ctx, "system"), env); err != nil {
			s.log.Info("insight: suggestions not computed", "environment", env, "err", err)
		}
	}
	return nil
}

// ---- OOM kills heard from the deploy engine ----

// watchOOM wraps the deploy engine's log sink: a [kild:killed] line about
// memory (deploy.IsOOMText) is an out-of-memory kill of the whole workload,
// which the oom_kills counter misses when the container dies with its cgroup.
func (s *Server) watchOOM(next func(resID, depID, stream string, lines ...string)) func(resID, depID, stream string, lines ...string) {
	return func(resID, depID, stream string, lines ...string) {
		next(resID, depID, stream, lines...)
		for _, l := range lines {
			if strings.HasPrefix(l, "[kild:killed]") && deploy.IsOOMText(l) {
				at := time.Now().UnixMilli()
				go s.recordOOM(context.Background(), resID, at) // never block the log path
				return
			}
		}
	}
}

func (s *Server) recordOOM(ctx context.Context, resID string, at int64) {
	env, err := s.index.env(ctx, resID)
	if err != nil || env == "" {
		return
	}
	var times []int64
	if r, err := s.st.GetRecord(ctx, kindInsightOOM, resID); err == nil {
		_ = json.Unmarshal(r.Data, &times) // a damaged list starts again
	}
	times = append(times, at)
	if len(times) > insightOOMKeep {
		times = times[len(times)-insightOOMKeep:]
	}
	if err := s.st.PutRecord(store.WithActor(ctx, "system"), &store.Record{Kind: kindInsightOOM, ID: resID, Scope: "environment", ScopeID: env, Data: mustJSON(times)}); err != nil {
		s.log.Warn("insight: an out-of-memory kill was not recorded", "resource", resID, "err", err)
		return
	}
	// The raise shows at once; a crash loop shares one computation per environment.
	if _, err := s.computeInsight(ctx, env); err != nil && !errors.Is(err, errNoStore) {
		s.log.Info("insight: not recomputed after an out-of-memory kill", "environment", env, "err", err)
	}
}

// ---- computing ----

// insightServices reads what Suggest needs from an environment's document.
func insightServices(doc *domain.Document) []insight.Service {
	var out []insight.Service
	if doc == nil {
		return out
	}
	for id, r := range doc.Resources {
		switch r.Kind {
		case domain.KindService, domain.KindDatabase, domain.KindCron:
		default:
			continue
		}
		var spec struct {
			Config struct {
				MemoryLimit         float64 `json:"memoryLimit"`
				CPULimit            float64 `json:"cpuLimit"`
				Replicas            float64 `json:"replicas"`
				SleepWhenIdle       bool    `json:"sleepWhenIdle"`
				CronSchedule        string  `json:"cronSchedule"`
				MemoryKillThreshold bool    `json:"memoryKillThreshold"`
				MemorySizeRuntimes  *bool   `json:"memorySizeRuntimes"`
				Domains             []struct {
					Kind string `json:"kind"`
				} `json:"domains"`
			} `json:"config"`
		}
		_ = json.Unmarshal(r.Spec, &spec) // a malformed spec reads as defaults, as everywhere
		c := spec.Config
		sv := insight.Service{ID: id, Name: r.Name, Kind: string(r.Kind), MemoryLimit: c.MemoryLimit, CPULimit: c.CPULimit,
			Replicas: max(1, int(c.Replicas)), SleepWhenIdle: c.SleepWhenIdle, SelfSizing: selfSizing(r, c.MemoryKillThreshold, c.MemorySizeRuntimes),
			MemoryRange: configRange(r.Kind, "memoryLimit"), CPURange: configRange(r.Kind, "cpuLimit")}
		if p := placement.PlacesOf(r); p.Any < 2 && (p.Each || p.Total() > 1) {
			sv.Replicas = 1 // each has a place of its own (D511): "one fewer" would not say where
		} else {
			sv.Replicas = p.Total()
		}
		if c.CronSchedule != "" {
			sv.Kind = string(domain.KindCron)
		}
		for _, d := range c.Domains {
			if d.Kind != "tcp" && d.Kind != "udp" {
				sv.Web = true
			}
		}
		out = append(out, sv)
	}
	return out
}

// selfSizing says why a runtime sizes its heap to the limit ("" when it does not).
func selfSizing(r *domain.Resource, killThreshold bool, sizeRuntimes *bool) string {
	if killThreshold && (sizeRuntimes == nil || *sizeRuntimes) {
		return "Size runtimes to the limit is on"
	}
	for _, k := range []string{"GOMEMLIMIT", "JAVA_TOOL_OPTIONS", "JAVA_OPTS", "_JAVA_OPTIONS", "DOTNET_GCHeapHardLimit"} {
		if _, ok := r.Variables[k]; ok {
			return k + " is set"
		}
	}
	if v, ok := r.Variables["NODE_OPTIONS"]; ok && strings.Contains(v.Value, "max-old-space-size") {
		return "NODE_OPTIONS sets --max-old-space-size"
	}
	return ""
}

// computeInsight recomputes one environment and keeps the result. Concurrent
// callers for one environment share one computation.
func (s *Server) computeInsight(ctx context.Context, envID string) (*insight.Result, error) {
	st := s.insight()
	st.mu.Lock()
	if ch, ok := st.running[envID]; ok {
		st.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.loadInsight(ctx, envID)
	}
	ch := make(chan struct{})
	st.running[envID] = ch
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.running, envID)
		st.mu.Unlock()
		close(ch)
	}()

	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return nil, err
	}
	projectID := s.projectOf(ctx, envID)
	p := insight.ParamsFor(s.cfg, projectID, time.Now())
	p.RequestMetrics = telemetry.RequestMetricsOn(s.cfg)
	services := insightServices(doc)
	prev, _ := s.loadInsight(ctx, envID)
	m, ok := s.insightMetrics()
	if !ok {
		return nil, errNoStore
	}
	usage, err := insight.Gather(ctx, m, p, envID)
	if err != nil {
		return nil, fmt.Errorf("the metrics store did not answer (%w); check it in Settings › Components, then Refresh", err)
	}
	// Kills the deploy engine saw (one listing per environment).
	ooms, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindInsightOOM, Scope: "environment", ScopeIDs: []string{envID}}, store.Page{Limit: 10_000})
	if err != nil {
		return nil, err
	}
	start := p.Now.Add(-p.Window).UnixMilli()
	for _, r := range ooms.Items {
		var times []int64
		_ = json.Unmarshal(r.Data, &times)
		u := usage[r.ID]
		if u == nil {
			u = &insight.Usage{CPU: map[string][]insight.Point{}}
			usage[r.ID] = u
		}
		for _, t := range times {
			if t >= start {
				u.OOMs = append(u.OOMs, t)
			}
		}
		u.OOMs = dedupeTimes(u.OOMs, 2*p.Step.Milliseconds())
	}
	res := insight.Compute(p, envID, services, usage, prev)
	if err := s.st.PutRecord(ctx, &store.Record{Kind: kindInsightResult, ID: envID, Scope: "project", ScopeID: projectID, Data: mustJSON(res)}); err != nil {
		return nil, err
	}
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(envID), Kind: "insight.updated", SubjectID: envID, Time: time.Now(),
		Payload: mustJSON(map[string]any{"computedAt": res.ComputedAt, "count": len(res.Suggestions)})})
	return res, nil
}

// dedupeTimes keeps one time per kill: the counter and the engine's log line see the same kill.
func dedupeTimes(ts []int64, within int64) []int64 {
	slices.Sort(ts)
	out := ts[:0]
	for _, t := range ts {
		if len(out) == 0 || t-out[len(out)-1] > within {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) loadInsight(ctx context.Context, envID string) (*insight.Result, error) {
	r, err := s.st.GetRecord(ctx, kindInsightResult, envID)
	if err != nil {
		return nil, err
	}
	var res insight.Result
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return nil, err
	}
	if res.Rules != insight.Rules { // from before an update: only its staged marks still count
		res.Suggestions, res.ComputedAt = nil, 0
	}
	return &res, nil
}

// ---- views ----

// SuggestionList is an environment's suggestions.
type SuggestionList struct {
	EnvironmentID string                `json:"environmentId"`
	ComputedAt    int64                 `json:"computedAt" doc:"When they were computed (ms)."`
	WindowMs      int64                 `json:"windowMs" doc:"The look-back window (insight.window)."`
	Suggestions   []insight.Suggestion  `json:"suggestions"`
	Notes         []insight.Note        `json:"notes" doc:"Services without a suggestion and why (not enough data…)."`
	Dismissed     []DismissedSuggestion `json:"dismissed" doc:"Hidden by a dismissal, with it."`
	DismissDays   int                   `json:"dismissDays" doc:"How long Dismiss hides one (insight.dismiss.days)."`
}

// DismissedSuggestion is a hidden suggestion and its dismissal.
type DismissedSuggestion struct {
	Suggestion insight.Suggestion `json:"suggestion"`
	Dismissal  insight.Dismissal  `json:"dismissal"`
}

// StagedSuggestion answers a stage.
type StagedSuggestion struct {
	Changeset  *ChangesetView     `json:"changeset"`
	Suggestion insight.Suggestion `json:"suggestion"`
}

func (s *Server) insightOff(projectID string) error {
	if insight.Flag.OnFor(s.cfg, projectID) {
		return nil
	}
	return problem(http.StatusNotFound, "feature_off", "Right-sizing is turned off",
		"Turn it on: kild config set flags.insight true (for the instance, or for this project).")
}

// suggestionsFor lists an environment's suggestions, computing when the kept ones are stale.
func (s *Server) suggestionsFor(ctx context.Context, e *domain.Environment, pr *domain.Project, refresh bool) (*SuggestionList, error) {
	res, err := s.loadInsight(ctx, e.ID)
	maxAge := insight.SetMaxAge.Get(s.cfg, flagsChain(e.ProjectID))
	if err != nil || refresh || time.Since(time.UnixMilli(res.ComputedAt)) > maxAge {
		fresh, cerr := s.computeInsight(ctx, e.ID)
		switch {
		case cerr == nil:
			res = fresh
		case errors.Is(cerr, errNoStore):
			return nil, problem(http.StatusServiceUnavailable, "no_telemetry", "No metrics store is running",
				"Suggestions are computed from stored metrics. Start a telemetry store in Settings › Components (o/victoria; o/fake in development), wait for a few days of metrics, then open this again.")
		case res == nil || res.ComputedAt == 0:
			return nil, problem(http.StatusServiceUnavailable, "insight_failed", "Suggestions could not be computed", cerr.Error())
		default:
			s.log.Info("insight: showing kept suggestions", "environment", e.ID, "err", cerr)
		}
	}
	dis, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindInsightDismissal, Scope: "environment", ScopeIDs: []string{e.ID}}, store.Page{Limit: 10_000})
	if err != nil {
		return nil, err
	}
	byID := map[string]*insight.Dismissal{}
	for _, r := range dis.Items {
		var d insight.Dismissal
		if json.Unmarshal(r.Data, &d) == nil {
			byID[r.ID] = &d
		}
	}
	p := insight.ParamsFor(s.cfg, e.ProjectID, time.Now())
	out := &SuggestionList{EnvironmentID: e.ID, ComputedAt: res.ComputedAt, WindowMs: p.Window.Milliseconds(), Suggestions: []insight.Suggestion{}, Notes: res.Notes,
		Dismissed: []DismissedSuggestion{}, DismissDays: insight.SetDismissDays.Get(s.cfg, flagsChain(e.ProjectID))}
	if out.Notes == nil {
		out.Notes = []insight.Note{}
	}
	sgs := slices.Clone(res.Suggestions)
	s.annotateQuota(ctx, e, pr, sgs)
	for _, sg := range sgs {
		if d := byID[sg.ID]; insight.Hidden(sg, d, p.Now) {
			out.Dismissed = append(out.Dismissed, DismissedSuggestion{Suggestion: sg, Dismissal: *d})
			continue
		}
		out.Suggestions = append(out.Suggestions, sg)
	}
	return out, nil
}

func flagsChain(projectID string) config.Chain {
	if projectID == "" {
		return config.Instance
	}
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
}

// annotateQuota names the quota a raise would exceed (edge case 6): one
// measurement of the workspace (three queries), only when a raise exists and a limit applies.
func (s *Server) annotateQuota(ctx context.Context, e *domain.Environment, pr *domain.Project, sgs []insight.Suggestion) {
	if pr == nil || s.team.quota == nil {
		return
	}
	raises := false
	for _, sg := range sgs {
		raises = raises || (sg.Direction == insight.Raise || sg.Direction == insight.New) && (sg.Dimension == insight.DimMemory || sg.Dimension == insight.DimCPU)
	}
	if !raises {
		return
	}
	scope := quota.Scope{WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID}
	limited := false
	for _, d := range []quota.Dim{quota.Memory, quota.CPU} {
		if ws, prj := s.team.quota.Limit(scope, d); ws > 0 || prj > 0 {
			limited = true
		}
	}
	if !limited {
		return
	}
	doc, _, err := s.index.state(ctx, e.ID)
	if err != nil || doc == nil {
		return
	}
	rep, err := s.team.quota.Measure(ctx, s.st, pr.WorkspaceID)
	if err != nil {
		return
	}
	for i, sg := range sgs {
		r := doc.Resources[sg.ResourceID]
		dim := map[string]quota.Dim{insight.DimMemory: quota.Memory, insight.DimCPU: quota.CPU}[sg.Dimension]
		if r == nil || dim == "" || sg.Direction == insight.Lower {
			continue
		}
		before := s.team.quota.ResourceUsage(scope, doc, r)[dim]
		after := s.team.quota.ResourceUsage(scope, doc, withConfig(r, sg.Config, sg.Suggested))[dim]
		cur := quota.Use{Workspace: rep.Usage[dim], Project: rep.Projects[pr.ID].Usage[dim]}
		if err := s.team.quota.Allow(ctx, scope, dim, cur, after-before); err != nil {
			var qe *quota.Error
			if errors.As(err, &qe) {
				sgs[i].Quota = qe.Error()
			}
		}
	}
}

// withConfig is r with one config key set, or without it for nil (a copy).
func withConfig(r *domain.Resource, key string, v any) *domain.Resource {
	var spec map[string]any
	_ = json.Unmarshal(r.Spec, &spec)
	if spec == nil {
		spec = map[string]any{}
	}
	cfg, _ := spec["config"].(map[string]any)
	cfg = maps.Clone(cfg)
	if cfg == nil {
		cfg = map[string]any{}
	}
	if cfg[key] = v; v == nil {
		delete(cfg, key)
	}
	spec["config"] = cfg
	c := *r
	c.Spec = mustJSON(spec)
	return &c
}

// insightEnv authorizes act on an environment with the feature on.
func (s *Server) insightEnv(ctx context.Context, act authz.Action, envID string) (*auth.Principal, *domain.Environment, *domain.Project, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := s.insightOff(e.ProjectID); err != nil {
		return nil, nil, nil, err
	}
	return p, e, pr, nil
}

// findSuggestion reads one suggestion of the kept result.
func (s *Server) findSuggestion(ctx context.Context, id string, act authz.Action) (*auth.Principal, *domain.Environment, *insight.Result, int, error) {
	env, _, _, ok := insight.SplitID(id)
	if !ok {
		return nil, nil, nil, 0, problem(http.StatusNotFound, "not_found", "No such suggestion",
			"A suggestion id is environment~resource~dimension, as GET /v1/environments/{id}/suggestions lists it.")
	}
	p, e, _, err := s.insightEnv(ctx, act, env)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	res, err := s.loadInsight(ctx, e.ID)
	if err == nil {
		for i := range res.Suggestions {
			if res.Suggestions[i].ID == id {
				return p, e, res, i, nil
			}
		}
	}
	return nil, nil, nil, 0, problem(http.StatusNotFound, "not_found", "That suggestion is gone",
		"It was computed again with newer metrics and no longer applies. Refresh the list to see the current ones.")
}

func (s *Server) registerInsightOps() {
	tags := []string{"Right-sizing and capacity"}

	type envIn struct {
		ID      string `path:"id"`
		Refresh bool   `query:"refresh" doc:"Compute again now instead of using suggestions younger than insight.cache.max_age."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-suggestions", Method: http.MethodGet, Path: "/v1/environments/{id}/suggestions", Tags: tags,
		Summary: "Right-sizing suggestions",
		Description: "Per service: lower or raise memory and CPU limits, fewer replicas, sleep when idle, from the last insight.window of metrics (four queries for the whole environment). " +
			"A service without enough data is in notes. An out-of-memory kill always suggests a raise, even after Dismiss for good. Raises that would exceed a quota name it. Nothing is ever applied by itself: stage one with POST /v1/suggestions/{id}/stage."},
		func(ctx context.Context, in *envIn) (*struct{ Body *SuggestionList }, error) {
			_, e, pr, err := s.insightEnv(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.suggestionsFor(ctx, e, pr, in.Refresh)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *SuggestionList }{out}, nil
		})

	type stageSuggestionIn struct {
		ID   string `path:"id" doc:"The suggestion id (environment~resource~dimension)."`
		Body *struct {
			Value *float64 `json:"value,omitempty" doc:"Stage this value instead of the suggested one (bytes, vCPU or replicas)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "stage-suggestion", Method: http.MethodPost, Path: "/v1/suggestions/{id}/stage", Tags: tags,
		Summary: "Stage a suggestion in your draft",
		Description: "The same edit as POST /v1/environments/{id}/changeset/changes with op update and the config key: it lands in your draft for review and deploy (or applies at once where instant apply is on for config edits, D74). " +
			"Recomputing later never touches what was staged."},
		func(ctx context.Context, in *stageSuggestionIn) (*struct{ Body StagedSuggestion }, error) {
			p, e, res, i, err := s.findSuggestion(ctx, in.ID, authz.Stage)
			if err != nil {
				return nil, s.fail(err)
			}
			sg := res.Suggestions[i]
			v := sg.Suggested
			if in.Body != nil && in.Body.Value != nil {
				v = *in.Body.Value
				if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, s.fail(problem(http.StatusBadRequest, "bad_value", "That value cannot be staged", "Give a number of bytes, vCPU or replicas, 0 or more."))
				}
			}
			var cfgVal any = v
			switch sg.Config {
			case "sleepWhenIdle":
				cfgVal = true
			case "replicas":
				cfgVal = math.Max(1, math.Round(v))
			}
			ch := &changeIn{ID: e.ID}
			ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", sg.ResourceID, &ResourcePatch{Config: map[string]any{sg.Config: cfgVal}}
			cs, err := s.stage(ctx, p, e, ch)
			if err != nil {
				return nil, s.fail(err)
			}
			st := &insight.Staged{Value: v, At: time.Now().UnixMilli(), By: p.User.ID}
			if cs != nil {
				st.ChangesetID = cs.ID
			}
			if res.Staged == nil {
				res.Staged = map[string]*insight.Staged{}
			}
			res.Staged[sg.ID], res.Suggestions[i].Staged = st, st
			if err := s.st.PutRecord(ctx, &store.Record{Kind: kindInsightResult, ID: e.ID, Scope: "project", ScopeID: e.ProjectID, Data: mustJSON(res)}); err != nil {
				s.log.Warn("insight: staged, but the mark was not kept", "suggestion", sg.ID, "err", err)
			}
			return &struct{ Body StagedSuggestion }{StagedSuggestion{Changeset: cs, Suggestion: res.Suggestions[i]}}, nil
		})

	type dismissSuggestionIn struct {
		ID   string `path:"id"`
		Body *struct {
			ForGood bool `json:"forGood,omitempty" doc:"Hide it until an out-of-memory kill (that one always shows)."`
			Days    int  `json:"days,omitempty" minimum:"0" maximum:"365" doc:"Hide it for this many days (0: insight.dismiss.days)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "dismiss-suggestion", Method: http.MethodPost, Path: "/v1/suggestions/{id}/dismiss", Tags: tags,
		Summary: "Dismiss a suggestion", Description: "For insight.dismiss.days (or days), or for good. An out-of-memory kill after the dismissal shows its raise anyway. Undo with DELETE."},
		func(ctx context.Context, in *dismissSuggestionIn) (*struct{ Body insight.Dismissal }, error) {
			p, e, _, _, err := s.findSuggestion(ctx, in.ID, authz.Stage)
			if err != nil {
				return nil, s.fail(err)
			}
			now := time.Now()
			d := insight.Dismissal{At: now.UnixMilli(), By: p.User.ID}
			if in.Body == nil || !in.Body.ForGood {
				days := insight.SetDismissDays.Get(s.cfg, flagsChain(e.ProjectID))
				if in.Body != nil && in.Body.Days > 0 {
					days = in.Body.Days
				}
				d.Until = now.Add(time.Duration(days) * 24 * time.Hour).UnixMilli()
			}
			if err := s.st.PutRecord(store.WithActor(ctx, p.User.ID), &store.Record{Kind: kindInsightDismissal, ID: in.ID, Scope: "environment", ScopeID: e.ID, Data: mustJSON(d)}); err != nil {
				return nil, s.fail(err)
			}
			s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(e.ID), Kind: "insight.updated", SubjectID: e.ID, Time: now})
			return &struct{ Body insight.Dismissal }{d}, nil
		})

	type undoIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "undismiss-suggestion", Method: http.MethodDelete, Path: "/v1/suggestions/{id}/dismiss", Tags: tags,
		Summary: "Show a dismissed suggestion again", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *undoIn) (*struct{}, error) {
			env, _, _, ok := insight.SplitID(in.ID)
			if !ok {
				return nil, s.fail(problem(http.StatusNotFound, "not_found", "No such suggestion", "A suggestion id is environment~resource~dimension."))
			}
			p, e, _, err := s.insightEnv(ctx, authz.Stage, env)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.st.DeleteRecord(store.WithActor(ctx, p.User.ID), kindInsightDismissal, in.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(e.ID), Kind: "insight.updated", SubjectID: e.ID, Time: time.Now()})
			return &struct{}{}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-capacity", Method: http.MethodGet, Path: "/v1/capacity", Tags: tags,
		Summary:     "Capacity per node (instance admins)",
		Description: "Each node's CPU, memory and disk: capacity, the limits on it (memory: kill lines), memory reserved from reclaim, real use and what is promised. Percentages are of capacity and go over 100 when the node is overcommitted."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body CapacityView }, error) {
			if err := s.insightAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.capacity(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CapacityView }{*v}, nil
		})

	type capacityFitIn struct {
		Body struct {
			ResourceID string         `json:"resourceId,omitempty" doc:"An existing service: its limits (kill line) times its replicas."`
			Template   string         `json:"template,omitempty" doc:"A bundled template id: each of its services at quota.unset.memory and quota.unset.cpu (templates set no limits)."`
			Specs      []insight.Spec `json:"specs,omitempty" maxItems:"100" doc:"Or the sizes themselves."`
			NodeID     string         `json:"nodeId,omitempty" doc:"Only this node."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "capacity-fit", Method: http.MethodPost, Path: "/v1/capacity/fit", Tags: tags,
		Summary:     "Will it fit (instance admins)",
		Description: "Whether a service, a template or given sizes fit on each node's free capacity. Memory and disk decide (a workload may grow to its kill line, so that is what counts); CPU only warns, because it is shared and throttled, not killed."},
		func(ctx context.Context, in *capacityFitIn) (*struct{ Body FitView }, error) {
			if err := s.insightAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			specs, err := s.fitSpecs(ctx, in.Body.ResourceID, in.Body.Template, in.Body.Specs)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.capacity(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FitView{Specs: specs, Nodes: []insight.Fit{}}
			for _, n := range v.Nodes {
				if in.Body.NodeID == "" || in.Body.NodeID == n.ID {
					f := insight.FitOn(n, specs)
					if n.Remote && !FlagPlacement.On(s.cfg, config.Instance) {
						f.Fits, f.Blocking = false, append(f.Blocking, "Services on several nodes are switched off, so nodes only take sandboxes, coding tasks and dev boxes. Turn it on: kild flags on flags.placement")
					}
					out.Nodes = append(out.Nodes, f)
				}
			}
			if in.Body.NodeID != "" && len(out.Nodes) == 0 {
				return nil, s.fail(problem(http.StatusNotFound, "not_found", "No such node", "Pick a node id from GET /v1/capacity."))
			}
			return &struct{ Body FitView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "capacity-forecast", Method: http.MethodGet, Path: "/v1/capacity/forecast", Tags: tags,
		Summary: "Disk forecast (instance admins)",
		Description: "A least-squares line over the server's data disk use for insight.forecast.window, fitted after the last cleanup; the days until full when it grows. " +
			"Volumes, the registry, build caches and telemetry live on that one disk, so they get one date and a share each."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body ForecastView }, error) {
			if err := s.insightAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.forecast(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ForecastView }{*v}, nil
		})
}

func (s *Server) insightAdmin(ctx context.Context) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	if !p.IsAdmin() {
		return problem(http.StatusForbidden, "admin_only", "Only instance admins can see capacity",
			"Capacity shows every project's use of the nodes. Ask an owner or admin to open it, or to make you an admin in Settings › Users.")
	}
	if err := tokenMay(p, authz.Read); err != nil {
		return err
	}
	return s.insightOff("")
}

// ---- capacity ----

// CapacityView is every node.
type CapacityView struct {
	Nodes []insight.Node `json:"nodes"`
	At    int64          `json:"at"`
	Notes []string       `json:"notes,omitempty"`
}

// FitView answers will-it-fit.
type FitView struct {
	Specs []insight.Spec `json:"specs" doc:"What was counted."`
	Nodes []insight.Fit  `json:"nodes"`
}

// ForecastView is the disk forecast.
type ForecastView struct {
	Forecast insight.Forecast `json:"forecast"`
	Shares   []insight.Share  `json:"shares"`
	Node     string           `json:"node"`
}

const localNode = "local"

// capacity builds the nodes: every backend on the server's own machine is one
// node, each joined machine another with the size it last reported; workloads
// come from four queries over insight.capacity.recent.
func (s *Server) capacity(ctx context.Context) (*CapacityView, error) {
	out := &CapacityView{Nodes: []insight.Node{}, At: time.Now().UnixMilli()}
	var bs []string           // the backends on this machine
	away := map[string]bool{} // clusters of their own: they place services themselves, on machines Kild does not count
	if s.host != nil {
		for _, sn := range s.host.List() {
			if strings.HasPrefix(sn.Component, deploy.KindContainer+"/") {
				if info, err := s.host.Describe(ctx, sn.Component); err == nil && (backendInstance{info: info}).ownCluster() {
					away[sn.ID] = true
					continue
				}
			}
			if strings.HasPrefix(sn.Component, deploy.KindContainer+"/") && (sn.State == component.StateHealthy || sn.State == component.StateServing) {
				bs = append(bs, sn.ID)
			}
		}
	}
	if ac, ok := s.agent.(agentComponents); ok {
		list, _ := ac.Components(ctx) // unreachable: its size is unknown below
		for _, ci := range list {
			if strings.HasPrefix(ci.Component, deploy.KindContainer+"/") {
				bs = append(bs, deploy.AgentID("", ci.Name))
			}
		}
	}
	comps := &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Fleet: s.fleet, Logins: s.regLogins()}
	timeout := setInsightTimeout.Get(s.cfg, config.Instance)
	var cores, mem float64
	for _, id := range bs { // they share the machine: the larger answer wins
		c, err := comps.Container(id)
		if err != nil {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, timeout)
		res, err := c.Fingerprint(fctx, connect.NewRequest(&containerv1.FingerprintRequest{}))
		cancel()
		if err == nil {
			cores, mem = math.Max(cores, float64(res.Msg.GetCpuCores())), math.Max(mem, float64(res.Msg.GetMemoryBytes()))
		}
	}
	ws, err := s.capacityWorkloads(ctx)
	if err != nil {
		out.Notes = append(out.Notes, "Current use is missing: "+err.Error())
	}
	byNode := map[string][]insight.Workload{}
	for _, w := range ws {
		if away[w.Backend] {
			continue
		}
		n, _, _ := deploy.ParseAgentID(w.Backend)
		byNode[n] = append(byNode[n], w) // "": also of a backend that stopped answering, which still runs here
	}
	joined, err := s.nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	if len(bs) > 0 || len(byNode[""]) > 0 {
		n := insight.BuildNode(localNode, "This server", false, cores, mem, byNode[""])
		if d := s.serverDisk(ctx); d != nil {
			n.Disk = d
		}
		out.Nodes = append(out.Nodes, n)
	} else if len(joined) == 0 {
		out.Notes = append(out.Notes, "No container backend is running. Start one in Settings › Components (c/docker, c/container…).")
	}
	for _, j := range joined {
		u := j.Usage
		if u == nil {
			u = &nodes.Usage{}
		}
		n := insight.BuildNode(j.ID, j.Name, true, u.CPUCores, float64(u.MemoryTotal), byNode[j.ID])
		if u.DiskTotal > 0 {
			n.Disk = insight.DiskDim(float64(u.DiskTotal), float64(u.DiskTotal-u.DiskFree), 0)
		}
		if !j.Usable {
			n.Notes = append(n.Notes, j.Detail)
		}
		out.Nodes = append(out.Nodes, n)
	}
	return out, nil
}

// capacityWorkloads reads every workload's latest memory, CPU and limits (four queries).
func (s *Server) capacityWorkloads(ctx context.Context) ([]insight.Workload, error) {
	m, ok := s.insightMetrics()
	if !ok {
		return nil, errNoStore
	}
	recent := setInsightRecent.Get(s.cfg, config.Instance)
	now := time.Now()
	read := func(name string) (map[string]*telemetryv1.Series, error) {
		res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: name, StartMs: now.Add(-recent).UnixMilli(), EndMs: now.UnixMilli(),
			StepMs: recent.Milliseconds(), OverTime: "last", WindowMs: recent.Milliseconds()})
		if err != nil {
			return nil, err
		}
		out := map[string]*telemetryv1.Series{}
		for _, sr := range res.GetSeries() {
			lb := sr.GetLabels()
			out[lb["backend"]+"|"+lb["service"]+"|"+lb["replica"]+"|"+lb["deployment"]] = sr
		}
		return out, nil
	}
	last := func(sr *telemetryv1.Series) float64 {
		if sr == nil || len(sr.GetPoints()) == 0 {
			return 0
		}
		return sr.GetPoints()[len(sr.GetPoints())-1].GetValue()
	}
	mem, err := read("memory")
	if err != nil {
		return nil, err
	}
	lim, err := read("memory_limit")
	if err != nil {
		return nil, err
	}
	cpu, err := read("cpu")
	if err != nil {
		return nil, err
	}
	clim, err := read("cpu_limit")
	if err != nil {
		return nil, err
	}
	previews, _ := s.st.ListRecords(ctx, store.RecordFilter{Kind: "preview"}, store.Page{Limit: 100_000})
	isPreview := map[string]bool{}
	for _, r := range previews.Items {
		isPreview[r.ID] = true
	}
	docs := map[string]*domain.Document{}
	var out []insight.Workload
	for k, sr := range mem {
		lb := sr.GetLabels()
		w := insight.Workload{Backend: lb["backend"], Service: lb["service"], Environment: lb["environment"], Memory: last(sr), MemoryLimit: last(lim[k]), CPU: last(cpu[k]), CPULimit: last(clim[k])}
		if env := w.Environment; env != "" && lb["kind"] != "sandbox" {
			doc, ok := docs[env]
			if !ok {
				doc, _, _ = s.index.state(ctx, env) // cached per environment
				docs[env] = doc
			}
			if doc != nil && doc.Resources[w.Service] != nil {
				w.Reserved = float64(deploy.ReservedMemory(s.cfg, lb["project"], env, doc.Resources[w.Service], isPreview[env]))
			}
		}
		out = append(out, w)
	}
	return out, nil
}

// serverDisk is the data directory's filesystem with the provisioned volume sizes.
func (s *Server) serverDisk(ctx context.Context) *insight.Dim {
	m, ok := s.insightMetrics()
	if !ok {
		return nil
	}
	now := time.Now()
	recent := setInsightRecent.Get(s.cfg, config.Instance)
	q := func(name, agg string) float64 {
		res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: name, StartMs: now.Add(-recent).UnixMilli(), EndMs: now.UnixMilli(),
			StepMs: recent.Milliseconds(), OverTime: "last", WindowMs: recent.Milliseconds(), Aggregate: agg})
		if err != nil {
			return 0
		}
		var v float64
		for _, sr := range res.GetSeries() {
			if pts := sr.GetPoints(); len(pts) > 0 {
				v += pts[len(pts)-1].GetValue()
			}
		}
		return v
	}
	size, used := q("host_disk_size", "max"), q("host_disk_used", "max")
	if size <= 0 {
		return nil
	}
	return insight.DiskDim(size, used, q("volume_size", "sum"))
}

// fitSpecs resolves what will-it-fit counts.
func (s *Server) fitSpecs(ctx context.Context, resourceID, template string, specs []insight.Spec) ([]insight.Spec, error) {
	unsetMem, _ := s.cfg.Resolve("quota.unset.memory", config.Instance).Value.(float64)
	unsetCPU, _ := s.cfg.Resolve("quota.unset.cpu", config.Instance).Value.(float64)
	switch {
	case resourceID != "":
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		e, _, _, r, err := s.resource(ctx, p, authz.Read, resourceID)
		if err != nil {
			return nil, err
		}
		var spec struct {
			Config struct {
				CPULimit float64 `json:"cpuLimit"`
			} `json:"config"`
		}
		_ = json.Unmarshal(r.Spec, &spec)
		mem := float64(deploy.KillLine(s.cfg, e.ProjectID, e.ID, r))
		if mem == 0 {
			mem = unsetMem
		}
		cpu := spec.Config.CPULimit
		if cpu == 0 {
			cpu = unsetCPU
		}
		return []insight.Spec{{Name: r.Name, Memory: mem, CPU: cpu, Replicas: s.deploy.ReplicasOf(e.ProjectID, e.ID, r)}}, nil
	case template != "":
		cat, err := bundledCatalog()
		if err != nil {
			return nil, err
		}
		t := cat.Get(template)
		if t == nil {
			return nil, problem(http.StatusNotFound, "not_found", "No such template", "Pick a template id from GET /v1/templates.")
		}
		var out []insight.Spec
		for _, sv := range t.Services {
			switch sv.Kind {
			case domain.KindService, domain.KindDatabase, domain.KindCron, "":
				out = append(out, insight.Spec{Name: sv.Name, Memory: unsetMem, CPU: unsetCPU, Replicas: 1})
			}
		}
		return out, nil
	case len(specs) > 0:
		for _, sp := range specs {
			if sp.Memory < 0 || sp.CPU < 0 || sp.Disk < 0 {
				return nil, problem(http.StatusBadRequest, "bad_spec", "Sizes cannot be negative", "Give memory and disk in bytes and CPU in vCPU, 0 or more.")
			}
		}
		return specs, nil
	}
	return nil, problem(http.StatusBadRequest, "bad_spec", "Nothing to fit", "Give resourceId, template or specs.")
}

// ---- forecast ----

func (s *Server) forecast(ctx context.Context) (*ForecastView, error) {
	m, ok := s.insightMetrics()
	if !ok {
		return nil, problem(http.StatusServiceUnavailable, "no_telemetry", "No metrics store is running",
			"The forecast reads the disk use Kild records every telemetry.metrics.platform_interval. Start a telemetry store in Settings › Components.")
	}
	now := time.Now()
	window := insight.SetForecastWindow.Get(s.cfg, config.Instance)
	step := insight.StepFor(s.cfg, window, insight.SetForecastStep.Get(s.cfg, config.Instance))
	res, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: "host_disk_used", StartMs: now.Add(-window).UnixMilli(), EndMs: now.UnixMilli(),
		StepMs: step.Milliseconds(), OverTime: "max", WindowMs: step.Milliseconds(), Aggregate: "max"})
	if err != nil {
		return nil, fmt.Errorf("the metrics store did not answer: %w", err)
	}
	var pts []insight.Point
	for _, sr := range res.GetSeries() {
		for _, p := range sr.GetPoints() {
			pts = append(pts, insight.Point{T: p.GetTimeMs(), V: p.GetValue()})
		}
	}
	slices.SortFunc(pts, func(a, b insight.Point) int { return int(a.T - b.T) })
	disk := s.serverDisk(ctx)
	size := 0.0
	if disk != nil {
		size = disk.Capacity
	}
	fp := insight.ForecastParams{Now: now, MinDays: float64(insight.SetForecastMinDays.Get(s.cfg, config.Instance)),
		Drop: float64(insight.SetForecastDrop.Get(s.cfg, config.Instance)) / 100, Flat: float64(insight.SetForecastFlat.Get(s.cfg, config.Instance))}
	f := insight.ForecastDisk(pts, size, fp)
	if size <= 0 {
		f.Text = "The disk size is unknown: host metrics come from Linux /proc and statfs of the data directory, so this server reports none."
	}
	recent := setInsightRecent.Get(s.cfg, config.Instance)
	sum := func(name string) (float64, error) {
		r, err := m.QueryMetrics(ctx, &telemetryv1.QueryMetricsRequest{Query: name, StartMs: now.Add(-recent).UnixMilli(), EndMs: now.UnixMilli(),
			StepMs: recent.Milliseconds(), OverTime: "last", WindowMs: recent.Milliseconds(), Aggregate: "sum"})
		if err != nil {
			return 0, err
		}
		var v float64
		for _, sr := range r.GetSeries() {
			if pts := sr.GetPoints(); len(pts) > 0 {
				v += pts[len(pts)-1].GetValue()
			}
		}
		return v, nil
	}
	var cats []insight.Share
	if v, err := sum("volume_used"); err == nil {
		cats = append(cats, insight.Share{Category: "volumes", Bytes: v, Measured: true})
	} else {
		cats = append(cats, insight.Share{Category: "volumes", Note: err.Error()})
	}
	if v, err := sum("build_cache_bytes"); err == nil {
		cats = append(cats, insight.Share{Category: "build_cache", Bytes: v, Measured: true})
	} else {
		cats = append(cats, insight.Share{Category: "build_cache", Note: err.Error()})
	}
	regDir, _ := s.cfg.Resolve("registry.dir", config.Instance).Value.(string)
	if regDir == "" && s.dataDir != "" {
		regDir = filepath.Join(s.dataDir, "registry")
	}
	cats = append(cats, s.dirShare("registry", regDir))
	// shortcut: telemetry is measured in the component state folders under the data directory; a store with its own dataDir setting reads as other. Read the instance's dataDir when that matters.
	var tdirs []string
	if s.host != nil && s.dataDir != "" {
		for _, sn := range s.host.List() {
			if sn.Kind == "telemetry" {
				tdirs = append(tdirs, filepath.Join(s.dataDir, "components", sn.ID))
			}
		}
	}
	tel := insight.Share{Category: "telemetry", Measured: true}
	for _, d := range tdirs {
		sh := s.dirShare("telemetry", d)
		tel.Bytes += sh.Bytes
		if !sh.Measured {
			tel.Measured, tel.Note = false, sh.Note
		}
	}
	if len(tdirs) == 0 {
		tel = insight.Share{Category: "telemetry", Note: "No telemetry store keeps data on this server."}
	}
	cats = append(cats, tel)
	return &ForecastView{Forecast: f, Shares: insight.Shares(f.Used, cats), Node: localNode}, nil
}

// dirShare is a folder's size, walked in the background at most every insight.disk.measure_interval.
func (s *Server) dirShare(cat, dir string) insight.Share {
	sh := insight.Share{Category: cat}
	if dir == "" {
		sh.Note = "Its folder is not known to this server."
		return sh
	}
	st := s.insight()
	every := insight.SetMeasureEvery.Get(s.cfg, config.Instance)
	st.mu.Lock()
	d := st.dirs[dir]
	if !d.walking && time.Since(d.at) > every {
		d.walking = true
		st.dirs[dir] = d
		go func() {
			n, err := walkSize(dir)
			st.mu.Lock()
			defer st.mu.Unlock()
			nd := dirSize{bytes: float64(n), at: time.Now()}
			if err != nil {
				nd.err = err.Error()
			}
			st.dirs[dir] = nd
		}()
	}
	st.mu.Unlock()
	switch {
	case d.at.IsZero():
		sh.Note = "Measuring its folder; open this again in a moment."
	case d.err != "":
		sh.Note = "Its folder could not be measured: " + d.err
	default:
		sh.Bytes, sh.Measured = d.bytes, true
	}
	return sh
}

func walkSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil // a missing or unreadable entry is skipped, the rest still counts
		}
		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}
