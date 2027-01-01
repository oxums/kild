package otlp

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/tracectx"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Limits bound what one record may carry (telemetry.otlp.* settings).
type Limits struct {
	MaxAttributes int // per record; extra attributes are dropped
	MaxValueLen   int // longer values are cut
	MetricLabels  int // data point attributes kept as metric labels
}

// Resource attributes Kild injects (OTEL_RESOURCE_ATTRIBUTES) that become labels.
const (
	AttrDeployment = "kild.deployment"
	AttrReplica    = "kild.replica"
)

// labels are a record's Kild labels: the token's claims, plus the deployment
// and replica the workload reports (they cannot widen what it may write to).
func labels(c Claims, res *resourcepb.Resource) map[string]string {
	lb := map[string]string{telemetry.KeyProject: c.Project, telemetry.KeyEnvironment: c.Environment, telemetry.KeyService: c.Service, telemetry.KeyStream: "otlp"}
	for _, kv := range res.GetAttributes() {
		switch kv.Key {
		case AttrDeployment:
			lb[telemetry.KeyDeployment] = anyString(kv.Value)
		case AttrReplica:
			lb[telemetry.KeyReplica] = anyString(kv.Value)
		}
	}
	return lb
}

func anyString(v *commonpb.AnyValue) string {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	case *commonpb.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonpb.AnyValue_DoubleValue:
		return strconv.FormatFloat(x.DoubleValue, 'g', -1, 64)
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(x.BytesValue)
	case nil:
		return ""
	default:
		b, _ := json.Marshal(anyJSON(v))
		return string(b)
	}
}

func anyJSON(v *commonpb.AnyValue) any {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_ArrayValue:
		out := make([]any, 0, len(x.ArrayValue.GetValues()))
		for _, e := range x.ArrayValue.GetValues() {
			out = append(out, anyJSON(e))
		}
		return out
	case *commonpb.AnyValue_KvlistValue:
		out := map[string]any{}
		for _, kv := range x.KvlistValue.GetValues() {
			out[kv.Key] = anyJSON(kv.Value)
		}
		return out
	default:
		return anyString(v)
	}
}

func (l Limits) cut(s string) string {
	if l.MaxValueLen > 0 && len(s) > l.MaxValueLen {
		return s[:l.MaxValueLen] + "…"
	}
	return s
}

func (l Limits) attrs(kvs []*commonpb.KeyValue, max int, skip func(string) bool) map[string]string {
	out := make(map[string]string, min(len(kvs), max))
	for _, kv := range kvs {
		if len(out) >= max {
			break
		}
		if kv.Key == "" || (skip != nil && skip(kv.Key)) {
			continue
		}
		out[kv.Key] = l.cut(anyString(kv.Value))
	}
	return out
}

func resourceService(res *resourcepb.Resource) string {
	for _, kv := range res.GetAttributes() {
		if kv.Key == "service.name" {
			return anyString(kv.Value)
		}
	}
	return ""
}

func ms(ns uint64) int64 { return int64(ns / 1e6) }

// Level maps an OTLP severity to Kild's levels.
func Level(n logspb.SeverityNumber, text string) string {
	switch {
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL:
		return "fatal"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_ERROR:
		return "error"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_WARN:
		return "warn"
	case n >= logspb.SeverityNumber_SEVERITY_NUMBER_INFO:
		return "info"
	case n > 0:
		return "debug"
	}
	switch t := strings.ToLower(text); {
	case strings.HasPrefix(t, "fatal"), strings.HasPrefix(t, "crit"), strings.HasPrefix(t, "panic"):
		return "fatal"
	case strings.HasPrefix(t, "err"):
		return "error"
	case strings.HasPrefix(t, "warn"):
		return "warn"
	case strings.HasPrefix(t, "debug"), strings.HasPrefix(t, "trace"):
		return "debug"
	}
	return "info"
}

// Logs converts OTLP logs. The OTel service name is kept as the attribute service.name.
func (l Limits) Logs(c Claims, rls []*logspb.ResourceLogs) []*telemetryv1.LogRecord {
	var out []*telemetryv1.LogRecord
	now := time.Now().UnixMilli()
	for _, rl := range rls {
		lb := labels(c, rl.Resource)
		svc := resourceService(rl.Resource)
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				t := ms(r.TimeUnixNano)
				if t == 0 {
					t = ms(r.ObservedTimeUnixNano)
				}
				if t == 0 {
					t = now
				}
				rec := &telemetryv1.LogRecord{TimeMs: t, Level: Level(r.SeverityNumber, r.SeverityText), Body: l.cut(anyString(r.Body)),
					Labels: lb, Attributes: l.attrs(r.Attributes, l.MaxAttributes, nil)}
				if svc != "" && len(rec.Attributes) < l.MaxAttributes {
					rec.Attributes["service.name"] = svc
				}
				if len(r.TraceId) == 16 {
					rec.TraceId = hex.EncodeToString(r.TraceId)
				}
				if len(r.SpanId) == 8 && len(rec.Attributes) < l.MaxAttributes {
					rec.Attributes["span_id"] = hex.EncodeToString(r.SpanId)
				}
				out = append(out, rec)
			}
		}
	}
	return out
}

var spanKinds = map[tracepb.Span_SpanKind]string{tracepb.Span_SPAN_KIND_INTERNAL: "internal", tracepb.Span_SPAN_KIND_SERVER: "server",
	tracepb.Span_SPAN_KIND_CLIENT: "client", tracepb.Span_SPAN_KIND_PRODUCER: "producer", tracepb.Span_SPAN_KIND_CONSUMER: "consumer"}

