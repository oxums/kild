package api

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/telemetry/ql"
	"github.com/lu2000luk/kild/core/telemetry/query"
	"github.com/lu2000luk/kild/core/workflows"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

// What workflows leave in the telemetry: the spans of a run's trace (D490), and the records and metrics that
// queries count (D491, core/telemetry/ql/ready.go). What a step returned or got is in none of them.

func workflowLabels(p workflows.Place, stream string) map[string]string {
	return map[string]string{telemetry.KeyProject: p.Project, telemetry.KeyEnvironment: p.Env, telemetry.KeyService: p.Service, telemetry.KeyDeployment: p.Deployment, telemetry.KeyStream: stream}
}

// workflowSpan makes a request to an app a span under the step that it tried.
func (s *Server) workflowSpan(c workflows.Called) {
	sp := &telemetryv1.Span{TraceId: c.TraceID, SpanId: c.SpanID, ParentSpanId: c.ParentID, Name: c.Workflow, Service: c.Service, Kind: "client",
		StartMs: c.Start.UnixMilli(), StartUs: c.Start.UnixMicro(), DurationUs: c.End.Sub(c.Start).Microseconds(),
		Attributes: map[string]string{"kild.workflow.name": c.Workflow, "kild.workflow.run.id": c.Run, "kild.workflow.attempt": strconv.Itoa(c.Attempt)},
		Labels:     workflowLabels(c.Place, "otlp")}
	sp.Labels[query.LabelWorkflow] = c.Workflow
	mask := s.redactorOf(c.Env)
	if c.Step != "" {
		step, _ := mask.redact(c.Step)
		sp.Name = "try " + strconv.Itoa(c.Attempt)
		sp.Attributes["kild.workflow.step"] = step
	}
	if c.Err != nil {
		sp.Error = true
		sp.StatusMessage, _ = mask.redact(c.Err.Error())
	}
	s.functionSpans(sp)
}

// workflowMarks writes what happened to runs and steps.
func (s *Server) workflowMarks(l []*workflows.Milestone) {
	if s.obs == nil || s.obs.pipe == nil || len(l) == 0 {
		return
	}
	mask := s.redactorOf(l[0].Env) // all of them are from one environment
	var logs []*telemetryv1.LogRecord
	var pending, spans []*telemetryv1.Span
	for _, m := range l {
		if m.Step != "" {
			m.Step, _ = mask.redact(m.Step)
		}
		m.Cause, _ = mask.redact(m.Cause)
		m.Detail.Event, _ = mask.redact(m.Detail.Event)
		fail := ""
		if m.Error != nil {
			fail, _ = mask.redact(m.Error.Error())
		}
		if m.Counts && m.What != workflows.RunResumed {
			logs = append(logs, workflowRecord(m, fail))
		}
		switch {
		case m.TraceID == "":
		case m.What == workflows.RunStarted || m.What == workflows.RunResumed:
			pending = append(pending, markSpan(m, fail))
		default:
			spans = append(spans, markSpan(m, fail))
		}
	}
	s.nameServices(pending)
	s.obs.pipe.Own(logs, pending) // no exporter gets a span that is not over: others do not replace it
	s.functionSpans(spans...)
}

// workflowRecord is what queries read. Its text is for the list of rows.
func workflowRecord(m *workflows.Milestone, fail string) *telemetryv1.LogRecord {
	at := m.At
	a := map[string]string{ql.WorkflowEvent: m.What, "workflow": m.Workflow, "run_id": m.Run, "trace_id": m.TraceID}
	set := func(k, v string) {
		if v != "" {
			a[k] = v
		}
	}
	ms := func(k string, d time.Duration) { a[k] = strconv.FormatInt(max(d.Milliseconds(), 0), 10) }
	set("cause", m.Cause)
	first, _, _ := strings.Cut(fail, "\n")
	set("error", first)
	name, level := m.Workflow, "info"
	if m.Step != "" {
		name += ": " + m.Step
		a["step"], a["kind"], a["attempts"] = m.Step, m.Kind, strconv.Itoa(m.Attempts)
		ms("waited_ms", m.From.Sub(m.Created))
	}
	text := name
	switch m.What {
	case workflows.RunStarted:
		text += " started"
	case workflows.RunBegan:
		text += " began"
		ms("waited_ms", m.From.Sub(m.Created))
	case workflows.StepRetried:
		level, text = "warn", text+" is tried again: "+first
	case workflows.RunEnded, workflows.StepEnded:
		a["status"] = m.Status
		text += " " + m.Status
		ms("duration_ms", m.At.Sub(m.From))
		if m.Step == "" {
			ms("duration_ms", m.At.Sub(m.Created))
			ms("slept_ms", m.Slept)
			a["steps"] = strconv.Itoa(m.Steps)
			if !m.From.IsZero() {
				ms("waited_ms", m.From.Sub(m.Created))
			}
		}
		if m.Status == workflows.StepFailed {
			level, text = "error", text+": "+first
		}
	}
	return &telemetryv1.LogRecord{TimeMs: at.UnixMilli(), Level: level, Body: text, TraceId: m.TraceID, Attributes: a, Labels: workflowLabels(m.Place, ql.WorkflowStream)}
}

