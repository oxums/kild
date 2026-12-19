package api_test

import (
	"strings"
	"testing"
)

type groupView struct {
	ID, Title, Color, CreatedBy string
	X, Y, W, H                  float64
	Icon                        struct{ Kind, Value string }
}

// TestGroupsThroughAPI: canvas groups are created with a default title,
// validated at the boundary, edited, moved in a batch, shared by the
// project's environments, announced on every env topic, hidden from
// outsiders and deleted once.
func TestGroupsThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("groups")
	env := "/v1/environments/" + p.Environment.ID

	var g groupView
	owner.ok("POST", env+"/groups", map[string]any{"x": 10, "y": 20, "w": 400, "h": 300}, &g)
	if !strings.HasPrefix(g.ID, "group_") || g.Title != "Group" || g.Color != "" || g.W != 400 || g.CreatedBy == "" {
		t.Fatalf("created: %+v", g)
	}

	owner.fails(422, "", "POST", env+"/groups", map[string]any{"x": 0, "y": 0, "w": 10, "h": 10, "color": "red"})
	owner.fails(422, "", "POST", env+"/groups", map[string]any{"x": 0, "y": 0, "w": 10, "h": 10, "icon": map[string]any{"kind": "emoji"}})
	owner.fails(422, "", "POST", env+"/groups", map[string]any{"x": 0, "y": 0, "w": 10, "h": 10, "title": strings.Repeat("x", 81)})

	owner.ok("PATCH", env+"/groups/"+g.ID, map[string]any{"title": "Backend", "color": "#4ADE80", "icon": map[string]any{"kind": "emoji", "value": "🚀"}}, &g)
	if g.Title != "Backend" || g.Color != "#4ADE80" || g.Icon.Value != "🚀" || g.X != 10 {
		t.Fatalf("patched: %+v", g)
	}
	var cleared groupView // fresh: the response leaves an empty icon out
	owner.ok("PATCH", env+"/groups/"+g.ID, map[string]any{"icon": map[string]any{}}, &cleared)
	if cleared.Icon.Kind != "" || cleared.Title != "Backend" {
		t.Fatalf("icon removed: %+v", cleared)
	}
	owner.ok("PUT", env+"/groups/layout", map[string]any{"groups": map[string]any{g.ID: map[string]any{"x": 300, "y": 400, "w": 500}}}, nil)
	owner.fails(404, "", "PUT", env+"/groups/layout", map[string]any{"groups": map[string]any{"group_missing": map[string]any{"x": 1, "y": 1}}})

	// A second environment of the same project sees the same groups.
	var e2 struct{ ID string }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/environments", map[string]any{"name": "staging"}, &e2)
	for _, id := range []string{p.Environment.ID, e2.ID} {
		var l struct{ Items []groupView }
		owner.ok("GET", "/v1/environments/"+id+"/groups", nil, &l)
		if len(l.Items) != 1 || l.Items[0].X != 300 || l.Items[0].Y != 400 || l.Items[0].W != 500 || l.Items[0].H != 300 {
			t.Fatalf("env %s groups: %+v", id, l.Items)
		}
	}

	var ev struct {
		Items []struct{ Kind, SubjectID string }
	}
	owner.ok("GET", "/v1/events?topic=env."+p.Environment.ID, nil, &ev)
	n := 0
	for _, e := range ev.Items {
		if e.Kind == "group.updated" && e.SubjectID == g.ID {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("group.updated events: %d in %+v", n, ev.Items)
	}

	other := h.user(owner, "eve@example.com", "user")
	if res := other.do("GET", env+"/groups", nil, nil); res.StatusCode < 400 {
		t.Fatalf("outsider read groups: %d", res.StatusCode)
	}
	if res := other.do("DELETE", env+"/groups/"+g.ID, nil, nil); res.StatusCode < 400 {
		t.Fatalf("outsider deleted a group: %d", res.StatusCode)
	}

	owner.ok("DELETE", env+"/groups/"+g.ID, nil, nil)
	owner.fails(404, "", "DELETE", env+"/groups/"+g.ID, nil)
	var l struct{ Items []groupView }
	owner.ok("GET", env+"/groups", nil, &l)
	if len(l.Items) != 0 {
		t.Fatalf("after delete: %+v", l.Items)
	}
}
