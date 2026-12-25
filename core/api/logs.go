package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/logmark"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Deployment, build, runtime and HTTP log lines per resource. The newest are
// kept in a ring in memory and sent live on resource.<id>.logs (ephemeral);
// every line is also shipped to the telemetry store (o/*), which answers for
// lines older than the ring (after a restart, or past logs.buffer.lines).
//
// A line's seq is the time it arrived in microseconds since the epoch, kept
// strictly increasing per resource, so seqs survive restarts and history read
// back from the store keeps them (stored as the kild.seq attribute).

var (
	setLogLines = config.NewInt("logs.buffer.lines", 2000,
		config.Desc("Log lines kept per resource", "Recent deploy and runtime log lines held in memory for each resource. Older lines are read from the telemetry store."),
		config.Range(0, 1_000_000), config.IsAdvanced())
	setLogBackfill = config.NewInt("logs.backfill.lines", 500,
		config.Desc("Log lines sent on subscribe", "How many recent lines a client gets when it opens a resource's logs."),
		config.Range(0, 100_000))
	setLogMarkers = config.NewEnum("logs.markers.scope", "all", []string{"all", "kild", "off"},
		config.Desc("Who can use log line markers", "A line that starts with a [kild:…] marker ([kild:red], [kild:step], [kild:estimated_wait:30], [kild:healthcheck:300], [kild:killed]) is drawn with it and the tag is taken out of the text. "+
			"all: any line, so apps can mark their own output. kild: only Kild's deploy lines and the build logs; a running app's marker stays visible as plain text, so it cannot pass for Kild. off: no line."))
)

type logRing struct {
	lines []*livev1.LogLine
	next  uint64
}

// logMeta is what a line carries besides its text, for the store.
type logMeta struct {
	level  string            // "" = detect
	attrs  map[string]string // structured fields
	labels map[string]string // extra record labels (project, replica)
	app    bool              // the workload's own output, not Kild's words about it (logs.markers.scope kild ignores its markers, and only it is read for errors)
	trace  string            // the line's trace and span ids ("" = read from the text: traceOf)
	span   string
	each   []logMeta // per line, one per text, instead of the above (a function's tagged output, D130)
}

type logBuffer struct {
	cfg *config.Resolver
	bus *events.Bus
	now func() time.Time

	// redact masks secrets before a line is kept, shown or stored (nil: none).
	redact func(resourceID, text string) string
	// capture sees the raw lines before redact (nil: none): superuser setups
	// keep the first line their regex matches, which redaction may mask (D77).
	capture func(resourceID, deploymentID, stream string, texts []string)
	// ship sends a kept line to the telemetry store (nil: memory only).
	ship func(resourceID string, l *livev1.LogLine, m logMeta)
	// errors looks for stack traces in kept lines, after redact (nil: none). It gets
	// what was printed in one go together. It must not block, nor change a line (ops_issues.go, D375).
	errors func(resourceID string, lines []*livev1.LogLine, m logMeta)
	// history reads stored lines with after < seq < before, newest kept, oldest first (nil: none).
	history func(ctx context.Context, resourceID string, after, before uint64, limit int, f *logFilter) []*livev1.LogLine

	mu  sync.Mutex
	res map[string]*logRing
}

func newLogBuffer(cfg *config.Resolver, bus *events.Bus) *logBuffer {
	return &logBuffer{cfg: cfg, bus: bus, now: time.Now, res: map[string]*logRing{}}
}

// append stores lines for a resource and publishes them live.
func (b *logBuffer) append(resourceID, deploymentID, stream string, texts ...string) {
	b.appendAt(resourceID, deploymentID, stream, time.Time{}, logMeta{}, texts...)
}

