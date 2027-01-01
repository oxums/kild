package query

import (
	"slices"
	"sort"
	"strings"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// MatchSpan reports whether a span matches: key=value on its labels (name=,
// kind= and status=error|ok on the span itself), @attr=value on its
// attributes, bare words on its name. level>= never matches a span.
func (f *Filter) MatchSpan(s *telemetryv1.Span) bool {
	return f.Match(Record{Body: strings.ToLower(s.Name), Get: func(attr bool, key string) string {
		switch {
		case attr:
			return s.Attributes[key]
		case key == "name":
			return s.Name
		case key == "kind":
			return s.Kind
		case key == "status":
			if s.Error {
				return "error"
			}
			return "ok"
		case key == "level":
			return "" // spans have no level
		}
		return s.Labels[key]
	}})
}

// StartUs is a span's start in microseconds.
func StartUs(s *telemetryv1.Span) int64 {
	if s.StartUs != 0 {
		return s.StartUs
	}
	return s.StartMs * 1000
}

// Labels on the spans of a workflow's runs (D490). The workflow's name is on all of them, the others on the run's own span.
const (
	LabelWorkflow = "workflow"
	LabelRun      = "run"
	LabelStatus   = "run_status"
	// LabelPending: the run goes on, and the span with its end comes later under the same id.
	LabelPending = "pending"
)

// Pending reports whether a span stands in for one that is not over. Its duration is no duration.
func Pending(s *telemetryv1.Span) bool { return s.Labels[LabelPending] != "" }

// Merge keeps each span once: the one that ends last, and of two that end together the one that is over.
func Merge(spans []*telemetryv1.Span) []*telemetryv1.Span {
	at := make(map[string]int, len(spans))
	out := make([]*telemetryv1.Span, 0, len(spans))
	for _, s := range spans {
		i, seen := at[s.SpanId]
		if !seen {
			at[s.SpanId] = len(out)
			out = append(out, s)
			continue
		}
		a, b := StartUs(out[i])+out[i].DurationUs, StartUs(s)+s.DurationUs
		if b > a || b == a && Pending(out[i]) {
			out[i] = s
		}
	}
	return out
}

// Summarize builds the summary of a trace f found from the trace's spans (any
// order), or nil without any. A trace can pass through several projects: only
// spans of the project and environment f names count, so nobody reads the names
// of another project's services. The root is the span with no parent in the
// set, earliest first. The trace of a workflow's run is the run: it has failed
// when that has, and not when a step failed once and went well the next time.
func (f *Filter) Summarize(spans []*telemetryv1.Span) *telemetryv1.TraceSummary {
	for _, k := range []string{"project", "environment"} {
		if v := LabelValue(f.Terms, k); v != "" {
			spans = slices.DeleteFunc(slices.Clone(spans), func(s *telemetryv1.Span) bool { return s.Labels[k] != v })
		}
	}
	if len(spans) == 0 {
		return nil
	}
	spans = Merge(spans)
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
		run := s.Labels[LabelStatus] != ""
		if run || isRoot && (root == nil || root.Labels[LabelStatus] == "" && st < StartUs(root)) {
			root = s
		}
	}
	if root == nil {
		root = spans[0]
	}
	out.RootName, out.Service, out.Labels = root.Name, root.Service, root.Labels
	out.StartMs, out.DurationUs = start/1000, end-start
	if root.Labels[LabelStatus] != "" {
		out.Error = root.Error
	}
	for s := range services {
		out.Services = append(out.Services, s)
	}
	sort.Strings(out.Services)
	return out
}
