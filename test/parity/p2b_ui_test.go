package parity

import "testing"

// P2b ui: canvas notes (core/api/ops_notes.go, docs/17-adopted-features.md
// "Architecture export and canvas notes"). Themes and export are browser-only
// and checked in web/e2e/parity/tests/p2b-ui.spec.ts.

// Notes belong to the project: one added in production shows on staging's
// canvas too; moving several is one request; delete removes it everywhere.
func TestCanvasNotes(t *testing.T) {
	c := item(t, "canvas.notes")
	p := newProject(t, c)
	type note struct {
		ID, Color, Text string
		X, Y, W, H      float64
	}
	var n note
	c.ok(t, "POST", p.envPath()+"/notes", map[string]any{"x": 40, "y": 60, "text": "## Cache\n- [ ] warm it", "color": "green"}, &n)
	if n.ID == "" || n.Color != "green" || n.W <= 0 {
		t.Fatalf("created %+v", n)
	}
	c.fails(t, 422, "", "POST", p.envPath()+"/notes", map[string]any{"x": 0, "y": 0, "color": "plaid"})

	var staging struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/environments", map[string]any{"name": "staging"}, &staging)
	c.ok(t, "PUT", p.envPath()+"/notes/layout", map[string]any{"notes": map[string]any{n.ID: map[string]any{"x": 500, "y": 80, "w": 300, "h": 200}}}, nil)
	var l struct{ Items []note }
	c.ok(t, "GET", "/v1/environments/"+staging.ID+"/notes", nil, &l)
	if len(l.Items) != 1 || l.Items[0].X != 500 || l.Items[0].W != 300 || l.Items[0].Text != n.Text {
		t.Fatalf("staging sees %+v", l.Items)
	}
	c.ok(t, "PATCH", "/v1/environments/"+staging.ID+"/notes/"+n.ID, map[string]any{"text": "## Cache\n- [x] warm it"}, &n)
	c.ok(t, "DELETE", p.envPath()+"/notes/"+n.ID, nil, nil)
	c.ok(t, "GET", "/v1/environments/"+staging.ID+"/notes", nil, &l)
	if len(l.Items) != 0 {
		t.Fatalf("after delete staging sees %+v", l.Items)
	}
}