// Spans converts OTLP spans; spans without valid ids are counted as rejected.
func (l Limits) Spans(c Claims, rss []*tracepb.ResourceSpans) ([]*telemetryv1.Span, int) {
	var out []*telemetryv1.Span
	rejected := 0
	for _, rs := range rss {
		lb := labels(c, rs.Resource)
		svc := resourceService(rs.Resource)
		res := l.attrs(rs.Resource.GetAttributes(), l.MaxAttributes, func(k string) bool { return k == "service.name" || strings.HasPrefix(k, "kild.") })
		ratio := sampleRatio(rs.Resource)
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				if len(s.TraceId) != 16 || len(s.SpanId) != 8 || s.Name == "" {
					rejected++
					continue
				}
				if !tracectx.Sampled(s.TraceId, ratio) { // dropped on purpose (AttrSampleRatio), not rejected
					continue
				}
				start := int64(s.StartTimeUnixNano / 1000)
				sp := &telemetryv1.Span{TraceId: hex.EncodeToString(s.TraceId), SpanId: hex.EncodeToString(s.SpanId), Name: l.cut(s.Name), Service: svc,
					StartUs: start, StartMs: start / 1000, DurationUs: max(int64(s.EndTimeUnixNano/1000)-start, 0), Kind: spanKinds[s.Kind],
					Error: s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR, StatusMessage: l.cut(s.Status.GetMessage()),
					Labels: lb, Resource: res, Attributes: l.attrs(s.Attributes, l.MaxAttributes, nil)}
				if len(s.ParentSpanId) == 8 {
					sp.ParentSpanId = hex.EncodeToString(s.ParentSpanId)
				}
				for i, e := range s.Events {
					if i >= l.MaxAttributes {
						break
					}
					sp.Events = append(sp.Events, &telemetryv1.SpanEvent{TimeUs: int64(e.TimeUnixNano / 1000), Name: l.cut(e.Name), Attributes: l.attrs(e.Attributes, l.MaxAttributes, nil)})
				}
				out = append(out, sp)
			}
		}
	}
	return out, rejected
}

// Metrics converts OTLP metrics to points: gauges and sums as they are,
// histograms as name_count, name_sum and cumulative name_bucket{le}, summaries
// as name_count, name_sum and name{quantile}. Data point attributes become
// labels, at most MetricLabels of them (cardinality: docs/09 hazards).
func (l Limits) Metrics(c Claims, rms []*metricspb.ResourceMetrics) []*telemetryv1.MetricPoint {
	var out []*telemetryv1.MetricPoint
	now := time.Now().UnixMilli()
	for _, rm := range rms {
		base := labels(c, rm.Resource)
		delete(base, telemetry.KeyStream)
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if strings.HasPrefix(m.Name, "kild_workflow_") {
					continue // what workflows do is counted by Kild, not told by an app
				}
				add := func(name string, attrs []*commonpb.KeyValue, t uint64, v float64, extra ...string) {
					if math.IsNaN(v) || math.IsInf(v, 0) {
						return
					}
					lb := make(map[string]string, len(base)+len(attrs)+1)
					for k, v := range l.attrs(attrs, l.MetricLabels, func(k string) bool { _, kild := base[k]; return kild }) {
						lb[k] = v
					}
					for k, v := range base {
						lb[k] = v
					}
					for i := 0; i+1 < len(extra); i += 2 {
						lb[extra[i]] = extra[i+1]
					}
					tm := ms(t)
					if tm == 0 {
						tm = now
					}
					out = append(out, &telemetryv1.MetricPoint{Name: name, Labels: lb, TimeMs: tm, Value: v})
				}
				num := func(dp *metricspb.NumberDataPoint) float64 {
					if x, ok := dp.Value.(*metricspb.NumberDataPoint_AsInt); ok {
						return float64(x.AsInt)
					}
					return dp.GetAsDouble()
				}
				switch d := m.Data.(type) {
				case *metricspb.Metric_Gauge:
					for _, dp := range d.Gauge.DataPoints {
						add(m.Name, dp.Attributes, dp.TimeUnixNano, num(dp))
					}
				case *metricspb.Metric_Sum:
					for _, dp := range d.Sum.DataPoints {
						add(m.Name, dp.Attributes, dp.TimeUnixNano, num(dp))
					}
				case *metricspb.Metric_Histogram:
					for _, dp := range d.Histogram.DataPoints {
						add(m.Name+"_count", dp.Attributes, dp.TimeUnixNano, float64(dp.Count))
						add(m.Name+"_sum", dp.Attributes, dp.TimeUnixNano, dp.GetSum())
						var cum uint64
						for i, n := range dp.BucketCounts {
							cum += n
							le := "+Inf"
							if i < len(dp.ExplicitBounds) {
								le = strconv.FormatFloat(dp.ExplicitBounds[i], 'g', -1, 64)
							}
							add(m.Name+"_bucket", dp.Attributes, dp.TimeUnixNano, float64(cum), "le", le)
						}
					}
				case *metricspb.Metric_ExponentialHistogram:
					for _, dp := range d.ExponentialHistogram.DataPoints {
						add(m.Name+"_count", dp.Attributes, dp.TimeUnixNano, float64(dp.Count))
						add(m.Name+"_sum", dp.Attributes, dp.TimeUnixNano, dp.GetSum())
					}
				case *metricspb.Metric_Summary:
					for _, dp := range d.Summary.DataPoints {
						add(m.Name+"_count", dp.Attributes, dp.TimeUnixNano, float64(dp.Count))
						add(m.Name+"_sum", dp.Attributes, dp.TimeUnixNano, dp.Sum)
						for _, q := range dp.QuantileValues {
							add(m.Name, dp.Attributes, dp.TimeUnixNano, q.Value, "quantile", strconv.FormatFloat(q.Quantile, 'g', -1, 64))
						}
					}
				}
			}
		}
	}
	return out
}
