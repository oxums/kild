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
//	@path=/api/*     → "attr.path":~"^/api/.*$"   wildcards become anchored regexps
//	@host=~*.EX.com  → "attr.host":~"(?i)^.*\.ex\.com$"
//	@status>=500     → "attr.status":>=500          range comparison
//	@code=* / !=*    → "attr.code":* / "attr.code":""
//	level>=warn      → "level":in("warn","warning","error","fatal")
//	timeout / "a b"  → _msg:~"(?i)timeout"          case-insensitive substring, like o/fake
//	a OR b, (a b), -a → (a or b), (a b), !a
func logsQL(f *query.Filter) string {
	if len(f.Terms) == 0 {
		return "*"
	}
	return logsTerms(f.Terms)
}

func logsTerms(ts []query.Term) string {
	parts := make([]string, 0, len(ts))
	for _, t := range ts {
		parts = append(parts, logsTerm(t))
	}
	return strings.Join(parts, " ")
}

func logsTerm(t query.Term) string {
	var p string
	key := t.Key
	if t.Attr {
		key = attrPrefix + key
	}
	k := strconv.Quote(key)
	switch {
	case t.Op == "":
		p = `_msg:~` + strconv.Quote("(?i)"+regexp.QuoteMeta(t.Value))
	case t.Op == "or":
		alts := make([]string, 0, len(t.Any))
		for _, a := range t.Any {
			alts = append(alts, "("+logsTerms(a.Terms)+")")
		}
		p = "(" + strings.Join(alts, " or ") + ")"
	case t.Op == "and":
		p = "(" + logsTerms(t.Any[0].Terms) + ")"
	case !t.Attr && t.Key == "level" && query.Numeric(t.Op):
		p = `"level":in(` + strings.Join(levelsWhere(t.Op, t.Value), ",") + `)`
	case query.Numeric(t.Op):
		p = k + ":" + t.Op + t.Value
	case t.Op == "=*":
		p = k + ":*"
	case t.Op == "!=*":
		p = k + `:""`
	default:
		p = k + globQL(t.Value, t.Op == "=~" || t.Op == "!~" || !t.Attr && t.Key == "level")
		if (t.Op == "!=" || t.Op == "!~") != t.Not {
			p = "!" + p
		}
		return p
	}
	if t.Not {
		p = "!" + p
	}
	return p
}

// globQL is a field filter for a wildcard value: exact, or an anchored regexp.
func globQL(v string, fold bool) string {
	parts, star := query.GlobParts(v)
	if !star && !fold {
		return ":=" + strconv.Quote(parts[0])
	}
	for i, x := range parts {
		parts[i] = regexp.QuoteMeta(x)
	}
	re := "^" + strings.Join(parts, ".*") + "$"
	if fold {
		re = "(?i)" + re
	}
	return ":~" + strconv.Quote(re)
}

// levelsWhere lists the level names a severity comparison keeps.
func levelsWhere(op, v string) []string {
	ref := query.Levels[strings.ToLower(v)]
	var in []string
	for name, rank := range query.Levels {
		if op == ">=" && rank >= ref || op == ">" && rank > ref || op == "<=" && rank <= ref || op == "<" && rank < ref {
			in = append(in, strconv.Quote(name))
		}
	}
	sort.Strings(in)
	return in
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

// globRE is a value with wildcards as a regular expression. MetricsQL anchors those by itself.
func globRE(v string) string {
	parts, _ := query.GlobParts(v)
	for i, x := range parts {
		parts[i] = regexp.QuoteMeta(x)
	}
	return strings.Join(parts, ".*")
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
// Wildcards become regexps (=~"api-.*"); =~ and !~ match case-insensitively;
// label=* and label!=* test presence. OR, groups and number comparisons are refused.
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
		case t.OneLabel():
			op, any := "=~", make([]string, len(t.Any))
			for i, f := range t.Any {
				any[i] = globRE(f.Terms[0].Value)
			}
			if t.Not {
				op = "!~"
			}
			sel = append(sel, labelName(t.Any[0].Terms[0].Key)+op+strconv.Quote(strings.Join(any, "|")))
			continue
		case t.Op == "or" || t.Op == "and":
			return "", errors.New("in a metric filter OR takes values of one label, like (service=api OR service=web): split others into two queries")
		case query.Numeric(t.Op):
			return "", errors.New(t.Op + " is for log fields and levels; metrics queries take label=value, label!=value and wildcards")
		}
		l := labelName(t.Key)
		neg := (t.Op == "!=" || t.Op == "!~" || t.Op == "!=*") != t.Not
		switch t.Op {
		case "=*", "!=*":
			op := "!="
			if neg {
				op = "="
			}
			sel = append(sel, l+op+`""`)
			continue
		}
		parts, star := query.GlobParts(t.Value)
		fold := t.Op == "=~" || t.Op == "!~"
		if !star && !fold {
			op := "="
			if neg {
				op = "!="
			}
			sel = append(sel, l+op+strconv.Quote(parts[0]))
			continue
		}
		re := globRE(t.Value)
		if fold {
			re = "(?i)" + re
		}
		op := "=~"
		if neg {
			op = "!~"
		}
		sel = append(sel, l+op+strconv.Quote(re))
	}
	return metricName(name) + "{" + strings.Join(sel, ",") + "}", nil
}
