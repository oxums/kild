package api_test

import (
	"strings"
	"testing"
)

type noteView struct {
	ID, Color, Text, CreatedBy string
	X, Y, W, H                 float64
}

// TestNotesThroughAPI: canvas notes are created with defaults, validated at
// the boundary, edited, moved in a batch, shared by the project's
// environments, announced on every env topic, hidden from outsiders and
// deleted once.
func TestNotesThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("notes")
	env := "/v1/environments/" + p.Environment.ID

	var n noteView
	owner.ok("POST", env+"/notes", map[string]any{"x": 10, "y": 20, "text": "# Hello\n**cache** in front"}, &n)
	if !strings.HasPrefix(n.ID, "note_") || n.Color != "yellow" || n.W != 220 || n.H != 150 || n.X != 10 || n.CreatedBy == "" {
		t.Fatalf("created: %+v", n)
	}

	owner.fails(422, "", "POST", env+"/notes", map[string]any{"x": 0, "y": 0, "color": "chartreuse"})
	owner.fails(422, "", "POST", env+"/notes", map[string]any{"x": 0, "y": 0, "text": strings.Repeat("x", 20001)})

	owner.ok("PATCH", env+"/notes/"+n.ID, map[string]any{"color": "blue", "text": "edited"}, &n)
	if n.Color != "blue" || n.Text != "edited" || n.X != 10 {
		t.Fatalf("patched: %+v", n)
	}
	owner.ok("PUT", env+"/notes/layout", map[string]any{"notes": map[string]any{n.ID: map[string]any{"x": 300, "y": 400, "w": 260}}}, nil)
	owner.fails(404, "", "PUT", env+"/notes/layout", map[string]any{"notes": map[string]any{"note_missing": map[string]any{"x": 1, "y": 1}}})

	// A second environment of the same project sees the same notes.
	var e2 struct{ ID string }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/environments", map[string]any{"name": "staging"}, &e2)
	for _, id := range []string{p.Environment.ID, e2.ID} {
		var l struct{ Items []noteView }
		owner.ok("GET", "/v1/environments/"+id+"/notes", nil, &l)
		if len(l.Items) != 1 || l.Items[0].X != 300 || l.Items[0].Y != 400 || l.Items[0].W != 260 || l.Items[0].H != 150 {
			t.Fatalf("env %s notes: %+v", id, l.Items)
		}
	}

	// Live: each change is an event on the env topic.
	var ev struct {
		Items []struct{ Kind, SubjectID string }
	}
	owner.ok("GET", "/v1/events?topic=env."+p.Environment.ID, nil, &ev)
	kinds := 0
	for _, e := range ev.Items {
		if e.Kind == "note.updated" && e.SubjectID == n.ID {
			kinds++
		}
	}
	if kinds != 3 {
		t.Fatalf("note.updated events: %d in %+v", kinds, ev.Items)
	}

	// Outsiders can't read or write.
	other := h.user(owner, "eve@example.com", "user")
	if res := other.do("GET", env+"/notes", nil, nil); res.StatusCode < 400 {
		t.Fatalf("outsider read notes: %d", res.StatusCode)
	}
	if res := other.do("DELETE", env+"/notes/"+n.ID, nil, nil); res.StatusCode < 400 {
		t.Fatalf("outsider deleted a note: %d", res.StatusCode)
	}

	owner.ok("DELETE", env+"/notes/"+n.ID, nil, nil)
	owner.fails(404, "", "DELETE", env+"/notes/"+n.ID, nil)
	var l struct{ Items []noteView }
	owner.ok("GET", env+"/notes", nil, &l)
	if len(l.Items) != 0 {
		t.Fatalf("after delete: %+v", l.Items)
	}
}
