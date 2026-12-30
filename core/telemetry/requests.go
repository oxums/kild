package telemetry

import (
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Request metrics (D155): every router access line (stream=http) is also
// counted here, before rate limiting, into per-interval request counts and
// latency buckets per service that go to the metrics store. They keep request
// charts and queries working for as long as metrics are kept, past raw log
// retention. Names and labels are core/telemetry/ql's preagg.go contract.
const (
	MetricRequests = "kild_http_requests"           // {project, environment, service, status_class, method}: requests in the interval
	MetricDuration = "kild_http_duration_ms_bucket" // {project, environment, service, status_class, vmrange}: requests whose total duration fell in "lo...hi" ms
	// Both also carry preview="true" on requests to a deployment preview (D310), and no
	// preview label otherwise, so series written before it read as live traffic.
)

var (
	setReqEnabled = config.NewBool("telemetry.requests.enabled", true,
		config.Desc("Request metrics", "Count every routed request into per-interval request and latency metrics per service, kept in the metrics store as long as metrics are. Request charts and queries over long ranges read them when raw access logs are gone."))
	setReqInterval = config.NewDuration("telemetry.requests.interval", time.Minute,
		config.Desc("Request metrics interval", "Length of one request-metrics point. Shorter is finer but stores more points."),
		config.UnitOf("ms"), config.Range(10_000, 3_600_000), config.IsAdvanced())
	setReqBuckets = config.NewString("telemetry.requests.buckets", "5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000",
		config.Desc("Request latency buckets", "Upper bounds in milliseconds of the latency buckets request metrics count into, ascending and comma-separated; a last bucket holds everything slower. Percentiles over long ranges are estimated within these."),
		config.IsAdvanced())
)

// RequestMetricsOn says whether request metrics are being written, so
// queries may read them.
func RequestMetricsOn(cfg *config.Resolver) bool { return setReqEnabled.Get(cfg, config.Instance) }

// requestMethods are kept as is; any other method is counted as "other" so
// odd clients cannot grow the label set.
var requestMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true, "CONNECT": true, "TRACE": true}

type reqKey struct {
	project, environment, service, class, extra string
	preview                                     bool
}

type reqWindow struct {
	counts map[reqKey]float64 // extra: method
	hist   map[reqKey]float64 // extra: vmrange
}

// requests aggregates access lines. Guarded by Pipeline.mu.
type requests struct {
	windows map[int64]*reqWindow // by interval start
	emitted int64                // intervals before this are sent
	spec    string               // buckets setting the bounds came from
	bounds  []float64
	names   []string // vmrange of each bucket, the last open-ended
}

func statusClass(s string) string {
	n, err := strconv.Atoi(s)
	if err != nil || n < 100 || n > 599 {
		return "other"
	}
	return strconv.Itoa(n/100) + "xx"
}

// parseBuckets reads the bounds setting; a bad one falls back to the default.
func parseBuckets(spec string) []float64 {
	var out []float64
	for _, f := range strings.Split(spec, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil || v <= 0 || len(out) > 0 && v <= out[len(out)-1] {
			if def := setReqBuckets.Default.(string); spec != def {
				return parseBuckets(def)
			}
			return nil
		}
		out = append(out, v)
	}
	return out
}

func (rq *requests) setBounds(spec string) {
	if spec == rq.spec && rq.bounds != nil {
		return
	}
	rq.spec, rq.bounds = spec, parseBuckets(spec)
	rq.names = rq.names[:0]
	lo := 0.0
	for _, b := range rq.bounds {
		rq.names = append(rq.names, fmtBound(lo)+"..."+fmtBound(b))
		lo = b
	}
	rq.names = append(rq.names, fmtBound(lo)+"...+Inf")
}

func fmtBound(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// IsConnection reports whether an access line is about a connection and no HTTP
// request: one through a TCP address, or what the router says about a TCP or UDP
// port ("nothing listens there"), where the path holds the message.
func IsConnection(r *telemetryv1.LogRecord) bool {
	m := r.Attributes["method"]
	return r.Attributes["gate"] == GateTCP || m == "TCP" || m == "UDP"
}

// observe counts one access line. Callers hold p.mu.
func (p *Pipeline) observe(r *telemetryv1.LogRecord) {
	if r.Labels[KeyStream] != "http" || IsConnection(r) || !setReqEnabled.Get(p.cfg, config.Instance) {
		return
	}
	rq := &p.req
	rq.setBounds(setReqBuckets.Get(p.cfg, config.Instance))
	iv := setReqInterval.Get(p.cfg, config.Instance).Milliseconds()
	start := r.TimeMs / iv * iv
	if start < rq.emitted { // late: its interval is sent, so it counts in the current one
		start = p.now().UnixMilli() / iv * iv
	}
	if rq.windows == nil {
		rq.windows = map[int64]*reqWindow{}
	}
	w := rq.windows[start]
	if w == nil {
		w = &reqWindow{counts: map[reqKey]float64{}, hist: map[reqKey]float64{}}
		rq.windows[start] = w
	}
	k := reqKey{project: r.Labels[KeyProject], environment: r.Labels[KeyEnvironment], service: r.Labels[KeyService], class: statusClass(r.Attributes["status"]),
		preview: r.Attributes[AttrPreview] == "true"}
	m := strings.ToUpper(r.Attributes["method"])
	if !requestMethods[m] {
		m = "other"
	}
	mk := k
	mk.extra = m
	w.counts[mk]++
	if d, err := strconv.ParseFloat(r.Attributes["duration_ms"], 64); err == nil {
		i := 0
		for i < len(rq.bounds) && d > rq.bounds[i] {
			i++
		}
		hk := k
		hk.extra = rq.names[i]
		w.hist[hk]++
	}
}

// closedRequests takes the points of every interval that has ended (all of
// them when final). Points are stamped at the interval's end, so a store
// window (t-step, t] holds the interval [t-step, t).
func (p *Pipeline) closedRequests(final bool) []*telemetryv1.MetricPoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	rq := &p.req
	iv := setReqInterval.Get(p.cfg, config.Instance).Milliseconds()
	now := p.now().UnixMilli()
	var out []*telemetryv1.MetricPoint
	for start, w := range rq.windows {
		end := start + iv
		if end > now && !final {
			continue
		}
		pt := func(name string, k reqKey, extraKey string, v float64) {
			lb := map[string]string{KeyService: k.service, "status_class": k.class, extraKey: k.extra}
			if k.project != "" {
				lb[KeyProject] = k.project
			}
			if k.environment != "" {
				lb[KeyEnvironment] = k.environment
			}
			if k.preview {
				lb[AttrPreview] = "true"
			}
			out = append(out, &telemetryv1.MetricPoint{Name: name, Labels: lb, TimeMs: end, Value: v})
		}
		for k, v := range w.counts {
			pt(MetricRequests, k, "method", v)
		}
		for k, v := range w.hist {
			pt(MetricDuration, k, "vmrange", v)
		}
		delete(rq.windows, start)
		rq.emitted = max(rq.emitted, end)
	}
	return out
}

// flushRequests queues the ended intervals' points.
func (p *Pipeline) flushRequests(final bool) {
	if pts := p.closedRequests(final); len(pts) > 0 {
		p.Metrics(pts...)
	}
}
