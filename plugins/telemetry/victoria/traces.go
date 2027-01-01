package victoria

// Traces (P2): spans go to VictoriaTraces as OTLP (it computes the duration
// field and its trace index at insert), and are read back with LogsQL, which
// VictoriaTraces serves on top of the same storage as VictoriaLogs
// (docs.victoriametrics.com/victoriatraces/keyconcepts/). Kild's labels ride
// as resource attributes "kild.<label>", so every filter is an exact field
// match on an indexed field.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/telemetry/otlpenc"
	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

const labelAttr = otlpenc.LabelAttr

var spanKinds, kindNumber, validID = otlpenc.SpanKinds, otlpenc.KindNumber, otlpenc.ValidID

// children are the running stores (traces only when on).
func (s *store) children() []*child {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*child
	for _, c := range []*child{s.logs, s.mets, s.traces} {
		if c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *store) tracesChild() (*child, error) {
	s.mu.Lock()
	t := s.traces
	s.mu.Unlock()
	if t == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("traces are off in this o/victoria instance: turn on \"Store traces\" (traces) in its settings"))
	}
	select {
	case <-s.tracesReady:
	default:
		why := t.status()
		if why == "" {
			why = "it is still starting"
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("VictoriaTraces is not serving yet: %s", why))
	}
	return t, nil
}

func (s *store) ingestSpans(ctx context.Context, spans []*telemetryv1.Span) (int, int, error) {
	td, accepted, rejected := otlpenc.Spans(spans)
	if accepted == 0 {
		return 0, rejected, nil
	}
	tc, err := s.tracesChild()
	if err != nil {
		return 0, rejected + accepted, nil // traces off or down: drop spans, never fail the logs and metrics of the same batch
	}
	body, err := proto.Marshal(td)
	if err != nil {
		return 0, 0, connect.NewError(connect.CodeInternal, err)
	}
	res, err := s.do(ctx, http.MethodPost, tc.addr, "/insert/opentelemetry/v1/traces", nil, bytes.NewReader(body), "application/x-protobuf")
	if err != nil {
		return 0, 0, err
	}
	_ = res.Body.Close() // empty answer
	s.dirtyTraces.Store(true)
	return accepted, rejected, nil
}

// spanFrom reads one stored span (VictoriaTraces stores empty values as "-").
func spanFrom(m map[string]string) *telemetryv1.Span {
	get := func(k string) string {
		if v := m[k]; v != "-" {
			return v
		}
		return ""
	}
	sp := &telemetryv1.Span{TraceId: get("trace_id"), SpanId: get("span_id"), ParentSpanId: get("parent_span_id"), Name: get("name"),
		Service: get("resource_attr:service.name"), StatusMessage: get("status_message"), Error: get("status_code") == "2",
		Labels: map[string]string{}, Attributes: map[string]string{}, Resource: map[string]string{}}
	if k, err := strconv.Atoi(get("kind")); err == nil && k > 0 && k < len(spanKinds) {
		sp.Kind = spanKinds[k]
	}
	startNs, _ := strconv.ParseInt(get("start_time_unix_nano"), 10, 64)
	durNs, _ := strconv.ParseInt(get("duration"), 10, 64)
	if durNs == 0 {
		end, _ := strconv.ParseInt(get("end_time_unix_nano"), 10, 64)
		durNs = max(end-startNs, 0)
	}
	sp.StartUs, sp.StartMs, sp.DurationUs = startNs/1000, startNs/1_000_000, durNs/1000
	events := map[int]*telemetryv1.SpanEvent{}
	event := func(i int) *telemetryv1.SpanEvent {
		if events[i] == nil {
			events[i] = &telemetryv1.SpanEvent{Attributes: map[string]string{}}
		}
		return events[i]
	}
	for k, v := range m {
		if v == "-" {
			v = ""
		}
		switch {
		case strings.HasPrefix(k, "resource_attr:"+labelAttr):
			sp.Labels[strings.TrimPrefix(k, "resource_attr:"+labelAttr)] = v
		case strings.HasPrefix(k, "resource_attr:"):
			if name := strings.TrimPrefix(k, "resource_attr:"); name != "service.name" {
				sp.Resource[name] = v
			}
		case strings.HasPrefix(k, "span_attr:"):
			sp.Attributes[strings.TrimPrefix(k, "span_attr:")] = v
		case strings.HasPrefix(k, "event:"):
			// event:<field>:<i> and event:event_attr:<name>:<i>
			rest := strings.TrimPrefix(k, "event:")
			j := strings.LastIndexByte(rest, ':')
			i, err := strconv.Atoi(rest[j+1:])
			if j < 0 || err != nil {
				continue
			}
			field := rest[:j]
			switch {
			case strings.HasPrefix(field, "event_attr:"):
				event(i).Attributes[strings.TrimPrefix(field, "event_attr:")] = v
			case strings.HasSuffix(field, "time_unix_nano"):
				ns, _ := strconv.ParseInt(v, 10, 64)
				event(i).TimeUs = ns / 1000
			case strings.HasSuffix(field, "name"):
				event(i).Name = v
			}
		}
	}
	for i := 0; i < len(events); i++ {
		if e := events[i]; e != nil {
			sp.Events = append(sp.Events, e)
		}
	}
	return sp
}

