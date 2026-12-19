package api_test

import "testing"

// A subset apply takes only the named resources' changes; the rest stays staged.
func TestApplySubsetKeepsTheRestStaged(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("subset")
	env := "/v1/environments/" + p.Environment.ID
	api, _ := owner.stageService(p.Environment.ID, "api")
	web, _ := owner.stageService(p.Environment.ID, "web")
	var first struct{ Revision int64 }
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, &first)

	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": api, "patch": map[string]any{"variables": map[string]any{"A": "1"}}}, nil)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"variables": map[string]any{"B": "2"}}}, nil)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "shared", "shared": map[string]any{"S": map[string]any{"value": "x"}}}, nil)

	var out struct{ Revision int64 }
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false, "resources": []string{api}}, &out)
	if out.Revision != first.Revision+1 {
		t.Fatalf("revision %d, want %d", out.Revision, first.Revision+1)
	}
	var cs changeset
	owner.ok("GET", env+"/changeset", nil, &cs)
	for _, ch := range cs.Changes {
		if ch.ResourceID == api {
			t.Fatalf("api's change is still staged: %+v", cs.Changes)
		}
	}
	seenWeb := false
	for _, ch := range cs.Changes {
		seenWeb = seenWeb || ch.ResourceID == web
	}
	if !seenWeb {
		t.Fatalf("web's change left the draft: %+v", cs.Changes)
	}

	var vars []struct{ Name, Value string }
	owner.ok("GET", "/v1/resources/"+api+"/variables", nil, &vars)
	found := false
	for _, v := range vars {
		found = found || (v.Name == "A" && v.Value == "1")
	}
	if !found {
		t.Fatalf("api's variable was not applied: %+v", vars)
	}

	// Nothing staged for a resource: 422, and the draft is untouched.
	owner.fails(422, "nothing_staged", "POST", env+"/changeset/apply", map[string]any{"deploy": false, "resources": []string{api}})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, &out)
	if out.Revision != first.Revision+2 {
		t.Fatalf("revision %d, want %d", out.Revision, first.Revision+2)
	}
}

func TestTree(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("tree")
	owner.stageService(p.Environment.ID, "zeta")
	owner.stageService(p.Environment.ID, "alpha")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	staged, _ := owner.stageService(p.Environment.ID, "staged-only")

	var tree struct {
		Projects     []struct{ ID, Name string }
		Environments []struct{ ID, ProjectID string }
		Resources    []struct{ ID, EnvironmentID, Kind, Name, Hostname, State string }
	}
	owner.ok("GET", "/v1/tree", nil, &tree)
	if len(tree.Projects) != 1 || len(tree.Environments) != 1 {
		t.Fatalf("tree %+v", tree)
	}
	if len(tree.Resources) != 2 || tree.Resources[0].Name != "alpha" || tree.Resources[1].Name != "zeta" {
		t.Fatalf("resources %+v", tree.Resources)
	}
	for _, r := range tree.Resources {
		if r.ID == staged {
			t.Fatal("a staged resource is in the tree")
		}
		if r.EnvironmentID != p.Environment.ID || r.Kind != "service" || r.Hostname == "" || r.State == "" {
			t.Fatalf("resource %+v", r)
		}
	}
}
