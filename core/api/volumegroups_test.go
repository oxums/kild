package api_test

import (
	"net/url"
	"strings"
	"testing"
)

// TestVolumeGroups walks D48 through the API: create a size group, join two
// volumes, refuse what would lose data or break the quota, review rows,
// discard, delete with confirm, and apply.
func TestVolumeGroups(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("groups")
	env := "/v1/environments/" + p.Environment.ID
	stage := func(body map[string]any) (*problem, changeset) {
		var cs changeset
		res := owner.do("POST", env+"/changeset/changes", body, &cs)
		if res.StatusCode >= 300 {
			var pr problem
			owner.do("POST", env+"/changeset/changes", body, &pr)
			return &pr, cs
		}
		return nil, cs
	}
	must := func(body map[string]any) changeset {
		t.Helper()
		pr, cs := stage(body)
		if pr != nil {
			t.Fatalf("%v: %d %s %s", body, pr.Status, pr.Code, pr.Detail)
		}
		return cs
	}
	refused := func(body map[string]any, code string) {
		t.Helper()
		pr, _ := stage(body)
		if pr == nil || pr.Code != code && code != "" {
			t.Fatalf("%v: got %+v, want %s", body, pr, code)
		}
	}
	type group struct {
		ID, Name            string
		MaxBytes, UsedBytes int64
		Members             []string
		Measured            bool
	}
	type view struct {
		Resources []struct {
			ID, Name, VolumeGroup string
			SizeBytes             int64
			Volumes               []struct{ ID, MountPath, VolumeGroup string }
		}
		VolumeGroups []group
	}
	get := func() view {
		var v view
		owner.ok("GET", env+"/view", nil, &v)
		return v
	}
	volume := func(name string) string {
		cs := must(map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}}})
		for _, ch := range cs.Changes {
			if ch.Op == "create" && strings.Contains(ch.Summary, name) {
				return ch.ResourceID
			}
		}
		t.Fatalf("no create row for %s", name)
		return ""
	}
	a, b := volume("Uploads"), volume("Thumbs")

	const max = int64(10 << 30)
	cs := must(map[string]any{"op": "group", "group": map[string]any{"name": "Media", "maxBytes": max}})
	v := get()
	if len(v.VolumeGroups) != 1 || v.VolumeGroups[0].Name != "Media" || v.VolumeGroups[0].MaxBytes != max {
		t.Fatalf("groups: %+v", v.VolumeGroups)
	}
	gid := v.VolumeGroups[0].ID
	var row string
	for _, ch := range cs.Changes {
		if ch.Op == "create" && strings.Contains(ch.Summary, "size group") {
			row = ch.ID
		}
	}
	if row != ":/volumeGroups/"+gid {
		t.Fatalf("review row for the new group: %q in %+v", row, cs.Changes)
	}
	refused(map[string]any{"op": "group", "group": map[string]any{"name": "media", "maxBytes": 1}}, "group_name_taken")

	for _, id := range []string{a, b} {
		must(map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"volumeGroup": gid}})
	}
	v = get()
	// Nothing is deployed, so nothing is measured: real usage only, never a simulated number.
	if g := v.VolumeGroups[0]; len(g.Members) != 2 || g.UsedBytes != 0 || g.Measured {
		t.Fatalf("group after joins: %+v", g)
	}
	for _, r := range v.Resources {
		if (r.ID == a || r.ID == b) && (r.VolumeGroup != gid || r.SizeBytes != max) {
			t.Fatalf("member %s: group %q size %d, want %s and the group's max", r.Name, r.VolumeGroup, r.SizeBytes, gid)
		}
	}
	refused(map[string]any{"op": "update", "resourceId": a, "patch": map[string]any{"config": map[string]any{"sizeBytes": 2 << 30}}}, "volume_in_group")
	// group_too_small needs measured usage: TestGroupBelowUsage (volume_usage_internal_test.go).
	refused(map[string]any{"op": "group", "group": map[string]any{"id": gid, "delete": true}}, "group_has_volumes")

	// Mount paths: absolute, not "/", no "..", unique per service.
	svc, _ := owner.stageService(p.Environment.ID, "API")
	mount := func(paths ...string) map[string]any {
		vols := []map[string]any{}
		for i, p := range paths {
			vols = append(vols, map[string]any{"volume": []string{a, b}[i], "mountPath": p})
		}
		return map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"volumes": vols}}
	}
	for _, bad := range [][]string{{"data"}, {"/"}, {"/data/../etc"}, {"/data", "/data/"}} {
		refused(mount(bad...), "")
	}
	must(mount("/data", "/thumbs"))
	v = get()
	for _, r := range v.Resources {
		if r.ID == svc && (len(r.Volumes) != 2 || r.Volumes[0].VolumeGroup != gid) {
			t.Fatalf("service volumes: %+v", r.Volumes)
		}
	}

	// Leaving keeps the group's max as the volume's own size.
	must(map[string]any{"op": "update", "resourceId": b, "patch": map[string]any{"volumeGroup": ""}})
	v = get()
	for _, r := range v.Resources {
		if r.ID == b && (r.VolumeGroup != "" || r.SizeBytes != max) {
			t.Fatalf("after leaving: %+v", r)
		}
	}
	// Rename, then discard just that change.
	cs = must(map[string]any{"op": "group", "group": map[string]any{"id": gid, "name": "Assets"}})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	cs = must(map[string]any{"op": "group", "group": map[string]any{"id": gid, "name": "Library"}})
	owner.ok("DELETE", env+"/changeset/changes/"+url.PathEscape(":/volumeGroups/"+gid), nil, nil)
	if g := get().VolumeGroups[0]; g.Name != "Assets" {
		t.Fatalf("after discarding the rename: %+v", g)
	}

	// Delete with confirm: members leave and keep the max as their size.
	must(map[string]any{"op": "group", "group": map[string]any{"id": gid, "delete": true, "confirm": true}})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	v = get()
	if len(v.VolumeGroups) != 0 {
		t.Fatalf("group still there: %+v", v.VolumeGroups)
	}
	for _, r := range v.Resources {
		for _, vol := range r.Volumes {
			if vol.VolumeGroup != "" {
				t.Fatalf("volume %s still in a group", vol.ID)
			}
		}
	}
}