// spanRows runs a LogsQL query against VictoriaTraces and returns the rows.
func (s *store) spanRows(ctx context.Context, tc *child, form url.Values) ([]map[string]string, error) {
	if err := s.flush(ctx, tc, &s.dirtyTraces); err != nil {
		return nil, err
	}
	form.Set("disable_latency_offset", "true") // spans are searchable as soon as they are flushed
	res, err := s.do(ctx, http.MethodPost, tc.addr, "/select/logsql/query", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	var out []map[string]string
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("reading VictoriaTraces' answer: %w", err))
		}
		m := make(map[string]string, len(row))
		for k, v := range row {
			switch x := v.(type) {
			case string:
				m[k] = x
			case nil:
			default:
				b, _ := json.Marshal(x)
				m[k] = string(b)
			}
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("reading VictoriaTraces' answer: %w", err))
	}
	return out, nil
}

// traceWindow is the start of the range every trace lookup covers: retention plus a day.
func (s *store) traceWindow() string {
	days := s.cfg.Get().TracesRetentionDays + 1
	return rfc(time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixNano())
}

func (s *store) GetTrace(ctx context.Context, req *connect.Request[telemetryv1.GetTraceRequest]) (*connect.Response[telemetryv1.GetTraceResponse], error) {
	id := strings.ToLower(req.Msg.TraceId)
	if !validID(id, 32) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("trace id %q is not 32 hex characters", req.Msg.TraceId))
	}
	tc, err := s.tracesChild()
	if err != nil {
		return nil, err
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	rows, err := s.spanRows(ctx, tc, url.Values{"query": {"trace_id:=" + strconv.Quote(id)}, "start": {s.traceWindow()},
		"end": {rfc(time.Now().Add(time.Hour).UnixNano())}, "limit": {strconv.Itoa(s.cfg.Get().MaxTraceSpans)}})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no trace %s (traces are kept %d days)", id, s.cfg.Get().TracesRetentionDays))
	}
	out := &telemetryv1.GetTraceResponse{}
	for _, r := range rows {
		out.Spans = append(out.Spans, spanFrom(r))
	}
	sort.SliceStable(out.Spans, func(i, j int) bool { return out.Spans[i].StartUs < out.Spans[j].StartUs })
	return connect.NewResponse(out), nil
}

