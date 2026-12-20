// Package statuspage is the instance's public status page: component and
// service health, and incident notes an admin writes. The API gathers the
// data (core/api/ops_status.go); this package holds the model, the overall
// verdict and the HTML.
//
// Model follows Atlassian Statuspage, the most studied public status page:
// component states operational / degraded / partial outage / major outage,
// incidents with investigating → identified → monitoring → resolved updates,
// and an impact of none / minor / major / critical
// (https://support.atlassian.com/statuspage/docs/what-are-the-different-component-statuses/,
// https://support.atlassian.com/statuspage/docs/incident-statuses-and-impacts/).
package statuspage

import (
	"embed"
	"html/template"
	"time"
)

// RecordKind is the store record kind incidents are kept under.
const RecordKind = "status.incident"

// Health of one component or service.
type Health string

const (
	Operational   Health = "operational"
	Degraded      Health = "degraded"
	PartialOutage Health = "partial_outage"
	MajorOutage   Health = "major_outage"
	// Maintenance: a maintenance window that lists the item is in progress.
	Maintenance Health = "maintenance"
	// Paused: the owner paused the service on purpose. It does not count
	// against uptime and never raises the overall verdict.
	Paused Health = "paused"
)

var rank = map[Health]int{Operational: 0, Paused: 0, Maintenance: 0, Degraded: 1, PartialOutage: 2, MajorOutage: 3}

// Incident statuses and impacts.
const (
	Investigating = "investigating"
	Identified    = "identified"
	Monitoring    = "monitoring"
	Resolved      = "resolved"
	// Maintenance windows (Kind maintenance).
	Scheduled  = "scheduled"
	InProgress = "in_progress"
	Completed  = "completed"
)

// KindMaintenance marks a maintenance window; empty Kind is an incident.
const KindMaintenance = "maintenance"

// Item is one row on the page.
type Item struct {
	Key     string   `json:"key" doc:"Stable and opaque: survives renames, hides internal ids."`
	Name    string   `json:"name"`
	Group   string   `json:"group" doc:"Platform, or the service's project and environment."`
	Kind    string   `json:"kind" enum:"service,database,component"`
	Health  Health   `json:"health" enum:"operational,degraded,partial_outage,major_outage,maintenance,paused" doc:"maintenance and paused were added later: tolerate values you do not know."`
	Uptime  *Uptime  `json:"uptime,omitempty" doc:"Omitted when statuspage.page.uptime is off."`
	History *History `json:"history,omitempty" doc:"Omitted when statuspage.page.uptime is off."`
}

// Update is one note on an incident's timeline.
type Update struct {
	At     time.Time `json:"at"`
	Status string    `json:"status" enum:"investigating,identified,monitoring,resolved,scheduled,in_progress,completed"`
	Body   string    `json:"body"`
}

// Incident is a note an admin writes on the page.
type Incident struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Kind         string     `json:"kind,omitempty" enum:"incident,maintenance," doc:"Empty: incident."`
	Impact       string     `json:"impact" enum:"none,minor,major,critical"`
	Status       string     `json:"status" enum:"investigating,identified,monitoring,resolved,scheduled,in_progress,completed" doc:"Maintenance: scheduled, in_progress, completed. On the page a scheduled window shows in progress from startsAt and completed after endsAt."`
	Affected     []string   `json:"affected,omitempty" doc:"Item keys it concerns; empty: the whole page."`
	NextUpdateAt *time.Time `json:"nextUpdateAt,omitempty" doc:"When the next update is promised; hidden once it passes."`
	StartsAt     *time.Time `json:"startsAt,omitempty" doc:"Maintenance only."`
	EndsAt       *time.Time `json:"endsAt,omitempty" doc:"Maintenance only."`
	Updates      []Update   `json:"updates" doc:"Newest first."`
	CreatedAt    time.Time  `json:"createdAt"`
	ResolvedAt   *time.Time `json:"resolvedAt,omitempty"`
}

// Closed: resolved, or a completed maintenance window.
func (in Incident) Closed() bool { return in.Status == Resolved || in.Status == Completed }