// appendAt is append with the time the source gave (zero: now) and store metadata.
func (b *logBuffer) appendAt(resourceID, deploymentID, stream string, at time.Time, m logMeta, texts ...string) {
	if len(texts) == 0 {
		return
	}
	now := b.now()
	if at.IsZero() {
		at = now
	}
	if b.capture != nil {
		b.capture(resourceID, deploymentID, stream, texts)
	}
	if b.redact != nil {
		for i, t := range texts {
			texts[i] = b.redact(resourceID, t)
		}
	}
	keep := setLogLines.Get(b.cfg, config.Instance)
	scope := setLogMarkers.Get(b.cfg, config.Instance)
	markers := scope == "all" || scope == "kild" && !m.app
	b.mu.Lock()
	r := b.res[resourceID]
	if r == nil {
		r = &logRing{}
		b.res[resourceID] = r
	}
	stderrLevel := config.UILogsStderrLevel.Get(b.cfg, config.Instance)
	out := make([]*livev1.LogLine, 0, len(texts))
	for i, t := range texts {
		lm := m
		if i < len(m.each) {
			lm = m.each[i]
		}
		level := normLevel(lm.level)
		r.next = max(uint64(now.UnixMicro()), r.next+1)
		l := &livev1.LogLine{Seq: r.next, TimeMs: at.UnixMilli(), Stream: stream, Text: t, DeploymentId: deploymentID, Level: level}
		if markers {
			l.Marker, l.Text = logmark.Parse(t)
		}
		if level == "" {
			l.Level = detectLevel(stream, l.Text, stderrLevel)
		}
		if l.TraceId, l.SpanId = lm.trace, lm.span; l.TraceId == "" {
			l.TraceId, l.SpanId = traceOf(t)
		}
		r.lines = append(r.lines, l)
		out = append(out, l)
	}
	if over := len(r.lines) - keep; over > 0 {
		r.lines = append(r.lines[:0:0], r.lines[over:]...)
	}
	b.mu.Unlock()
	for i, l := range out {
		lm := m
		if i < len(m.each) {
			lm = m.each[i]
		}
		if b.ship != nil {
			b.ship(resourceID, l, lm)
		}
	}
	if b.errors != nil {
		b.errors(resourceID, out, m)
	}
	b.bus.PublishEphemeral(domain.Event{Topic: domain.TopicResourceLogs(resourceID), Kind: "logs", SubjectID: resourceID, Time: now,
		Data: &livev1.LogLines{ResourceId: resourceID, Lines: out}})
}

// lines returns lines with seq > after that f matches (nil: all), at most
// limit (newest kept; 0: all kept), oldest first. Lines older than the ring
// come from the telemetry store when the ring alone has fewer than limit.
func (b *logBuffer) lines(ctx context.Context, resourceID string, after uint64, limit int, f *logFilter) []*livev1.LogLine {
	b.mu.Lock()
	var out []*livev1.LogLine
	oldest := uint64(math.MaxUint64)
	if r := b.res[resourceID]; r != nil {
		if len(r.lines) > 0 {
			oldest = r.lines[0].Seq
		}
		for _, l := range r.lines {
			if l.Seq > after && f.match(l) {
				out = append(out, l)
			}
		}
	}
	b.mu.Unlock()
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	if b.history != nil && (limit <= 0 || len(out) < limit) {
		before := oldest
		if f != nil && f.beforeSeq > 0 {
			before = min(before, f.beforeSeq)
		}
		if before > after+1 {
			want := 0
			if limit > 0 {
				want = limit - len(out)
			}
			if older := b.history(ctx, resourceID, after, before, want, f); len(older) > 0 {
				out = append(older, out...)
			}
		}
	}
	if out == nil {
		out = []*livev1.LogLine{}
	}
	return out
}

// newest is the time of the newest kept line of a deployment's stream (zero: none in memory).
func (b *logBuffer) newest(resourceID, deploymentID, stream string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.res[resourceID]; r != nil {
		for i := len(r.lines) - 1; i >= 0; i-- {
			if l := r.lines[i]; l.DeploymentId == deploymentID && l.Stream == stream {
				return time.UnixMilli(l.TimeMs)
			}
		}
	}
	return time.Time{}
}

// backfill answers the live hub's Backfill hook for resource.<id>.logs topics.
func (b *logBuffer) backfill(ctx context.Context, topic string, fromSeq uint64) []domain.Event {
	id, ok := strings.CutPrefix(topic, "resource.")
	if !ok {
		return nil
	}
	id, ok = strings.CutSuffix(id, ".logs")
	if !ok {
		return nil
	}
	ls := b.lines(ctx, id, fromSeq, setLogBackfill.Get(b.cfg, config.Instance), nil)
	if len(ls) == 0 {
		return nil
	}
	return []domain.Event{{Topic: topic, Kind: "logs", SubjectID: id, Time: time.Now(), Data: &livev1.LogLines{ResourceId: id, Lines: ls}}}
}

