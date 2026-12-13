package api_test

import "testing"

func TestVariableCatalogAndCycles(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("vars")
	env := "/v1/environments/" + p.Environment.ID
	api, _ := owner.stageService(p.Environment.ID, "API")
	db, _ := owner.stageService(p.Environment.ID, "Cache")
	vars := func(id string, kv map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"variables": kv}}
	}
	owner.ok("POST", env+"/changeset/changes", vars(db, map[string]any{"B": "1"}), nil)
	owner.ok("POST", env+"/changeset/changes", vars(api, map[string]any{"A": "${{ Cache.B }}"}), nil)
	pr := owner.fails(422, "invalid", "POST", env+"/changeset/changes", vars(db, map[string]any{"B": "x${{ API.A }}"}))
	if pr.Detail == "" {
		t.Fatal("cycle error without detail")
	}

	var cat struct {
		EnvironmentID string
		Resources     []struct {
			ID, Name, Ref string
			Keys          []struct{ Name, Kind, Value string }
		}
		Functions []struct{ Name string }
	}
	owner.ok("GET", env+"/variables/catalog", nil, &cat)
	if cat.EnvironmentID != p.Environment.ID || len(cat.Resources) != 2 || cat.Resources[0].Name != "API" || len(cat.Functions) != 2 {
		t.Fatalf("catalog %+v", cat)
	}
	if k := cat.Resources[0].Keys[0]; k.Name != "A" || k.Kind != "user" || k.Value != "${{ Cache.B }}" {
		t.Fatalf("draft variable missing: %+v", k)
	}

	// The view derives the wire from the variable reference (D42).
	var view struct {
		Wires []struct{ A, B string }
	}
	owner.ok("GET", env+"/view", nil, &view)
	if len(view.Wires) != 1 {
		t.Fatalf("wires %+v", view.Wires)
	}
}
