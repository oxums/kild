package otlp

import (
	"encoding/hex"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/tracectx"
)

// Exception is an error an SDK recorded, whole: before MaxValueLen cuts its
// stack trace. OpenTelemetry's conventions put them on log records; span events
// are the older way that most SDKs still use
// (opentelemetry.io/docs/specs/semconv/exceptions/exceptions-logs).
type Exception struct {
	Service, Deployment, Replica string
	Type, Message, Stack         string
	TraceID, SpanID              string
	TimeMs                       int64 // 0: not said
}

func exception(lb map[string]string, attrs []*commonpb.KeyValue, ns uint64, trace, span []byte) (Exception, bool) {
	e := Exception{Service: lb[telemetry.KeyService], Deployment: lb[telemetry.KeyDeployment], Replica: lb[telemetry.KeyReplica], TimeMs: ms(ns)}
	for _, kv := range attrs {
		switch kv.Key {
		case "exception.type":
			e.Type = anyString(kv.Value)
		case "exception.message":
			e.Message = anyString(kv.Value)
		case "exception.stacktrace":
			e.Stack = anyString(kv.Value)
		}
	}
	if len(trace) == 16 {
		e.TraceID = hex.EncodeToString(trace)
	}
	if len(span) == 8 {
		e.SpanID = hex.EncodeToString(span)
	}
	return e, e.Type != "" || e.Message != "" || e.Stack != ""
}

// logExceptions finds the errors in log records.
func logExceptions(c Claims, rls []*logspb.ResourceLogs) (out []Exception) {
	for _, rl := range rls {
		lb := labels(c, rl.Resource)
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				t := r.TimeUnixNano
				if t == 0 {
					t = r.ObservedTimeUnixNano
				}
				if e, ok := exception(lb, r.Attributes, t, r.TraceId, r.SpanId); ok {
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// spanExceptions finds the errors in the events of spans, also of spans that
// are not sampled: those are errors all the same, only without a trace to open.
func (l Limits) spanExceptions(c Claims, rss []*tracepb.ResourceSpans) (out []Exception) {
	for _, rs := range rss {
		lb := labels(c, rs.Resource)
		ratio := sampleRatio(rs.Resource)
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				for i, ev := range s.Events {
					if i >= l.MaxAttributes {
						break
					}
					if ev.Name != "exception" {
						continue
					}
					e, ok := exception(lb, ev.Attributes, ev.TimeUnixNano, s.TraceId, s.SpanId)
					if !ok {
						continue
					}
					if len(s.TraceId) != 16 || !tracectx.Sampled(s.TraceId, ratio) {
						e.TraceID, e.SpanID = "", ""
					}
					out = append(out, e)
				}
			}
		}
	}
	return out
}
