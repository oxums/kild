package query

import (
	"sort"
	"strings"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// MatchSpan reports whether a span matches: key=value on its labels (name=,
// kind= and status=error|ok on the span itself), @attr=value on its
// attributes, bare words on its name. level>= never matches a span.
func (f *Filter) MatchSpan(s *telemetryv1.Span) bool {
	name := strings.ToLower(s.Name)
	for _, t := range f.Terms {
		var got string
		switch {
		case t.Op == "":
			if !strings.Contains(name, t.Value) {
				return false
			}
			continue
		case t.Op == ">=":
			return false
		case t.Attr:
			got = s.Attributes[t.Key]
		case t.Key == "name":
			got = s.Name
		case t.Key == "kind":
			got = s.Kind
		case t.Key == "status":
			got = "ok"
			if s.Error {
				got = "error"
			}
		default:
			got = s.Labels[t.Key]
		}
		if (got == t.Value) != (t.Op == "=") {
			return false
		}
	}
	return true
}

// StartUs is a span's start in microseconds.
func StartUs(s *telemetryv1.Span) int64 {
	if s.StartUs != 0 {
		return s.StartUs
	}
	return s.StartMs * 1000
}

// Summarize builds a trace's summary from its spans (any order). The root is
// the span with no parent in the set, earliest first.
func Summarize(spans []*telemetryv1.Span) *telemetryv1.TraceSummary {
	if len(spans) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(spans))
	for _, s := range spans {
		ids[s.SpanId] = true
	}
	var root *telemetryv1.Span
	start, end := int64(1<<62), int64(0)
	services := map[string]bool{}
	out := &telemetryv1.TraceSummary{TraceId: spans[0].TraceId, Spans: uint32(len(spans))}
	for _, s := range spans {
		st := StartUs(s)
		start, end = min(start, st), max(end, st+s.DurationUs)
		if s.Error {
			out.Error = true
		}
		if s.Service != "" {
			services[s.Service] = true
		}
		isRoot := s.ParentSpanId == "" || !ids[s.ParentSpanId]
		if isRoot && (root == nil || st < StartUs(root)) {
			root = s
		}
	}
	if root == nil {
		root = spans[0]
	}
	out.RootName, out.Service, out.Labels = root.Name, root.Service, root.Labels
	out.StartMs, out.DurationUs = start/1000, end-start
	for s := range services {
		out.Services = append(out.Services, s)
	}
	sort.Strings(out.Services)
	return out
}
