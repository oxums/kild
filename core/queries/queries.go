// Package queries is saved queries and log-based metrics (D213, D279 to
// D282). A saved query is a record (query.saved) shared with only its
// owner, a project or a workspace; dashboards, monitors and release
// analyses refer to it by id. A log-based metric (query.metric) is the
// per-line part of a logs or http query, counted as lines reach the
// telemetry pipeline (Engine) into kild_log_<name> points per interval.
// Saved text is only text: it always runs with the viewer's permissions.
package queries

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/telemetry/ql"
)

// Flag turns saved queries and log-based metrics on or off (flags.queries).
var Flag = flags.Define("queries", true, flags.Beta, "Saved queries and log-based metrics",
	"Queries saved on the server and shared with a project or workspace, pinned to dashboards and monitors; metrics counted from log lines as they arrive.")

const group = "Saved queries and log-based metrics"

var scoped = config.In(config.ScopeInstance, config.ScopeProject)

// Settings (docs/30-p3b-build.md, queries).
var (
	SetSavedMax = config.NewInt("queries.saved.max", 500, config.GroupOf(group), config.Range(1, 100_000),
		config.Desc("Saved queries per owner", "Most saved queries one person keeps for themselves, and most one project or workspace shares."))
	SetTextMax = config.NewInt("queries.text.max_bytes", 16<<10, config.GroupOf(group), config.UnitOf("B"), config.Range(256, 1<<20), config.IsAdvanced(),
		config.Desc("Saved query length", "Longest saved query text, in bytes."))
	SetMetricsMax = config.NewInt("queries.metrics.max", 20, scoped, config.GroupOf(group), config.Range(0, 1000),
		config.Desc("Log-based metrics per project", "Most log-based metrics one project has. Each is checked against every line of its project as it arrives."))
	SetMaxLabels = config.NewInt("queries.metrics.max_labels", 3, scoped, config.GroupOf(group), config.Range(0, 10),
		config.Desc("Labels per log-based metric", "Most labels one log-based metric splits its series by (environment is always one more)."))
	SetMaxSeries = config.NewInt("queries.metrics.max_series", 100, scoped, config.GroupOf(group), config.Range(1, 100_000),
		config.Desc("Series per log-based metric", "Most label combinations one log-based metric keeps; lines with new ones are counted under (other) and the metric is marked capped."))
	SetInterval = config.NewDuration("queries.metrics.interval", time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(10_000, 3_600_000), config.IsAdvanced(),
		config.Desc("Log-based metric interval", "Length of one point of a log-based metric. A restart loses the interval in progress."))
	SetLabelBytes = config.NewInt("queries.metrics.label_max_bytes", 128, scoped, config.GroupOf(group), config.UnitOf("B"), config.Range(8, 4096), config.IsAdvanced(),
		config.Desc("Label value length", "Longer label values of a log-based metric are cut to this many bytes."))
	SetPreviewRange = config.NewDuration("queries.metrics.preview_range", time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced(),
		config.Desc("Preview range", "How far back the preview of a new log-based metric reads the logs. It stores nothing: a metric counts from its creation."))
	SetChangesKept = config.NewInt("queries.metrics.changes_kept", 20, config.GroupOf(group), config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Edits remembered", "Edits of a log-based metric kept to mark on its chart."))
)

// Record kinds.
const (
	KindSaved  = "query.saved"  // scope user (private), project or workspace
	KindMetric = "query.metric" // scope project
)

// Sharing.
const (
	SharePrivate   = "private"
	ShareProject   = "project"
	ShareWorkspace = "workspace"
)

// SavedQuery is a saved query.
type SavedQuery struct {
	ID          string    `json:"id" readOnly:"true"`
	Name        string    `json:"name" minLength:"1" maxLength:"120"`
	Description string    `json:"description,omitempty" maxLength:"1000"`
	Query       string    `json:"query" minLength:"1" doc:"A query in kQL, Kild's query language. It may hold several graphs (metric cpu ; metric memory)."`
	Share       string    `json:"share" enum:"private,project,workspace" doc:"private: only its owner. project: everyone who can read the project. workspace: every member of the workspace, in each of its projects."`
	ProjectID   string    `json:"projectId" doc:"The project it was saved in: the one it is shared with when share is project."`
	WorkspaceID string    `json:"workspaceId" readOnly:"true"`
	Environment string    `json:"environment,omitempty" doc:"The environment it was saved with (empty: all). Opening it selects that environment if the viewer can see it."`
	Range       string    `json:"range,omitempty" enum:"15m,1h,6h,24h,7d,30d," doc:"The range it was saved with."`
	OwnerID     string    `json:"ownerId" readOnly:"true"`
	CreatedAt   time.Time `json:"createdAt" readOnly:"true"`
	UpdatedAt   time.Time `json:"updatedAt" readOnly:"true"`
}

// RecordScope is where the record lives: the owner, the project or the workspace.
func (q *SavedQuery) RecordScope() (scope, id string) {
	switch q.Share {
	case ShareProject:
		return "project", q.ProjectID
	case ShareWorkspace:
		return "workspace", q.WorkspaceID
	}
	return "user", q.OwnerID
}

// Problem is a refused input: what, why and how to fix it.
type Problem struct{ What, Why, Fix string }

func (p *Problem) Error() string { return p.What + ": " + p.Why + ". " + p.Fix }

func bad(what, why, fix string, a ...any) *Problem {
	return &Problem{What: what, Why: fmt.Sprintf(why, a...), Fix: fix}
}

// CheckSaved checks a saved query's own fields (the query's language is
// checked by the caller, which knows the project's services).
func CheckSaved(q *SavedQuery, textMax int) error {
	q.Name = strings.TrimSpace(q.Name)
	q.Query = strings.TrimSpace(q.Query)
	switch {
	case q.Name == "":
		return bad("The name is empty", "a saved query is listed and found by its name", "Give it a short name, like Checkout errors.")
	case utf8.RuneCountInString(q.Name) > 120:
		return bad("The name is too long", "names are at most 120 characters", "Shorten it; put details in the description.")
	case q.Query == "":
		return bad("The query is empty", "there is nothing to save", "Write a query first, like logs{level=error}.")
	case len(q.Query) > textMax:
		return bad("The query is too long", "it is %d bytes and saved queries are at most %d (setting queries.text.max_bytes)", "Shorten it, or raise queries.text.max_bytes.", len(q.Query), textMax)
	}
	switch q.Share {
	case "":
		q.Share = SharePrivate
	case SharePrivate, ShareProject, ShareWorkspace:
	default:
		return bad("Unknown sharing", "%q is not private, project or workspace", "Use private (only you), project or workspace.", q.Share)
	}
	return nil
}

// LogMetric is a log-based metric.
type LogMetric struct {
	ID          string            `json:"id" readOnly:"true"`
	ProjectID   string            `json:"projectId" readOnly:"true"`
	Name        string            `json:"name" pattern:"^[a-z][a-z0-9_]{0,62}$" doc:"Stored as kild_log_<name>: query it with metric kild_log_<name>."`
	Description string            `json:"description,omitempty" maxLength:"1000"`
	Query       string            `json:"query" minLength:"1" doc:"logs{…} or http{…}: a source and a filter, judged one line at a time. No rollup or stages."`
	Field       string            `json:"field,omitempty" doc:"Empty: count matching lines. Otherwise sum this numeric field per interval (total_duration, @amount); lines where it is missing or not a number are skipped and counted as invalid."`
	Labels      []string          `json:"labels" doc:"Fields to split series by (service, level, @tier). environment is always a label too."`
	SavedQuery  string            `json:"savedQuery,omitempty" doc:"The saved query it was made from, if any (informational)."`
	Changes     []LogMetricChange `json:"changes" readOnly:"true" doc:"Edits, oldest first: charts mark them."`
	CreatedBy   string            `json:"createdBy" readOnly:"true"`
	CreatedAt   time.Time         `json:"createdAt" readOnly:"true"`
	UpdatedAt   time.Time         `json:"updatedAt" readOnly:"true"`
}

// LogMetricChange is one edit of a metric.
type LogMetricChange struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"`
	What string    `json:"what"`
}

