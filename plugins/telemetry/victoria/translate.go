package victoria

import (
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/telemetry/query"
)

// attrPrefix marks a LogRecord attribute stored as a VictoriaLogs field.
const attrPrefix = "attr."

// logsQL translates a Kild filter to LogsQL (docs.victoriametrics.com/victorialogs/logsql):
//
//	service=api      → "service":="api"            exact field match
//	service!=api     → !"service":="api"
//	@user_id=42      → "attr.user_id":="42"
//	level>=warn      → "level":in("warn","warning","error","fatal")
//	timeout / "a b"  → _msg:~"(?i)timeout"          case-insensitive substring, like o/fake
func logsQL(f *query.Filter) string {
	var parts []string
	for _, t := range f.Terms {
		switch t.Op {
		case "":
			parts = append(parts, `_msg:~`+strconv.Quote("(?i)"+regexp.QuoteMeta(t.Value)))
		case ">=":
			min := query.Levels[strings.ToLower(t.Value)]
			var in []string
			for name, rank := range query.Levels {
				if rank >= min {
					in = append(in, strconv.Quote(name))
				}
			}
			sort.Strings(in)
			parts = append(parts, `"level":in(`+strings.Join(in, ",")+`)`)
		default:
			key := t.Key
			if t.Attr {
				key = attrPrefix + key
			}
			p := strconv.Quote(key) + ":=" + strconv.Quote(t.Value)
			if t.Op == "!=" {
				p = "!" + p
			}
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "*"
	}
	return strings.Join(parts, " ")
}

var reMetricName = regexp.MustCompile(`[^a-zA-Z0-9_:]`)

// metricName makes a name valid for VictoriaMetrics (Prometheus naming), the
// same way at ingest and query time.
func metricName(n string) string {
	n = reMetricName.ReplaceAllString(n, "_")
	if n != "" && n[0] >= '0' && n[0] <= '9' {
		n = "_" + n
	}
	return n
}

var reLabelName = regexp.MustCompile(`[^a-zA-Z0-9_]`)

func labelName(n string) string {
	n = reLabelName.ReplaceAllString(n, "_")
	if n != "" && n[0] >= '0' && n[0] <= '9' {
		n = "_" + n
	}
	return n
}

// metricsQL translates "name label=value label!=value" to name{label="value",label!="value"}.
func metricsQL(f *query.Filter) (string, error) {
	name, terms := f.Metric()
	if name == "" {
		return "", errors.New("query needs a metric name first, like: cpu service=api")
	}
	var sel []string
	for _, t := range terms {
		switch {
		case t.Op == "":
			return "", errors.New("only one bare word (the metric name) is allowed in a metrics query; " + strconv.Quote(t.Value) + " is extra")
		case t.Attr:
			return "", errors.New("metrics have labels, not attributes: use " + t.Key + t.Op + t.Value + " without @")
		case t.Op == ">=":
			return "", errors.New(">= is for log levels; metrics queries take label=value and label!=value")
		}
		sel = append(sel, labelName(t.Key)+t.Op+strconv.Quote(t.Value))
	}
	return metricName(name) + "{" + strings.Join(sel, ",") + "}", nil
}