// markSpan is the span of a run or a step.
func markSpan(m *workflows.Milestone, fail string) *telemetryv1.Span {
	from := m.From
	sp := &telemetryv1.Span{TraceId: m.TraceID, SpanId: m.SpanID, ParentSpanId: m.ParentID, Name: m.Workflow, Service: m.Service, Kind: "internal",
		Attributes: map[string]string{"kild.workflow.name": m.Workflow, "kild.workflow.run.id": m.Run}, Labels: workflowLabels(m.Place, "otlp")}
	sp.Labels[query.LabelWorkflow] = m.Workflow
	status := m.Status
	if m.Step == "" {
		from = m.Created
		sp.Labels[query.LabelRun], sp.Labels[query.LabelStatus] = m.Run, status
		sp.Attributes["kild.workflow.cause"] = m.Cause
		if m.What != workflows.RunEnded {
			sp.Labels[query.LabelPending] = "true"
		}
		if m.Parent != "" {
			sp.Attributes["kild.workflow.parent.run.id"], sp.Attributes["kild.workflow.parent.trace_id"] = m.Parent, workflows.TraceID(m.Parent)
		}
		if m.Origin != "" {
			sp.Attributes["kild.workflow.repeats.run.id"] = m.Origin
		}
	} else {
		stepAttributes(sp, m.Step, m.Kind, &m.Detail)
		if m.Attempts > 0 {
			sp.Attributes["kild.workflow.attempts"] = strconv.Itoa(m.Attempts)
		}
	}
	sp.Attributes["kild.workflow.status"] = status
	sp.StartMs, sp.StartUs, sp.DurationUs = from.UnixMilli(), from.UnixMicro(), max(m.At.Sub(from).Microseconds(), 0)
	if status == string(workflows.Failed) {
		sp.Error, sp.StatusMessage = true, fail
	}
	return sp
}

func stepAttributes(sp *telemetryv1.Span, step, kind string, d *workflows.Detail) {
	sp.Name = step
	sp.Attributes["kild.workflow.step"], sp.Attributes["kild.workflow.step.kind"] = step, kind
	if d == nil {
		return
	}
	if d.Event != "" {
		sp.Attributes["kild.workflow.event"] = d.Event
	}
	if d.Workflow != "" {
		sp.Attributes["kild.workflow.child.name"] = d.Workflow
	}
	if d.Run != "" {
		sp.Attributes["kild.workflow.child.run.id"], sp.Attributes["kild.workflow.child.trace_id"] = d.Run, workflows.TraceID(d.Run)
	}
}