func (s *store) SearchTraces(ctx context.Context, req *connect.Request[telemetryv1.SearchTracesRequest]) (*connect.Response[telemetryv1.SearchTracesResponse], error) {
	f, err := query.Parse(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	filter, err := spansQL(f, req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tc, err := s.tracesChild()
	if err != nil {
		return nil, err
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	c := s.cfg.Get()
	limit := int(req.Msg.Limit)
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, c.MaxLimit)
	end := req.Msg.EndMs
	if end == 0 {
		end = time.Now().Add(time.Second).UnixMilli()
	}
	// 1: the newest matching traces, by their latest matching span.
	form := url.Values{"query": {filter + " | stats by (trace_id) max(_time) as t | sort by (t desc) | limit " + strconv.Itoa(limit)},
		"end": {rfc(end * 1e6)}}
	if req.Msg.StartMs > 0 {
		form.Set("start", rfc(req.Msg.StartMs*1e6))
	}
	hits, err := s.spanRows(ctx, tc, form)
	if err != nil {
		return nil, err
	}
	out := &telemetryv1.SearchTracesResponse{}
	if len(hits) == 0 {
		return connect.NewResponse(out), nil
	}
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		if validID(h["trace_id"], 32) {
			ids = append(ids, strconv.Quote(h["trace_id"]))
		}
	}
	// 2: the spans of those traces, summarized here. Each trace has its own share
	// of the limit: one with thousands of spans must not push the others out.
	in := "trace_id:in(" + strings.Join(ids, ",") + ")"
	all := url.Values{"start": {s.traceWindow()}, "end": {rfc(time.Now().Add(time.Hour).UnixNano())}}
	share := max(c.MaxTraceSpans/max(len(ids), 1), 100)
	all.Set("query", in+" | sort by (start_time_unix_nano) partition by (trace_id) limit "+strconv.Itoa(share))
	rows, err := s.spanRows(ctx, tc, all)
	if err != nil {
		return nil, err
	}
	byTrace := map[string][]*telemetryv1.Span{}
	for _, r := range rows {
		sp := spanFrom(r)
		byTrace[sp.TraceId] = append(byTrace[sp.TraceId], sp)
	}
	totals := map[string]map[string]string{}
	for _, spans := range byTrace {
		if len(spans) < share {
			continue
		}
		// 3: what the spans that were not read add, for all traces at once.
		for _, k := range []string{"project", "environment"} {
			if v := query.LabelValue(f.Terms, k); v != "" {
				in += " " + strconv.Quote("resource_attr:"+labelAttr+k) + ":=" + strconv.Quote(v)
			}
		}
		all.Set("query", in+` | stats by (trace_id) count_uniq(span_id) as spans, max(end_time_unix_nano) as last, count() if ("status_code":="2") as failed`)
		counted, err := s.spanRows(ctx, tc, all)
		if err != nil {
			return nil, err
		}
		for _, r := range counted {
			totals[r["trace_id"]] = r
		}
		break
	}
	for id, spans := range byTrace {
		t := f.Summarize(spans)
		if t == nil { // past its share the spans of this project can be missing
			continue
		}
		if more := totals[id]; more != nil && len(spans) >= share {
			if n, err := strconv.ParseUint(more["spans"], 10, 32); err == nil {
				t.Spans = uint32(n)
			}
			if last, err := strconv.ParseInt(more["last"], 10, 64); err == nil {
				t.DurationUs = max(t.DurationUs, last/1000-t.StartMs*1000)
			}
			if t.Labels[query.LabelStatus] == "" { // a run has failed when the run did, not one try of a step
				t.Error = t.Error || more["failed"] != "0"
			}
		}
		out.Traces = append(out.Traces, t)
	}
	sort.Slice(out.Traces, func(i, j int) bool {
		a, b := out.Traces[i], out.Traces[j]
		return a.StartMs > b.StartMs || (a.StartMs == b.StartMs && a.TraceId < b.TraceId)
	})
	return connect.NewResponse(out), nil
}

// spansQL translates a span search to a LogsQL filter over VictoriaTraces' fields.
func spansQL(f *query.Filter, m *telemetryv1.SearchTracesRequest) (string, error) {
	parts, err := spanTerms(f.Terms)
	if err != nil {
		return "", err
	}
	eq := func(field, v string) string { return strconv.Quote(field) + ":=" + strconv.Quote(v) }
	if m.Service != "" {
		parts = append(parts, eq("resource_attr:service.name", m.Service))
	}
	if m.MinDurationUs > 0 {
		parts = append(parts, "duration:>="+strconv.FormatInt(m.MinDurationUs*1000, 10))
	}
	if m.ErrorsOnly {
		parts = append(parts, eq("status_code", "2"))
	}
	if len(parts) == 0 {
		return "*", nil
	}
	return strings.Join(parts, " "), nil
}

// spanTerms translates terms over span fields: the same grammar as logsQL,
// with name, kind and status on the span and other keys on Kild's labels.
func spanTerms(ts []query.Term) ([]string, error) {
	var parts []string
	for _, t := range ts {
		var p string
		switch {
		case t.Op == "or" || t.Op == "and":
			var alts []string
			for _, a := range t.Any {
				sub, err := spanTerms(a.Terms)
				if err != nil {
					return nil, err
				}
				alts = append(alts, "("+strings.Join(sub, " ")+")")
			}
			p = "(" + strings.Join(alts, " or ") + ")"
		case !t.Attr && t.Key == "level":
			return nil, errors.New("level is for logs; spans take key=value, @attribute=value, status=error and words in the span name")
		case t.Op == "":
			p = `name:~` + strconv.Quote("(?i)"+regexp.QuoteMeta(t.Value))
		case !t.Attr && t.Key == "status":
			if t.Value != "error" && t.Value != "ok" || t.Op != "=" && t.Op != "!=" {
				return nil, fmt.Errorf("status takes =error or =ok, not %s%s", t.Op, t.Value)
			}
			p = `"status_code":="2"`
			if (t.Value == "ok") != (t.Op == "!=") {
				p = "!" + p
			}
		default:
			field := "resource_attr:" + labelAttr + t.Key
			switch {
			case t.Attr:
				field = "span_attr:" + t.Key
			case t.Key == "name":
				field = "name"
			case t.Key == "kind":
				if t.Op != "=" && t.Op != "!=" {
					return nil, fmt.Errorf("kind takes = or != with server, client, producer, consumer or internal")
				}
				t.Value = strconv.Itoa(kindNumber(t.Value))
				field = "kind"
			}
			p = logsTerm(query.Term{Attr: false, Key: field, Op: t.Op, Value: t.Value})
		}
		if t.Not {
			p = "!" + p
		}
		parts = append(parts, p)
	}
	return parts, nil
}

func (s *store) CountLogs(ctx context.Context, req *connect.Request[telemetryv1.CountLogsRequest]) (*connect.Response[telemetryv1.CountLogsResponse], error) {
	f, err := query.Parse(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	start, end, step := req.Msg.StartMs, req.Msg.EndMs, req.Msg.StepMs
	if end == 0 {
		end = time.Now().Add(time.Second).UnixMilli()
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	if step > 0 && (end-start)/step > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d buckets; raise step so there are at most %d (setting maxPointsPerSeries)", (end-start)/step, s.cfg.Get().MaxPointsPerSeries))
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	if err := s.flush(ctx, s.logs, &s.dirtyLogs); err != nil {
		return nil, err
	}
	stats := " | stats count() as n"
	if step > 0 {
		// Buckets start at start, not at the epoch: offset by start mod step.
		stats = fmt.Sprintf(" | stats by (_time:%dms offset %dms) count() as n", step, ((start%step)+step)%step)
	}
	form := url.Values{"query": {logsQL(f) + stats}, "start": {rfc(start * 1e6)}, "end": {rfc(end*1e6 - 1)}}
	res, err := s.do(ctx, http.MethodPost, s.logs.addr, "/select/logsql/query", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	out := &telemetryv1.CountLogsResponse{}
	dec := json.NewDecoder(res.Body)
	for {
		var row struct{ Time, N string }
		var raw map[string]string
		if err := dec.Decode(&raw); err != nil {
			break
		}
		row.Time, row.N = raw["_time"], raw["n"]
		n, _ := strconv.ParseFloat(row.N, 64)
		if n == 0 {
			continue
		}
		t := start
		if step > 0 {
			ts, err := time.Parse(time.RFC3339Nano, row.Time)
			if err != nil {
				continue
			}
			t = ts.UnixMilli()
		}
		out.Points = append(out.Points, &telemetryv1.Point{TimeMs: t, Value: n})
		out.Total += uint64(n)
	}
	sort.Slice(out.Points, func(i, j int) bool { return out.Points[i].TimeMs < out.Points[j].TimeMs })
	return connect.NewResponse(out), nil
}
