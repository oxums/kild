package api

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/events"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// Deployment and runtime log lines per resource, kept in a ring in memory and
// sent live on resource.<id>.logs (ephemeral; each line has its own per-resource seq).
//
// shortcut: P0 logs come from the fake pipeline and live only in memory; the
// telemetry component's log store replaces this ring in P1.

var (
	setLogLines = config.NewInt("logs.buffer.lines", 2000,
		config.Desc("Log lines kept per resource", "Recent deploy and runtime log lines held in memory for each resource."),
		config.Range(0, 1_000_000), config.IsAdvanced())
	setLogBackfill = config.NewInt("logs.backfill.lines", 500,
		config.Desc("Log lines sent on subscribe", "How many recent lines a client gets when it opens a resource's logs."),
		config.Range(0, 100_000))
)

type logRing struct {
	lines []*livev1.LogLine
	next  uint64
}

type logBuffer struct {
	cfg *config.Resolver
	bus *events.Bus

	mu  sync.Mutex
	res map[string]*logRing
}

func newLogBuffer(cfg *config.Resolver, bus *events.Bus) *logBuffer {
	return &logBuffer{cfg: cfg, bus: bus, res: map[string]*logRing{}}
}

// append stores lines for a resource and publishes them live.
func (b *logBuffer) append(resourceID, deploymentID, stream string, texts ...string) {
	if len(texts) == 0 {
		return
	}
	now := time.Now()
	max := setLogLines.Get(b.cfg, config.Instance)
	b.mu.Lock()
	r := b.res[resourceID]
	if r == nil {
		r = &logRing{}
		b.res[resourceID] = r
	}
	out := make([]*livev1.LogLine, 0, len(texts))
	for _, t := range texts {
		r.next++
		l := &livev1.LogLine{Seq: r.next, TimeMs: now.UnixMilli(), Stream: stream, Text: t, DeploymentId: deploymentID}
		r.lines = append(r.lines, l)
		out = append(out, l)
	}
	if over := len(r.lines) - max; over > 0 {
		r.lines = append(r.lines[:0:0], r.lines[over:]...)
	}
	b.mu.Unlock()
	b.bus.PublishEphemeral(domain.Event{Topic: domain.TopicResourceLogs(resourceID), Kind: "logs", SubjectID: resourceID, Time: now,
		Data: &livev1.LogLines{ResourceId: resourceID, Lines: out}})
}

// lines returns lines with seq > after that f matches (nil: all), at most
// limit (newest kept), oldest first.
func (b *logBuffer) lines(resourceID string, after uint64, limit int, f *logFilter) []*livev1.LogLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.res[resourceID]
	if r == nil {
		return []*livev1.LogLine{}
	}
	var out []*livev1.LogLine
	for _, l := range r.lines {
		if l.Seq > after && f.match(l) {
			out = append(out, l)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	if out == nil {
		out = []*livev1.LogLine{}
	}
	return out
}

// backfill answers the live hub's Backfill hook for resource.<id>.logs topics.
func (b *logBuffer) backfill(topic string, fromSeq uint64) []domain.Event {
	id, ok := strings.CutPrefix(topic, "resource.")
	if !ok {
		return nil
	}
	id, ok = strings.CutSuffix(id, ".logs")
	if !ok {
		return nil
	}
	ls := b.lines(id, fromSeq, setLogBackfill.Get(b.cfg, config.Instance), nil)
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

// detectLevel finds a line's level: a JSON or logfmt level field, then an
// exception or panic, then a level word (ERROR, [warn], info:), else stderr
// counts as stderrLevel and everything else as info.
func detectLevel(stream, text, stderrLevel string) string {
	if m := reLevelJSON.FindStringSubmatch(text); m != nil {
		if m[1] != "" {
			if l := normLevel(m[1]); l != "" {
				return l
			}
		} else if n, err := strconv.Atoi(m[2]); err == nil { // pino / bunyan numbers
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
	Streams      []string `query:"streams" doc:"Only these streams (repeat or comma-separate): stdout, stderr, build, system."`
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
	if f.levels != nil && !f.levels[detectLevel(l.Stream, l.Text, f.stderrLevel)] {
		return false
	}
	return f.re == nil || f.re.MatchString(l.Text)
}
