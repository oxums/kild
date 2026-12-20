package api_test

import "testing"

// An instance's own icon: set on create, changed and reset with PATCH, and kept when
// its config is saved (the host's writes never touch it).
func TestComponentIcon(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	type icon struct{ Kind, Value string }
	type view struct {
		ID   string
		Name string
		Icon icon
	}
	var v view
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Fake", "icon": map[string]any{"kind": "emoji", "value": "🚀"}}, &v)
	if v.Icon != (icon{"emoji", "🚀"}) {
		t.Fatalf("created %+v", v)
	}
	owner.fails(422, "", "POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Bad", "icon": map[string]any{"kind": "emoji"}})

	var d struct{ Instance view }
	owner.ok("PATCH", "/v1/components/"+v.ID, map[string]any{"icon": map[string]any{"kind": "lucide", "value": "cpu"}}, &d)
	if d.Instance.Icon != (icon{"lucide", "cpu"}) || d.Instance.Name != "Fake" {
		t.Fatalf("changed %+v", d.Instance)
	}
	owner.ok("PATCH", "/v1/components/"+v.ID, map[string]any{"name": "Renamed"}, &d)
	owner.ok("PUT", "/v1/components/"+v.ID+"/config", map[string]any{"config": map[string]any{}}, nil)
	owner.ok("GET", "/v1/components/"+v.ID, nil, &d)
	if d.Instance.Icon != (icon{"lucide", "cpu"}) || d.Instance.Name != "Renamed" {
		t.Fatalf("a rename or config save lost the icon: %+v", d.Instance)
	}
	owner.fails(422, "", "PATCH", "/v1/components/"+v.ID, map[string]any{"icon": map[string]any{"kind": "nope", "value": "x"}})
	owner.fails(422, "", "PATCH", "/v1/components/"+v.ID, map[string]any{})

	d = struct{ Instance view }{} // an empty icon is left out of the answer
	owner.ok("PATCH", "/v1/components/"+v.ID, map[string]any{"icon": map[string]any{}}, &d)
	if d.Instance.Icon != (icon{}) || d.Instance.Name != "Renamed" {
		t.Fatalf("reset %+v", d.Instance)
	}
}
