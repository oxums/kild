package api_test

import (
	"testing"
)

// Deleting a resource others wait for (dependsOn): 409 has_dependents with
// them listed, removeDependencies stages both, and bulk deletes dependents first.
func TestDeleteWithDependents(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	env := owner.project("deps").Environment.ID
	base := "/v1/environments/" + env
	db, _ := owner.stageService(env, "db")
	api, _ := owner.stageService(env, "api")
	worker, _ := owner.stageService(env, "worker")
	dep := func(id string, on ...string) {
		ds := []map[string]string{}
		for _, o := range on {
			ds = append(ds, map[string]string{"service": o, "condition": "healthy"})
		}
		owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"dependsOn": ds}}, nil)
	}
	dep(api, db)
	dep(worker, db, api)
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)

	owner.fails(409, "has_dependents", "POST", base+"/changeset/changes", map[string]any{"op": "delete", "resourceId": db})
	var p struct {
		Detail     string
		Dependents []struct{ ID, Name, Condition string }
	}
	owner.do("POST", base+"/changeset/changes", map[string]any{"op": "delete", "resourceId": db}, &p)
	if len(p.Dependents) != 2 || p.Dependents[0].Name != "api" || p.Dependents[1].ID != worker || p.Dependents[0].Condition != "healthy" {
		t.Fatalf("dependents %+v", p.Dependents)
	}

	// Both at once: the delete and the dependency edits, then the draft applies cleanly.
	var cs changeset
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "delete", "resourceId": db, "removeDependencies": true}, &cs)
	touched := map[string]bool{}
	for _, c := range cs.Changes {
		touched[c.ResourceID] = true
	}
	if !touched[db] || !touched[api] || !touched[worker] {
		t.Fatalf("changes %+v", cs.Changes)
	}
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false, "confirmDestructive": true}, nil)

	// Bulk: worker waits for api; deleting both (in either order) stages cleanly.
	var out struct{ Succeeded, Failed int }
	owner.ok("POST", base+"/bulk", map[string]any{"action": "delete", "resourceIds": []string{api, worker}, "confirm": true}, &out)
	if out.Succeeded != 2 || out.Failed != 0 {
		t.Fatalf("bulk %+v", out)
	}
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false, "confirmDestructive": true}, nil)
}
