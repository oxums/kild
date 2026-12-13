// Package otlpenc encodes Kild telemetry records as OTLP data (TracesData,
// LogsData, MetricsData: the same wire format as the collector's Export
// requests), for stores that ingest OTLP (o/victoria's VictoriaTraces) and
// for OTLP exporters. Kild's labels ride as resource attributes "kild.<label>".
package otlpenc

import (
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// LabelAttr prefixes Kild's labels among resource attributes.
const LabelAttr = "kild."

// SpanKinds are the OTLP span kinds by number.
var SpanKinds = []string{"", "internal", "server", "client", "producer", "consumer"}

// KindNumber is the OTLP number of a span kind name (0 = unspecified).
func KindNumber(k string) int {
	for i, n := range SpanKinds {
		if n == k {
			return i
		}
	}
	return 0
}

// Str is a string attribute.
func Str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// Attrs appends m's non-empty values, sorted by key, with a key prefix.
func Attrs(m map[string]string, prefix string, into []*commonpb.KeyValue) []*commonpb.KeyValue {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m[k] != "" {
			into = append(into, Str(prefix+k, m[k]))
		}
	}
	return into
}

var reHex = regexp.MustCompile(`^[0-9a-f]+$`)

// ValidID reports whether id is n lowercase hex characters.
func ValidID(id string, n int) bool { return len(id) == n && reHex.MatchString(id) }

// resource builds a resource and its grouping key.
func resource(service string, labels, extra map[string]string) (*resourcepb.Resource, string) {
	if service == "" {
		service = "unknown_service"
	}
	ra := []*commonpb.KeyValue{Str("service.name", service)}
	ra = Attrs(labels, LabelAttr, ra)
	rest := map[string]string{}
	for k, v := range extra {
		if k != "service.name" && !strings.HasPrefix(k, LabelAttr) {
			rest[k] = v
		}
	}
	ra = Attrs(rest, "", ra)
	r := &resourcepb.Resource{Attributes: ra}
	key, _ := proto.Marshal(r)
	return r, string(key)
}

// Spans groups spans by resource into TracesData; spans with bad ids or no
// name are counted as rejected.
func Spans(spans []*telemetryv1.Span) (*tracepb.TracesData, int, int) {
	td := &tracepb.TracesData{}
	byRes := map[string]*tracepb.ScopeSpans{}
	accepted, rejected := 0, 0
	now := time.Now().UnixMicro()
	for _, sp := range spans {
		if !ValidID(sp.TraceId, 32) || !ValidID(sp.SpanId, 16) || sp.Name == "" || (sp.ParentSpanId != "" && !ValidID(sp.ParentSpanId, 16)) {
			rejected++
			continue
		}
		res, key := resource(sp.Service, sp.Labels, sp.Resource)
		ss := byRes[key]
		if ss == nil {
			ss = &tracepb.ScopeSpans{Scope: &commonpb.InstrumentationScope{Name: "kild"}}
			byRes[key] = ss
			td.ResourceSpans = append(td.ResourceSpans, &tracepb.ResourceSpans{Resource: res, ScopeSpans: []*tracepb.ScopeSpans{ss}})
		}
		start := sp.StartUs
		if start == 0 {
			start = sp.StartMs * 1000
		}
		if start == 0 {
			start = now
		}
		tid, _ := hex.DecodeString(sp.TraceId)
		sid, _ := hex.DecodeString(sp.SpanId)
		pid, _ := hex.DecodeString(sp.ParentSpanId)
		o := &tracepb.Span{TraceId: tid, SpanId: sid, ParentSpanId: pid, Name: sp.Name, Kind: tracepb.Span_SpanKind(KindNumber(sp.Kind)),
			StartTimeUnixNano: uint64(start) * 1000, EndTimeUnixNano: uint64(start+max(sp.DurationUs, 0)) * 1000,
			Attributes: Attrs(sp.Attributes, "", nil), Status: &tracepb.Status{Message: sp.StatusMessage}}
		if sp.Error {
			o.Status.Code = tracepb.Status_STATUS_CODE_ERROR
		}
		for _, e := range sp.Events {
			o.Events = append(o.Events, &tracepb.Span_Event{TimeUnixNano: uint64(e.TimeUs) * 1000, Name: e.Name, Attributes: Attrs(e.Attributes, "", nil)})
		}
		ss.Spans = append(ss.Spans, o)
		accepted++
	}
	return td, accepted, rejected
}

var severity = map[string]logspb.SeverityNumber{"debug": logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "info": logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
	"warn": logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "warning": logspb.SeverityNumber_SEVERITY_NUMBER_WARN,
	"error": logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "fatal": logspb.SeverityNumber_SEVERITY_NUMBER_FATAL}

// Logs groups log records by labels into LogsData.
func Logs(recs []*telemetryv1.LogRecord) *logspb.LogsData {
	ld := &logspb.LogsData{}
	byRes := map[string]*logspb.ScopeLogs{}
	for _, r := range recs {
		svc := r.Attributes["service.name"]
		if svc == "" {
			svc = r.Labels["service"]
		}
		res, key := resource(svc, r.Labels, nil)
		sl := byRes[key]
		if sl == nil {
			sl = &logspb.ScopeLogs{Scope: &commonpb.InstrumentationScope{Name: "kild"}}
			byRes[key] = sl
			ld.ResourceLogs = append(ld.ResourceLogs, &logspb.ResourceLogs{Resource: res, ScopeLogs: []*logspb.ScopeLogs{sl}})
		}
		lr := &logspb.LogRecord{TimeUnixNano: uint64(r.TimeMs) * 1e6, SeverityText: r.Level, SeverityNumber: severity[strings.ToLower(r.Level)],
			Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: r.Body}}, Attributes: Attrs(r.Attributes, "", nil)}
		if ValidID(r.TraceId, 32) {
			lr.TraceId, _ = hex.DecodeString(r.TraceId)
		}
		sl.LogRecords = append(sl.LogRecords, lr)
	}
	return ld
}

// Metrics encodes points as gauges, one data point each, grouped by name and
// the record's Kild labels (other labels stay data point attributes).
func Metrics(pts []*telemetryv1.MetricPoint) *metricspb.MetricsData {
	md := &metricspb.MetricsData{}
	type key struct{ res, name string }
	byRes := map[string]*metricspb.ScopeMetrics{}
	byName := map[key]*metricspb.Gauge{}
	for _, p := range pts {
		kild, rest := map[string]string{}, map[string]string{}
		for k, v := range p.Labels {
			switch k {
			case "project", "environment", "service", "deployment", "replica":
				kild[k] = v
			default:
				rest[k] = v
			}
		}
		res, rk := resource(kild["service"], kild, nil)
		sm := byRes[rk]
		if sm == nil {
			sm = &metricspb.ScopeMetrics{Scope: &commonpb.InstrumentationScope{Name: "kild"}}
			byRes[rk] = sm
			md.ResourceMetrics = append(md.ResourceMetrics, &metricspb.ResourceMetrics{Resource: res, ScopeMetrics: []*metricspb.ScopeMetrics{sm}})
		}
		g := byName[key{rk, p.Name}]
		if g == nil {
			g = &metricspb.Gauge{}
			byName[key{rk, p.Name}] = g
			sm.Metrics = append(sm.Metrics, &metricspb.Metric{Name: p.Name, Data: &metricspb.Metric_Gauge{Gauge: g}})
		}
		g.DataPoints = append(g.DataPoints, &metricspb.NumberDataPoint{TimeUnixNano: uint64(p.TimeMs) * 1e6, Attributes: Attrs(rest, "", nil),
			Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: p.Value}})
	}
	return md
}
