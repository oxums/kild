package assistant

// Mentions (D453): a thing of Kild the user points at in a message. The text
// holds "@name"; which thing that is travels beside it, with ids, as Slack's
// <@U123> and Notion's mention objects do: two services may have the same
// name, and a name may change. Whoever sends one only names it: the API looks
// it up with the rights of the person who asks (core/api/ops_assistant_mentions.go),
// so a mention gives no rights and never carries content.

import (
	"encoding/json"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

var (
	SetMentionsMax = config.NewInt("assistant.mentions.max", 20, config.Range(1, 200), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Mentions per message", "Most things one message to the assistant can mention with @."))
	SetMentionsChars = config.NewInt("assistant.mentions.max_chars", 1500, config.Range(100, 20_000), config.UnitOf("chars"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Longest text of a mention", "The query and the short summary the assistant gets with a mentioned chart, query result, trace or error are cut here. It reads the rest with its tools."))
	SetMentionsResults = config.NewInt("assistant.mentions.results", 6, config.Range(1, 50), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Mention suggestions per kind", "Most variables, errors, monitors and so on that the @ menu of the assistant lists of each kind."))
	SetMentionsTimeout = config.NewDuration("assistant.mentions.timeout", 1500*time.Millisecond, config.UnitOf("ms"), config.Range(100, 30_000), config.StepOf(100), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Wait for mentioned traces", "Looking up mentioned traces in the telemetry store takes at most this long. Then the message goes out with their ids alone."))
)

// Kinds of mention.
const (
	MentionService     = "service"
	MentionVolume      = "volume"
	MentionEnvironment = "environment"
	MentionVariable    = "variable"
	MentionFile        = "file"
	MentionProject     = "project"
	MentionMetric      = "metric"
	MentionQuery       = "query"
	MentionDashboard   = "dashboard"
	MentionTrace       = "trace"
	MentionError       = "error"
	MentionMonitor     = "monitor"
	MentionWorkflow    = "workflow"
)

// Mention is one thing a message points at.
type Mention struct {
	Kind          string `json:"kind" enum:"service,volume,environment,variable,file,project,metric,query,dashboard,trace,error,monitor,workflow" doc:"service: anything on the canvas but a volume. file: a file of a function. metric: a chart. query: a query and its result, or a saved query. error: an entry of Errors. workflow: a durable workflow, or one of its runs."`
	Label         string `json:"label,omitempty" maxLength:"200" doc:"What stands behind the @ in the text."`
	ID            string `json:"id,omitempty" maxLength:"300" doc:"Its id. variable: its name. file: its path. metric: <dashboard id>/<panel id>, or empty with query or resourceId. query: a saved query's id, or empty with query. workflow: the id of a run, or the workflow's name with resourceId."`
	ProjectID     string `json:"projectId,omitempty" maxLength:"100" doc:"Required for all but service, volume, environment, variable and file."`
	EnvironmentID string `json:"environmentId,omitempty" maxLength:"100" doc:"Of a service, volume, variable or file it is found by the id when it is left out, but not for a shared variable."`
	ResourceID    string `json:"resourceId,omitempty" maxLength:"100" doc:"variable: its service, empty for a shared one. file: its function. metric: the service it shows. workflow: the service that has it, empty for a run."`
	Query         string `json:"query,omitempty" maxLength:"20000" doc:"metric and query: the query, cut at assistant.mentions.max_chars for the model."`
	Range         string `json:"range,omitempty" maxLength:"100" doc:"metric and query: the time shown, such as 1h."`
	Summary       string `json:"summary,omitempty" maxLength:"20000" doc:"A few words about it. query: what the result was, cut at assistant.mentions.max_chars. For the other kinds Kild writes it."`

	// What Kild answers.
	Name         string `json:"name,omitempty" maxLength:"300" doc:"Its name now (it may have been renamed since)."`
	ResourceKind string `json:"resourceKind,omitempty" readOnly:"true"`
	Resource     string `json:"resource,omitempty" readOnly:"true" doc:"The name of resourceId."`
	Environment  string `json:"environment,omitempty" readOnly:"true"`
	Project      string `json:"project,omitempty" readOnly:"true"`
	// Icon of a service or project.
	Icon *domain.Icon `json:"icon,omitempty" readOnly:"true"`
	Gone bool         `json:"gone,omitempty" readOnly:"true" doc:"It was deleted, or you may not see it."`
}

// MentionsContext is the context line of a message's mentions: JSON, so that a
// name or a message out of an app can neither start a line nor close the block
// (encoding/json escapes < and >). Of what is gone the model gets the label only,
// of a query or a summary at most limit characters.
func MentionsContext(list []*Mention, limit int) string {
	if len(list) == 0 {
		return ""
	}
	out := make([]*Mention, len(list))
	for i, m := range list {
		if m.Gone {
			out[i] = &Mention{Kind: m.Kind, Label: m.Label, Gone: true}
			continue
		}
		v := *m
		v.Icon, v.Query, v.Summary = nil, cut(v.Query, limit), cut(v.Summary, limit)
		out[i] = &v
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