// Page is everything the public page shows.
type Page struct {
	Schema         int        `json:"schema" doc:"2: items carry key, kind, uptime and history."`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	Timezone       string     `json:"timezone" doc:"The zone day bars are cut in (statuspage.page.timezone)."`
	RefreshSeconds int        `json:"refreshSeconds" doc:"How often polling is worth it."`
	Overall        Health     `json:"overall" enum:"operational,degraded,partial_outage,major_outage,maintenance,paused"`
	Summary        string     `json:"summary" doc:"One line for the banner."`
	Incidents      []Incident `json:"incidents" doc:"Open ones first, then resolved ones within statuspage.page.history_days."`
	Items          []Item     `json:"items"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// Finish fills the overall verdict: the worst item, raised by open incidents' impact.
func (p *Page) Finish() {
	worst, maint := Operational, false
	for _, it := range p.Items {
		if rank[it.Health] > rank[worst] {
			worst = it.Health
		}
	}
	for _, in := range p.Incidents {
		if in.Closed() || in.Kind == KindMaintenance {
			if in.Kind == KindMaintenance && in.Status == InProgress && len(in.Affected) == 0 {
				maint = true
			}
			continue
		}
		h := map[string]Health{"minor": Degraded, "major": PartialOutage, "critical": MajorOutage}[in.Impact]
		if rank[h] > rank[worst] {
			worst = h
		}
	}
	if worst == Operational {
		for _, it := range p.Items {
			if it.Health == Maintenance {
				maint = true
			}
		}
		if maint {
			worst = Maintenance
		}
	}
	p.Overall = worst
	p.Summary = Headline(worst)
}

// Headline is the banner's words for an overall state.
func Headline(h Health) string {
	return map[Health]string{
		Operational:   "All systems operational",
		Degraded:      "Some services are degraded",
		PartialOutage: "Partial outage",
		MajorOutage:   "Major outage",
		Maintenance:   "Maintenance in progress",
		Paused:        "All systems operational",
	}[h]
}

// Label is the one-word status of a row.
func Label(h Health) string {
	return map[Health]string{Operational: "Operational", Degraded: "Degraded", PartialOutage: "Partial outage", MajorOutage: "Major outage", Maintenance: "Maintenance", Paused: "Paused"}[h]
}

// FromDeployment maps a service's newest deployment state to its health.
func FromDeployment(state string) (Health, bool) {
	switch state {
	case "active", "sleeping", "queued", "waiting", "building", "deploying", "draining", "skipped", "cancelled":
		return Operational, true // the previous deployment serves until a new one is live
	case "failed":
		return Degraded, true // the new version failed; the old one may still serve
	case "crashed":
		return MajorOutage, true
	case "paused": // down on purpose: its own state, not an outage (the owner, D188)
		return Paused, true
	}
	return "", false // removed: not shown
}

// FromComponent maps a component instance's state to its health.
func FromComponent(state string, enabled bool) (Health, bool) {
	if !enabled || state == "stopped" || state == "created" {
		return "", false
	}
	switch state {
	case "serving", "healthy", "reconfiguring", "draining":
		return Operational, true
	case "degraded":
		return MajorOutage, true
	case "backoff":
		return PartialOutage, true
	}
	return Degraded, true // starting up
}

//go:embed page.html unavailable.html
var files embed.FS

var (
	page        = template.Must(template.New("page.html").Funcs(funcs).ParseFS(files, "page.html"))
	unavailable = template.Must(template.New("unavailable.html").ParseFS(files, "unavailable.html"))
)

// Group is the items under one heading, in page order.
type Group struct {
	Name  string
	Items []Item
}

// Groups splits the items by Group, keeping first-seen order.
func (p *Page) Groups() []Group {
	var out []Group
	at := map[string]int{}
	for _, it := range p.Items {
		i, ok := at[it.Group]
		if !ok {
			i = len(out)
			at[it.Group] = i
			out = append(out, Group{Name: it.Group})
		}
		out[i].Items = append(out[i].Items, it)
	}
	return out
}