// ---- filters (q, regex, case, levels, since, until) ----
//
// The web log view applies the same rules client-side (web/src/logs/filter.ts);
// both are tested against testdata/log-levels.json so their levels agree.

// Log levels, most severe first. A line always has exactly one.
var logLevels = []string{"error", "warn", "info", "debug"}

var (
	reTraceJSON    = regexp.MustCompile(`"(?:trace_id|traceId|trace\.id|traceid)"\s*:\s*"([0-9a-fA-F]{32})"`)
	reSpanJSON     = regexp.MustCompile(`"(?:span_id|spanId|span\.id|spanid)"\s*:\s*"([0-9a-fA-F]{16})"`)
	reLevelJSON    = regexp.MustCompile(`"(?:level|lvl|severity|log\.level)"\s*:\s*(?:"([A-Za-z]+)"|(\d+))`)
	reLevelLogfmt  = regexp.MustCompile(`(?:^|\s)(?:level|lvl|severity)=["']?([A-Za-z]+)`)
	reLevelExcept  = regexp.MustCompile(`^\s*(?:panic:|Traceback \(most recent call last\)|\w*(?:Error|Exception):)`)
	reLevelUpper   = regexp.MustCompile(`\b(FATAL|PANIC|CRITICAL|CRIT|EMERG|ALERT|SEVERE|ERROR|ERR|WARNING|WARN|INFO|NOTICE|DEBUG|TRACE|VERBOSE|DBG)\b`)
	reLevelDelimit = regexp.MustCompile(`(?i)(?:^|[\s\[(<|])(fatal|panic|error|err|warning|warn|info|notice|debug|trace)(?:[\]):>|]|:\s|:$)`)
)

// normLevel maps a level word to one of logLevels ("" when unknown).
func normLevel(w string) string {
	switch strings.ToLower(w) {
	case "fatal", "panic", "critical", "crit", "emerg", "emergency", "alert", "severe", "error", "err", "e":
		return "error"
	case "warn", "warning", "w":
		return "warn"
	case "info", "information", "informational", "notice", "i":
		return "info"
	case "debug", "trace", "verbose", "dbg", "d", "t":
		return "debug"
	}
	return ""
}

// lineLevel is the level the line carries (the source's, or detected when kept),
// else detected now: lines from a store that records none.
// traceOf finds the trace and span ids a structured (JSON) log line carries,
// as OpenTelemetry log correlation and most JSON loggers write them.
func traceOf(text string) (traceID, spanID string) {
	if !strings.Contains(text, "race") {
		return "", ""
	}
	if m := reTraceJSON.FindStringSubmatch(text); m != nil {
		traceID = strings.ToLower(m[1])
		if s := reSpanJSON.FindStringSubmatch(text); s != nil {
			spanID = strings.ToLower(s[1])
		}
	}
	return traceID, spanID
}

func lineLevel(l *livev1.LogLine, stderrLevel string) string {
	if l.Level != "" {
		return l.Level
	}
	return detectLevel(l.Stream, l.Text, stderrLevel)
}

// detectLevel finds a line's level: a JSON or logfmt level field, then an
// exception or panic, then a level word (ERROR, [warn], info:), else stderr
// counts as stderrLevel and everything else as info.
func detectLevel(stream, text, stderrLevel string) string {
	if m := reLevelJSON.FindStringSubmatch(text); m != nil {
		if m[1] != "" {
			if l := normLevel(m[1]); l != "" {
				return l
			}
		} else if n, err := strconv.Atoi(m[2]); err == nil { // pino and bunyan count from 10 to 60
			if n >= 100 { // Monolog: 100 debug, 200 info, 250 notice, 300 warning, 400 error and up
				n = n/10 + 10
			}
			switch {
			case n >= 50:
				return "error"
			case n >= 40:
				return "warn"
			case n >= 30:
				return "info"
			default:
				return "debug"
			}
		}
	}
	if m := reLevelLogfmt.FindStringSubmatch(text); m != nil {
		if l := normLevel(m[1]); l != "" {
			return l
		}
	}
	if reLevelExcept.MatchString(text) {
		return "error"
	}
	if m := reLevelUpper.FindStringSubmatch(text); m != nil {
		return normLevel(m[1])
	}
	if m := reLevelDelimit.FindStringSubmatch(text); m != nil {
		return normLevel(m[1])
	}
	if stream == "stderr" {
		if l := normLevel(stderrLevel); l != "" {
			return l
		}
		return "error"
	}
	return "info"
}