// workflowCounts writes how much is in progress. What is none is not written: queries read that as none.
func (s *Server) workflowCounts(project, env string, at time.Time, l []workflows.Reading) {
	if s.obs == nil || s.obs.pipe == nil {
		return
	}
	mask := s.redactorOf(env)
	pts := make([]*telemetryv1.MetricPoint, 0, 2*len(l))
	for _, r := range l {
		lb := map[string]string{telemetry.KeyProject: project, telemetry.KeyEnvironment: env, telemetry.KeyService: r.Service, "what": r.What}
		level := ql.LevelService
		if r.Workflow != "" {
			lb["workflow"], level = r.Workflow, ql.LevelWorkflow
		}
		if r.Step != "" {
			lb["step"], _ = mask.redact(r.Step)
			level = ql.LevelStep
		}
		if r.Seconds > 0 {
			pts = append(pts, &telemetryv1.MetricPoint{Name: ql.WorkflowBusy, Labels: lb, TimeMs: at.UnixMilli(), Value: r.Seconds})
		}
		if r.Most > 0 {
			most := map[string]string{"level": level}
			for k, v := range lb {
				most[k] = v
			}
			pts = append(pts, &telemetryv1.MetricPoint{Name: ql.WorkflowActive, Labels: most, TimeMs: at.UnixMilli(), Value: float64(r.Most)})
		}
	}
	s.obs.pipe.Metrics(pts...)
}

// ---- reading ----

// appLogs is the telemetry store for everybody who reads logs: what Kild writes about workflows is in the same
// store, and no line of a log. Only whoever asks for that stream gets it.
type appLogs struct {
	telemetryv1connect.TelemetryServiceClient
}

func withoutWorkflows(q string) string {
	f, err := query.Parse(q)
	if err != nil || query.LabelValue(f.Terms, telemetry.KeyStream) != "" {
		return q // it does not read more than one, or nothing at all
	}
	return strings.TrimSpace(q + " " + telemetry.KeyStream + "!=" + ql.WorkflowStream)
}

func (c appLogs) SearchLogs(ctx context.Context, r *connect.Request[telemetryv1.SearchLogsRequest]) (*connect.Response[telemetryv1.SearchLogsResponse], error) {
	r.Msg.Query = withoutWorkflows(r.Msg.Query)
	return c.TelemetryServiceClient.SearchLogs(ctx, r)
}

func (c appLogs) CountLogs(ctx context.Context, r *connect.Request[telemetryv1.CountLogsRequest]) (*connect.Response[telemetryv1.CountLogsResponse], error) {
	r.Msg.Query = withoutWorkflows(r.Msg.Query)
	return c.TelemetryServiceClient.CountLogs(ctx, r)
}

func (c appLogs) LogStats(ctx context.Context, r *connect.Request[telemetryv1.LogStatsRequest]) (*connect.Response[telemetryv1.LogStatsResponse], error) {
	r.Msg.Query = withoutWorkflows(r.Msg.Query)
	return c.TelemetryServiceClient.LogStats(ctx, r)
}

// traceRun is the run that a trace shows, by the labels of its first span, or nil.
func traceRun(lb map[string]string) *TraceRunView {
	if lb[query.LabelRun] == "" {
		return nil
	}
	return &TraceRunView{ID: lb[query.LabelRun], Workflow: lb[query.LabelWorkflow], Status: lb[query.LabelStatus], Running: lb[query.LabelPending] != ""}
}

func (s *Server) workflowProgress(ctx context.Context, project, env string, runs ...string) map[string]*workflows.Progress {
	eng := s.workflows().eng
	if eng == nil {
		return nil
	}
	l, err := eng.Progress(ctx, project, env, runs...)
	if err != nil {
		s.log.Warn("a trace is shown without where its workflow run is now: the run could not be read", "project", project, "environment", env, "err", err)
	}
	return l
}

// runsNow completes the runs of a page that were not over when their span was sent: where they are now, and how
// they ended if the span with their end got lost. It asks each environment once.
func (s *Server) runsNow(ctx context.Context, project string, l []TraceView) {
	ask := map[string][]string{}
	for i := range l {
		if r := l[i].Run; r != nil && r.Running {
			ask[l[i].EnvironmentID] = append(ask[l[i].EnvironmentID], r.ID)
		}
	}
	now := time.Now()
	for env, ids := range ask {
		got := s.workflowProgress(ctx, project, env, ids...)
		for i := range l {
			if r := l[i].Run; r != nil && r.Running && l[i].EnvironmentID == env {
				p := got[r.ID]
				end := now
				if r.Running = p != nil && p.Ended.IsZero(); p == nil {
					r.Status = ""
					continue
				}
				if !r.Running {
					end = p.Ended
				}
				r.Status, l[i].Error = string(p.Status), p.Status == workflows.Failed
				l[i].DurationUs = max(end.Sub(p.Created).Microseconds(), 0)
			}
		}
	}
}