// Stored is the metric's name in the metrics store.
func (m *LogMetric) Stored() string { return ql.LogMetricPrefix + m.Name }

var reName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// CheckMetricName refuses a name that is malformed or shadows a built-in
// metric (TestMetricNameReserved).
func CheckMetricName(name string) error {
	switch {
	case !reName.MatchString(name):
		return bad("The name is not valid", "%q is not 1 to 63 lower-case letters, digits and _, starting with a letter", "Use a name like checkout_errors.", name)
	case strings.HasPrefix(name, "kild_") || ql.Builtin(name) || ql.Builtin(ql.LogMetricPrefix+name):
		return bad("The name is taken", "%s is a built-in metric name, so charts and alerts could not tell the two apart", "Pick another name, like app_"+name+".", name)
	}
	return nil
}

// Diff says in words what changed between two definitions ("" when nothing that counts did).
func Diff(old, now *LogMetric) string {
	var parts []string
	if old.Query != now.Query {
		parts = append(parts, "filter changed")
	}
	if old.Field != now.Field {
		parts = append(parts, map[bool]string{true: "now counts lines", false: "now sums " + now.Field}[now.Field == ""])
	}
	if strings.Join(old.Labels, ",") != strings.Join(now.Labels, ",") {
		parts = append(parts, "labels: "+orNone(strings.Join(now.Labels, ", ")))
	}
	return strings.Join(parts, "; ")
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
