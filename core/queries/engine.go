package queries

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/telemetry/ql"
	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Other is the label value lines past a metric's series cap are counted under.
const Other = "(other)"

// The engine counts log-based metrics as lines reach the telemetry pipeline
// (Pipeline.LogMetrics). Offer runs under the pipeline's lock, so it does
// CPU work only: the candidates are the line's project's metrics, each a
// compiled filter (query.Filter, the store contract's own matcher). Counts
// go into per-interval windows, as request metrics do (core/telemetry/
// requests.go), and Flush sends the ended ones as kild_log_<name> points
// stamped at the interval's end.
//
// Memory is bounded: at most the open interval and the one that just ended
// are held, each with at most max_series series per metric (plus (other)).
//
// Restarts never count a line twice: nothing of the interval in progress is
// sent at shutdown, and a new engine drops lines older than the interval it
// started in (the collector resends recent lines after a restart). The
// interval in progress at a restart is therefore lost, or counted only from
// the lines resent (TestIntervalLoss).

// Compiled is a metric ready to count.
type Compiled struct {
	Metric    *LogMetric
	Line      *ql.Line
	MaxSeries int
	LabelMax  int // bytes per label value
}

// LogMetricStatus is what the engine knows of one metric since it started.
type LogMetricStatus struct {
	Lines   uint64 `json:"lines" doc:"Lines counted since Kild started."`
	Invalid uint64 `json:"invalid" doc:"Matching lines skipped because the field was missing or not a number."`
	Late    uint64 `json:"late" doc:"Matching lines older than the metric or than Kild's start (resent after a restart), not counted again."`
	Series  int    `json:"series" doc:"Label combinations seen, up to queries.metrics.max_series."`
	Capped  bool   `json:"capped" doc:"More combinations than the cap arrived; they are counted under (other)."`
	Error   string `json:"error,omitempty" doc:"Why the metric cannot count now (a service its filter names was removed, …): it keeps its last working definition."`
}

type metricState struct {
	id, project, stored string
	filter              query.Filter
	body                bool // the filter searches the message
	fieldAttr           bool
	field               string // "" counts
	labels              []labelRef
	from                int64 // ms: lines before the metric existed do not count
	maxSeries, labelMax int
	sig                 string
	known               map[string]bool // series keys seen (bounded by maxSeries)
	st                  LogMetricStatus
}

type labelRef struct {
	attr bool
	key  string
	name string // stored label name
}

type window struct {
	end  int64
	vals map[*metricState]map[string]float64
}

// Engine counts log-based metrics. Safe for concurrent use.
type Engine struct {
	emit func(...*telemetryv1.MetricPoint)
	now  func() time.Time

	mu        sync.Mutex
	iv        int64 // ms
	started   int64 // the interval the engine started in: older lines were counted before a restart
	emitted   int64 // intervals ending at or before this are sent
	byProject map[string][]*metricState
	byID      map[string]*metricState
	windows   map[int64]*window
}

// NewEngine starts counting at now's interval; emit receives ended intervals' points.
func NewEngine(iv time.Duration, now func() time.Time, emit func(...*telemetryv1.MetricPoint)) *Engine {
	if now == nil {
		now = time.Now
	}
	ms := max(iv.Milliseconds(), 1)
	start := now().UnixMilli() / ms * ms
	return &Engine{emit: emit, now: now, iv: ms, started: start, emitted: start,
		byProject: map[string][]*metricState{}, byID: map[string]*metricState{}, windows: map[int64]*window{}}
}

