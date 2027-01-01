package api

// Telemetry queries (D155, D392): kQL, the language of core/telemetry/ql,
// over the active telemetry store. The explorer, dashboard
// panels of signal "query", query monitors and the assistant all run here.

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/telemetry/ql"
	"github.com/lu2000luk/kild/core/telemetry/query"
	"github.com/lu2000luk/kild/core/workflows"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

var (
	setQueryRows = config.NewInt("telemetry.query.max_rows", 500,
		config.Desc("Rows per query", "Most events a query without a rollup lists."), config.Range(1, 10_000), config.IsAdvanced())
	setQuerySources = config.NewInt("telemetry.query.max_sources", 8,
		config.Desc("Sources per query", "Most sources one query may read, over all of its graphs; each is a store query, and so is each time | compare names."), config.Range(1, 64), config.IsAdvanced())
	setQueryGraphs = config.NewInt("telemetry.query.max_graphs", 6,
		config.Desc("Graphs per query", "Most graphs one query may draw (metric cpu ; metric memory draws two). They share the other limits of a query: sources, rows, series and time."), config.Range(1, 64), config.IsAdvanced())
	setQueryParallel = config.NewInt("telemetry.query.parallel", 3,
		config.Desc("Reads at the same time", "How many store queries one query with several graphs runs at the same time; the rest wait their turn."), config.Range(1, 32), config.IsAdvanced())
	setQueryLength = config.NewInt("telemetry.query.max_length", 4000,
		config.Desc("Query length", "Longest query, in characters."), config.Range(100, 100_000), config.IsAdvanced())
	setQueryPoints = config.NewInt("telemetry.query.points", 300,
		config.Desc("Points per series", "About how many points a query aims for; the step is rounded to a whole 30s, 1, 2, 5, 10, 15, 30 min, hours or days."),
		config.Range(10, 5000), config.IsAdvanced())
	setQueryMinStep = config.NewDuration("telemetry.query.min_step", 30*time.Second,
		config.Desc("Shortest step", "Shortest time between points of a log or request query."), config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setQueryMetricsMinStep = config.NewDuration("telemetry.query.metrics_min_step", time.Minute,
		config.Desc("Shortest metric step", "Shortest time between points of a metric query (metrics are sampled about this often)."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setQueryTimeout = config.NewDuration("telemetry.query.timeout", 30*time.Second,
		config.Desc("Query timeout", "How long one query may run in the store before it is stopped."), config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced())
	setQueryPreaggAfter = config.NewDuration("telemetry.query.preaggregated_after", 72*time.Hour,
		config.Desc("Request metrics past", "Request queries (http rollups by service, status class or method) over ranges longer than this read the per-minute request metrics instead of raw access logs: faster, and they reach back as far as metrics are kept. Ranges past log retention always do. 0: only past log retention."),
		config.UnitOf("ms"), config.Range(0, 365*86_400_000), config.IsAdvanced())
)

// qlBackendOverride replaces the telemetry store queries run on (tests: queries_export_test.go).
var qlBackendOverride ql.Backend

// qlStore is the telemetry store as core/telemetry/ql's Backend.
type qlStore struct {
	c telemetryv1connect.TelemetryServiceClient
}

func msg[T any](r *connect.Response[T], err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return r.Msg, nil
}

func (b qlStore) LogStats(ctx context.Context, r *telemetryv1.LogStatsRequest) (*telemetryv1.LogStatsResponse, error) {
	return msg(b.c.LogStats(ctx, connect.NewRequest(r)))
}

func (b qlStore) QueryMetrics(ctx context.Context, r *telemetryv1.QueryMetricsRequest) (*telemetryv1.QueryMetricsResponse, error) {
	return msg(b.c.QueryMetrics(ctx, connect.NewRequest(r)))
}

func (b qlStore) SearchLogs(ctx context.Context, r *telemetryv1.SearchLogsRequest) (*telemetryv1.SearchLogsResponse, error) {
	return msg(b.c.SearchLogs(ctx, connect.NewRequest(r)))
}

func (b qlStore) SearchTraces(ctx context.Context, r *telemetryv1.SearchTracesRequest) (*telemetryv1.SearchTracesResponse, error) {
	return msg(b.c.SearchTraces(ctx, connect.NewRequest(r)))
}

func (b qlStore) GetTrace(ctx context.Context, r *telemetryv1.GetTraceRequest) (*telemetryv1.GetTraceResponse, error) {
	return msg(b.c.GetTrace(ctx, connect.NewRequest(r)))
}

// qlOptions are the limits and scope of queries over a project (and
// environment): service names resolve to ids among its services. c, when
// set, is asked for the store's retention.
func (s *Server) qlOptions(ctx context.Context, projectID, envID string, c telemetryv1connect.TelemetryServiceClient) (ql.Options, error) {
	o := ql.Options{
		Scope:      []query.Term{{Key: telemetry.KeyProject, Op: "=", Value: projectID}},
		MaxSeries:  setQuerySeries.Get(s.cfg, config.Instance),
		MaxRows:    setQueryRows.Get(s.cfg, config.Instance),
		MaxSources: setQuerySources.Get(s.cfg, config.Instance),
		MaxLength:  setQueryLength.Get(s.cfg, config.Instance),
		MaxGraphs:  setQueryGraphs.Get(s.cfg, config.Instance),
		Parallel:   setQueryParallel.Get(s.cfg, config.Instance),
		Points:     setQueryPoints.Get(s.cfg, config.Instance),
		MinStep:    setQueryMinStep.Get(s.cfg, config.Instance), MetricsMinStep: setQueryMetricsMinStep.Get(s.cfg, config.Instance),
		Preaggregated: telemetry.RequestMetricsOn(s.cfg),
		PreaggAfter:   setQueryPreaggAfter.Get(s.cfg, config.Instance),
		CountEvery:    workflows.SetCountEvery.Get(s.cfg, config.Instance),
	}
	if p, err := me(ctx); err == nil && authz.Admin(p, authz.Read) {
		o.Admin = true // host_* and other instance metrics (D169): only admins see the machine
	}
	if envID != "" {
		o.Scope = append(o.Scope, query.Term{Key: telemetry.KeyEnvironment, Op: "=", Value: envID})
	}
	envs := []string{envID}
	if envID == "" {
		list, err := s.st.ListEnvironments(ctx, projectID)
		if err != nil {
			return o, err
		}
		envs = envs[:0]
		for _, e := range list {
			envs = append(envs, e.ID)
		}
	}
	names := map[string]string{} // id → name
	for _, e := range envs {
		doc, _, err := s.index.state(ctx, e)
		if err != nil {
			return o, err
		}
		for id, r := range doc.Resources {
			names[id] = r.Name
		}
	}
	o.Resolve = func(v string, fold bool) (ids, all []string) {
		seen := map[string]bool{}
		for id, n := range names {
			if query.Glob(v, n, fold) || query.Glob(v, id, fold) {
				ids = append(ids, id)
			}
			if !seen[n] {
				seen[n] = true
				all = append(all, n)
			}
		}
		sort.Strings(ids)
		sort.Strings(all)
		return ids, all
	}
	if c != nil {
		if caps, err := c.GetCapabilities(ctx, connect.NewRequest(&telemetryv1.GetCapabilitiesRequest{})); err == nil {
			o.LogsRetention = time.Duration(caps.Msg.GetCapabilities().GetLogsRetentionMs()) * time.Millisecond
			o.MetricsRetention = time.Duration(caps.Msg.GetCapabilities().GetMetricsRetentionMs()) * time.Millisecond
		}
	}
	return o, nil
}

// queryProblem is a query that cannot run, with its diagnostics.
func queryProblem(e *ql.Error) error {
	p := problem(422, "invalid_query", "Query not valid", e.Error())
	p.Diagnostics = e.Diags
	return p
}

// QueryInput is one run of a query.
type QueryInput struct {
	Query       string `json:"query" minLength:"1" doc:"A kQL query: source{filter} rollup fn(field) by label over window | stage. Several graphs in one query: A ; B. Reference: GET /v1/telemetry/query/schema, or the kQL page of the docs."`
	Environment string `json:"environment,omitempty" doc:"Only this environment. Default: every environment of the project."`
	Start       int64  `json:"start,omitempty" doc:"Milliseconds since the epoch. Default: an hour before end."`
	End         int64  `json:"end,omitempty" doc:"Milliseconds since the epoch. Default: now."`
	Step        int64  `json:"step,omitempty" minimum:"0" doc:"Milliseconds between points. Default: chosen from the range (about telemetry.query.points points, rounded)."`
	Whole       bool   `json:"whole,omitempty" doc:"One point for the whole range: for numbers and histograms of the range."`
	Source      string `json:"source,omitempty" enum:"auto,raw,preaggregated," doc:"Where http rollups read from: auto (default) picks request metrics for ranges past log retention or longer than telemetry.query.preaggregated_after; raw always reads access logs."`
	Rows        int    `json:"rows,omitempty" minimum:"0" maximum:"10000" doc:"Events to list for a query without a rollup. Default and most: telemetry.query.max_rows."`
}

// runQuery runs a query over a project (and a service, for monitors).
func (s *Server) runQuery(ctx context.Context, projectID, serviceID string, in QueryInput) (*ql.Result, error) {
	c, ok := s.telemetryClient()
	if !ok && qlBackendOverride == nil {
		return nil, s.storeErr(errNoStore)
	}
	var b ql.Backend = qlStore{c}
	if qlBackendOverride != nil {
		b = qlBackendOverride
	}
	o, err := s.qlOptions(ctx, projectID, in.Environment, c)
	if err != nil {
		return nil, s.fail(err)
	}
	if serviceID != "" {
		o.Scope = append(o.Scope, query.Term{Key: telemetry.KeyService, Op: "=", Value: serviceID})
	}
	ctx, cancel := context.WithTimeout(ctx, setQueryTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	r := ql.Request{Query: in.Query, Whole: in.Whole, Source: in.Source, Rows: in.Rows, Step: time.Duration(in.Step) * time.Millisecond}
	if in.Start > 0 {
		r.Start = time.UnixMilli(in.Start)
	}
	if in.End > 0 {
		r.End = time.UnixMilli(in.End)
	}
	res, err := ql.Run(ctx, b, o, r)
	var qe *ql.Error
	switch {
	case errors.As(err, &qe):
		return nil, queryProblem(qe)
	case err != nil:
		return nil, s.storeErr(err)
	}
	return res, nil
}

func (s *Server) registerQuery() {
	tags := []string{"Observability"}
	type queryIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body QueryInput
	}
	type queryOut struct {
		Body *ql.Result
	}
	huma.Register(s.api, huma.Operation{OperationID: "query-telemetry", Method: http.MethodPost, Path: "/v1/projects/{id}/telemetry/query", Tags: tags,
		Summary: "Run a telemetry query",
		Description: "Runs a query in kQL, Kild's query language (a superset of RailQL: Railway queries over http, logs, build_logs, spans, traces and metrics paste in and work) over the project's telemetry. " +
			"Examples: `http rollup count by http_status_class | rate`, `http{service=api} rollup histogram(total_duration) | p95`, `((http{http_status>=500} rollup count) / (http rollup count)) | to %`, `logs{level=error} rollup count by service`, `metric memory | sum by service`. " +
			"Durable workflows have names that are a whole query alone: `running_workflows`, `failed_workflows by workflow`, `step_duration by step`; `workflow_runs` and `workflow_steps` list single runs and steps. " +
			"One query can hold several graphs: `metric cpu ; metric memory` puts them under each other on one time axis (different units need this), `metric memory & metric memory_limit` puts both lines in one graph, " +
			"`as \"Memory\"` names one, and `| compare 1d, 7d` adds the same line from a day and a week earlier. Such a query answers with graphs, one entry each with its own result or its errors; the fields beside it repeat the first graph. They share the limits of one query. " +
			"The result is series, a histogram (buckets, a heatmap and a summary row), or rows, with the plan (the store queries it ran, LogsQL or MetricsQL, step, series, time). " +
			"A query that cannot run answers 422 with diagnostics: what is wrong, why, how to fix it, and corrected queries. For live charts run it again about once per step."},
		func(ctx context.Context, in *queryIn) (*queryOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, in.Body.Environment); err != nil {
				return nil, s.fail(err)
			}
			res, err := s.runQuery(ctx, in.ID, "", in.Body)
			if err != nil {
				return nil, err
			}
			return &queryOut{Body: res}, nil
		})

	type validateIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			Query       string `json:"query" doc:"The query to check."`
			Environment string `json:"environment,omitempty"`
		}
	}
	type validateOut struct {
		Body struct {
			OK          bool            `json:"ok" doc:"No errors: the query can run."`
			Diagnostics []ql.Diagnostic `json:"diagnostics" doc:"Errors, then warnings, each with what, why, how to fix and corrected queries."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "validate-telemetry-query", Method: http.MethodPost, Path: "/v1/projects/{id}/telemetry/query/validate", Tags: tags,
		Summary: "Check a telemetry query", Description: "Checks a query without running it (service names are resolved in the project): the errors and warnings the editor underlines, each with one-click corrected queries."},
		func(ctx context.Context, in *validateIn) (*validateOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, in.Body.Environment); err != nil {
				return nil, s.fail(err)
			}
			o, err := s.qlOptions(ctx, in.ID, in.Body.Environment, nil)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &validateOut{}
			out.Body.Diagnostics = ql.Validate(in.Body.Query, o)
			if out.Body.Diagnostics == nil {
				out.Body.Diagnostics = []ql.Diagnostic{}
			}
			out.Body.OK = true
			for _, d := range out.Body.Diagnostics {
				out.Body.OK = out.Body.OK && d.Severity != "error"
			}
			return out, nil
		})

	type schemaOut struct {
		Body ql.SchemaView
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-telemetry-query-schema", Method: http.MethodGet, Path: "/v1/telemetry/query/schema", Tags: tags,
		Summary: "Describe kQL, the query language", Description: "Sources with their fields, built-in metrics, rollups, stages, how several graphs combine, units, every error and warning code, and example queries: what autocomplete and the help panel show."},
		func(ctx context.Context, _ *struct{}) (*schemaOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &schemaOut{Body: ql.Schema()}, nil
		})
}
