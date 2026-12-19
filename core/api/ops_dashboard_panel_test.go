package api_test

import (
	"testing"
)

// add-dashboard-panel (D156): makes a dashboard by name, finds it again by
// name, lays panels under the last row, picks the view from the query, and
// keeps the dashboard permissions.
func TestAddDashboardPanel(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("dash")
	pid := p.Project.ID
	path := "/v1/projects/" + pid + "/dashboards/panels"
	type added struct {
		DashboardID, DashboardName string
		Shared, Created            bool
		Panel                      struct {
			ID, Kind, Signal, Query string
			X, Y, W, H              int
		}
	}

	var a added
	owner.ok("POST", path, map[string]any{"dashboard": "Latency", "title": "p95", "query": "http rollup histogram(total_duration)"}, &a)
	if !a.Created || a.Shared || a.DashboardName != "Latency" || a.Panel.Kind != "heatmap" || a.Panel.Signal != "query" || a.Panel.W != 12 || a.Panel.H != 4 || a.Panel.Y != 0 {
		t.Fatalf("first panel %+v", a)
	}
	var b added
	owner.ok("POST", path, map[string]any{"dashboard": "latency", "title": "Requests", "query": "http rollup count"}, &b)
	if b.Created || b.DashboardID != a.DashboardID || b.Panel.Kind != "line" || b.Panel.W != 6 || b.Panel.Y != 4 {
		t.Fatalf("second panel %+v", b)
	}
	var c added
	owner.ok("POST", path, map[string]any{"dashboard": a.DashboardID, "title": "Errors", "query": "http{http_status>=500} rollup count", "kind": "stat"}, &c)
	if c.DashboardID != a.DashboardID || c.Panel.Kind != "stat" || c.Panel.Y != 7 {
		t.Fatalf("by id %+v", c)
	}
	var d struct{ Panels []struct{ ID string } }
	owner.ok("GET", "/v1/projects/"+pid+"/dashboards/"+a.DashboardID, nil, &d)
	if len(d.Panels) != 3 || d.Panels[2].ID != c.Panel.ID {
		t.Fatalf("dashboard panels %+v", d.Panels)
	}

	owner.fails(422, "invalid", "POST", path, map[string]any{"dashboard": "Latency", "title": "Bad", "query": "http rollup count", "kind": "heatmap"})
	owner.fails(409, "builtin", "POST", path, map[string]any{"dashboard": "builtin-project", "title": "x", "query": "http rollup count"})

	// a viewer may add to a dashboard of their own, but not change or create a shared one
	var shared added
	owner.ok("POST", path, map[string]any{"dashboard": "Team", "shared": true, "title": "Requests", "query": "http rollup count"}, &shared)
	viewer := h.user(owner, "viewer@example.com", "user")
	var who struct{ User struct{ ID string } }
	viewer.ok("GET", "/v1/session", nil, &who)
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+who.User.ID, map[string]any{"role": "viewer"}, nil)
	viewer.fails(403, "forbidden", "POST", path, map[string]any{"dashboard": shared.DashboardID, "title": "x", "query": "http rollup count"})
	viewer.fails(403, "forbidden", "POST", path, map[string]any{"dashboard": "Mine", "shared": true, "title": "x", "query": "http rollup count"})
	var mine added
	viewer.ok("POST", path, map[string]any{"dashboard": "Latency", "title": "x", "query": "http rollup count"}, &mine)
	if !mine.Created || mine.DashboardID == a.DashboardID {
		t.Fatalf("the owner's private dashboard is not the viewer's: %+v", mine)
	}
}