// Set replaces the metrics counted. A metric whose definition did not
// change keeps its series and counters; failed maps ids that could not be
// compiled now to why: they keep counting with their last definition.
func (e *Engine) Set(iv time.Duration, ms []Compiled, failed map[string]string) {
	next := map[string]*metricState{}
	for _, c := range ms {
		next[c.Metric.ID] = compile(c)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.iv = max(iv.Milliseconds(), 1)
	broken := map[string]bool{}
	for id, why := range failed {
		old := e.byID[id]
		if old == nil || broken[id] {
			old = &metricState{id: id, known: map[string]bool{}} // never counted: nothing to keep
			broken[id] = true
		}
		old.st.Error = why
		next[id] = old
	}
	for id, s := range next {
		if old := e.byID[id]; old != nil && old != s && !broken[id] {
			s.st = old.st
			if old.sig == s.sig {
				s.known = old.known
				// the open intervals carry on under the new definition: one point per series and interval
				for _, w := range e.windows {
					if v := w.vals[old]; v != nil {
						w.vals[s] = v
						delete(w.vals, old)
					}
				}
			} else {
				s.st.Series, s.st.Capped = 0, false
			}
			s.st.Error = ""
		}
	}
	e.byID = next
	e.byProject = map[string][]*metricState{}
	for id, s := range next {
		if s.project != "" && !broken[id] {
			e.byProject[s.project] = append(e.byProject[s.project], s)
		}
	}
}

func compile(c Compiled) *metricState {
	m := c.Metric
	s := &metricState{id: m.ID, project: m.ProjectID, stored: m.Stored(), filter: query.Filter{Terms: c.Line.Terms},
		from: m.CreatedAt.UnixMilli(), maxSeries: max(c.MaxSeries, 1), labelMax: max(c.LabelMax, 1), known: map[string]bool{}}
	s.body = hasBody(c.Line.Terms)
	if c.Line.Field != "" {
		s.field = strings.TrimPrefix(c.Line.Field, "@")
		s.fieldAttr = s.field != c.Line.Field
	}
	for _, l := range c.Line.Labels {
		k := strings.TrimPrefix(l, "@")
		s.labels = append(s.labels, labelRef{attr: k != l, key: k, name: ql.LabelName(l)})
	}
	s.sig = strings.Join(c.Line.Labels, "\x00")
	return s
}

func hasBody(ts []query.Term) bool {
	for _, t := range ts {
		if t.Op == "" {
			return true
		}
		for _, f := range t.Any {
			if hasBody(f.Terms) {
				return true
			}
		}
	}
	return false
}

// Status reports a metric's counters (false: not counted on this server).
func (e *Engine) Status(id string) (LogMetricStatus, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.byID[id]
	if s == nil {
		return LogMetricStatus{}, false
	}
	st := s.st
	st.Series = len(s.known)
	return st, true
}

// Offer counts one log line into every metric of its project it matches.
func (e *Engine) Offer(r *telemetryv1.LogRecord) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cands := e.byProject[r.Labels["project"]]
	if len(cands) == 0 {
		return
	}
	get := func(attr bool, key string) string {
		switch {
		case attr:
			return r.Attributes[key]
		case key == "level":
			return r.Level
		}
		return r.Labels[key]
	}
	rec := query.Record{Level: true, Get: get}
	lowered := false
	cur := e.now().UnixMilli() / e.iv * e.iv
	start := min(r.TimeMs/e.iv*e.iv, cur) // a clock ahead counts now
	late := r.TimeMs < e.started
	if !late && start < e.emitted {
		start = cur // its interval was sent: it counts in the current one
	}
	for _, s := range cands {
		if s.body && !lowered {
			rec.Body, lowered = strings.ToLower(r.Body), true
		}
		if !s.filter.Match(rec) {
			continue
		}
		if late || r.TimeMs < s.from {
			s.st.Late++
			continue
		}
		v := 1.0
		if s.field != "" {
			f, err := strconv.ParseFloat(strings.TrimSpace(get(s.fieldAttr, s.field)), 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				s.st.Invalid++
				continue
			}
			v = f
		}
		key := s.key(get, r.Labels["environment"])
		w := e.windows[start]
		if w == nil {
			w = &window{end: start + e.iv, vals: map[*metricState]map[string]float64{}}
			e.windows[start] = w
		}
		vals := w.vals[s]
		if vals == nil {
			vals = map[string]float64{}
			w.vals[s] = vals
		}
		vals[key] += v
		s.st.Lines++
	}
}

// key is the series of a line: its environment and label values, joined;
// past the cap, the labels read (other).
func (s *metricState) key(get func(bool, string) string, env string) string {
	var b strings.Builder
	b.WriteString(env)
	for _, l := range s.labels {
		b.WriteByte(0)
		v := get(l.attr, l.key)
		if len(v) > s.labelMax {
			v = strings.ToValidUTF8(v[:s.labelMax], "")
		}
		b.WriteString(v)
	}
	k := b.String()
	if s.known[k] {
		return k
	}
	if len(s.known) < s.maxSeries {
		s.known[k] = true
		return k
	}
	s.st.Capped = true
	return env + strings.Repeat("\x00"+Other, len(s.labels))
}

// Flush sends the intervals that have ended. Call it often (every few seconds).
func (e *Engine) Flush() {
	if pts := e.closed(); len(pts) > 0 && e.emit != nil {
		e.emit(pts...)
	}
}

func (e *Engine) closed() []*telemetryv1.MetricPoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now().UnixMilli()
	var out []*telemetryv1.MetricPoint
	for start, w := range e.windows {
		if w.end > now {
			continue
		}
		for s, vals := range w.vals {
			for k, v := range vals {
				parts := strings.Split(k, "\x00")
				lb := map[string]string{"project": s.project}
				if parts[0] != "" {
					lb["environment"] = parts[0]
				}
				for i, l := range s.labels {
					lb[l.name] = parts[i+1]
				}
				out = append(out, &telemetryv1.MetricPoint{Name: s.stored, Labels: lb, TimeMs: w.end, Value: v})
			}
		}
		delete(e.windows, start)
		e.emitted = max(e.emitted, w.end)
	}
	return out
}
