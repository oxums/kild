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
	"io"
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
)

var rank = map[Health]int{Operational: 0, Degraded: 1, PartialOutage: 2, MajorOutage: 3}

// Incident statuses and impacts.
const (
	Investigating = "investigating"
	Identified    = "identified"
	Monitoring    = "monitoring"
	Resolved      = "resolved"
)

// Item is one row on the page.
type Item struct {
	Name   string `json:"name"`
	Group  string `json:"group" doc:"Components, or the service's project and environment."`
	Health Health `json:"health" enum:"operational,degraded,partial_outage,major_outage"`
}

// Update is one note on an incident's timeline.
type Update struct {
	At     time.Time `json:"at"`
	Status string    `json:"status" enum:"investigating,identified,monitoring,resolved"`
	Body   string    `json:"body"`
}

// Incident is a note an admin writes on the page.
type Incident struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Impact     string     `json:"impact" enum:"none,minor,major,critical"`
	Status     string     `json:"status" enum:"investigating,identified,monitoring,resolved"`
	Updates    []Update   `json:"updates" doc:"Newest first."`
	CreatedAt  time.Time  `json:"createdAt"`
	ResolvedAt *time.Time `json:"resolvedAt,omitempty"`
}

// Page is everything the public page shows.
type Page struct {
	Title     string     `json:"title"`
	Overall   Health     `json:"overall" enum:"operational,degraded,partial_outage,major_outage"`
	Summary   string     `json:"summary" doc:"One line for the banner."`
	Incidents []Incident `json:"incidents" doc:"Open ones first, then resolved ones within statuspage.page.history_days."`
	Items     []Item     `json:"items"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Finish fills the overall verdict: the worst item, raised by open incidents' impact.
func (p *Page) Finish() {
	worst := Operational
	for _, it := range p.Items {
		if rank[it.Health] > rank[worst] {
			worst = it.Health
		}
	}
	for _, in := range p.Incidents {
		if in.Status == Resolved {
			continue
		}
		h := map[string]Health{"minor": Degraded, "major": PartialOutage, "critical": MajorOutage}[in.Impact]
		if rank[h] > rank[worst] {
			worst = h
		}
	}
	p.Overall = worst
	p.Summary = map[Health]string{
		Operational:   "All systems operational",
		Degraded:      "Some systems are degraded",
		PartialOutage: "Partial outage",
		MajorOutage:   "Major outage",
	}[worst]
}

// FromDeployment maps a service's newest deployment state to its health.
func FromDeployment(state string) (Health, bool) {
	switch state {
	case "active", "sleeping", "queued", "waiting", "building", "deploying", "draining", "skipped", "cancelled":
		return Operational, true // the previous deployment serves until a new one is live
	case "failed":
		return Degraded, true // the new version failed; the old one may still serve
	case "crashed", "paused": // paused: down on purpose, but down for visitors
		return MajorOutage, true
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

//go:embed page.html
var files embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"label": func(h Health) string {
		return map[Health]string{Operational: "Operational", Degraded: "Degraded", PartialOutage: "Partial outage", MajorOutage: "Major outage"}[h]
	},
	"when": func(t time.Time) string { return t.UTC().Format("Jan 2, 15:04 UTC") },
}).ParseFS(files, "page.html"))

// Render writes the HTML page; refresh is the auto-reload interval in seconds (0: none).
func Render(w io.Writer, p *Page, refresh int) error {
	return page.Execute(w, struct {
		*Page
		Refresh int
	}{p, refresh})
}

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