// logFilter selects lines. The zero value matches everything.
type logFilter struct {
	re           *regexp.Regexp // q compiled (literal unless regex); nil: no text filter
	levels       map[string]bool
	since, until time.Time // since inclusive, until exclusive; zero: open
	deploymentID string
	streams      map[string]bool
	beforeSeq    uint64
	stderrLevel  string
}

// LogFilterQuery is the query string shared by the logs list and stream.
type LogFilterQuery struct {
	Q            string   `query:"q" doc:"Only lines containing this text (or matching it, with regex)."`
	Regex        bool     `query:"regex" doc:"Treat q as a regular expression (RE2 syntax: no backreferences or lookaround)."`
	Case         bool     `query:"case" doc:"Match q case-sensitively. Default: case-insensitive."`
	Levels       []string `query:"levels" doc:"Only these levels (repeat or comma-separate): error, warn, info, debug. A line's level comes from a JSON or logfmt level field, else from words like ERROR or [warn], else stderr counts as error (ui.logs.stderr_level) and the rest as info."`
	Since        string   `query:"since" doc:"Only lines at or after this time: RFC 3339, or milliseconds since the epoch."`
	Until        string   `query:"until" doc:"Only lines before this time: RFC 3339, or milliseconds since the epoch."`
	DeploymentID string   `query:"deploymentId" doc:"Only lines of this deployment."`
	Streams      []string `query:"streams" doc:"Only these streams (repeat or comma-separate): stdout, stderr, build, system, http (router access logs)."`
}

// parseLogTime reads RFC 3339 or epoch milliseconds; "" is the zero time.
func parseLogTime(name, v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.UnixMilli(ms), nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, problem(http.StatusUnprocessableEntity, "invalid_time", "Invalid time", fmt.Sprintf("%s must be RFC 3339 (2026-12-13T10:00:00Z) or milliseconds since the epoch.", name))
	}
	return t, nil
}

// filter validates the query; errors are problems ready to return.
func (in *LogFilterQuery) filter(cfg *config.Resolver) (*logFilter, error) {
	f := &logFilter{deploymentID: in.DeploymentID, stderrLevel: config.UILogsStderrLevel.Get(cfg, config.Instance)}
	if in.Q != "" {
		pat := in.Q
		if !in.Regex {
			pat = regexp.QuoteMeta(pat)
		}
		if !in.Case {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, problem(http.StatusUnprocessableEntity, "invalid_regex", "Invalid regular expression", err.Error())
		}
		f.re = re
	}
	for _, l := range splitList(in.Levels) {
		n := normLevel(l)
		if n == "" {
			return nil, problem(http.StatusUnprocessableEntity, "invalid_level", "Unknown level", fmt.Sprintf("%q is not a level; use %s.", l, strings.Join(logLevels, ", ")))
		}
		if f.levels == nil {
			f.levels = map[string]bool{}
		}
		f.levels[n] = true
	}
	for _, s := range splitList(in.Streams) {
		if f.streams == nil {
			f.streams = map[string]bool{}
		}
		f.streams[s] = true
	}
	var err error
	if f.since, err = parseLogTime("since", in.Since); err != nil {
		return nil, err
	}
	if f.until, err = parseLogTime("until", in.Until); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *logFilter) match(l *livev1.LogLine) bool {
	if f == nil {
		return true
	}
	if f.beforeSeq > 0 && l.Seq >= f.beforeSeq {
		return false
	}
	if f.deploymentID != "" && l.DeploymentId != f.deploymentID {
		return false
	}
	if f.streams != nil && !f.streams[l.Stream] {
		return false
	}
	if !f.since.IsZero() && l.TimeMs < f.since.UnixMilli() {
		return false
	}
	if !f.until.IsZero() && l.TimeMs >= f.until.UnixMilli() {
		return false
	}
	if f.levels != nil && !f.levels[lineLevel(l, f.stderrLevel)] {
		return false
	}
	return f.re == nil || f.re.MatchString(l.Text)
}