// wholeRun completes the trace of a run with what its spans do not say: the steps that are not over, and the span of
// the run itself when it is missing or its end is. No span of a workflow is left without a parent.
func (s *Server) wholeRun(ctx context.Context, project string, spans []*telemetryv1.Span) ([]*telemetryv1.Span, *TraceRunView) {
	var root, any *telemetryv1.Span
	for _, sp := range spans {
		if sp.Labels[query.LabelRun] != "" {
			root = sp
		}
		if any == nil && sp.Labels[query.LabelWorkflow] != "" && sp.Attributes["kild.workflow.run.id"] != "" {
			any = sp
		}
	}
	if any == nil {
		return spans, nil
	}
	id, missing := any.Attributes["kild.workflow.run.id"], root == nil
	if missing {
		from, to := query.StartUs(any), int64(0)
		for _, sp := range spans {
			from, to = min(from, query.StartUs(sp)), max(to, query.StartUs(sp)+sp.DurationUs)
		}
		root = &telemetryv1.Span{TraceId: any.TraceId, SpanId: workflows.RootSpan(id), Name: any.Labels[query.LabelWorkflow], Service: any.Service, Kind: "internal", StartUs: from, StartMs: from / 1000, DurationUs: to - from,
			Attributes: map[string]string{"kild.workflow.name": any.Labels[query.LabelWorkflow], "kild.workflow.run.id": id}, Labels: maps.Clone(any.Labels)}
		root.Labels[query.LabelRun] = id
		spans = append(spans, root)
	}
	if missing || query.Pending(root) {
		env := root.Labels[telemetry.KeyEnvironment]
		p := s.workflowProgress(ctx, project, env, id)[id]
		now := time.Now()
		delete(root.Labels, query.LabelPending)
		if p == nil {
			delete(root.Labels, query.LabelStatus)
			for _, sp := range spans { // as long as what is known of it
				root.DurationUs = max(root.DurationUs, query.StartUs(sp)+sp.DurationUs-query.StartUs(root))
			}
		} else {
			mask := s.redactorOf(env)
			end := p.Ended
			if end.IsZero() {
				end = now
				root.Labels[query.LabelPending] = "true"
			}
			root.StartUs, root.StartMs = p.Created.UnixMicro(), p.Created.UnixMilli()
			root.DurationUs = max(end.Sub(p.Created).Microseconds(), 0)
			root.Labels[query.LabelStatus], root.Attributes["kild.workflow.status"] = string(p.Status), string(p.Status)
			if root.Error = p.Status == workflows.Failed; root.Error && p.Error != nil {
				root.StatusMessage, _ = mask.redact(p.Error.Error())
			}
			for _, o := range p.Open {
				sp := &telemetryv1.Span{TraceId: root.TraceId, SpanId: o.SpanID, ParentSpanId: root.SpanId, Service: root.Service, Kind: "internal", StartUs: o.From.UnixMicro(), StartMs: o.From.UnixMilli(),
					DurationUs: max(now.Sub(o.From).Microseconds(), 0), Attributes: map[string]string{"kild.workflow.name": root.Name, "kild.workflow.run.id": id, "kild.workflow.status": "open"}, Labels: maps.Clone(root.Labels)}
				delete(sp.Labels, query.LabelRun)
				sp.Labels[query.LabelPending] = "true"
				step, _ := mask.redact(o.ID)
				stepAttributes(sp, step, o.Kind, nil)
				spans = append(spans, sp)
			}
		}
	}
	spans = query.Merge(spans)
	ids := make(map[string]bool, len(spans))
	for _, sp := range spans {
		ids[sp.SpanId] = true
	}
	for _, sp := range spans {
		if sp != root && sp.Labels[query.LabelWorkflow] != "" && !ids[sp.ParentSpanId] {
			sp.ParentSpanId = root.SpanId // its step is older than what is kept, or has no span (workflows.traces.max_steps)
		}
	}
	slices.SortStableFunc(spans, func(a, b *telemetryv1.Span) int { return cmp.Compare(query.StartUs(a), query.StartUs(b)) })
	return spans, traceRun(root.Labels)
}
