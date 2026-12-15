package api_test

import (
	"strings"
	"testing"
)

type suView struct {
	Configured, Found, Revealed bool
	Has                         []string
	URL, User, Password, Reason string
	Source                      *struct{ Type string }
	Sources                     []struct{ Type, Status, Reason string }
}

// TestSuperuserSetup (D77): env and command sources, values only with reveal,
// edit access required, every reveal and run audited.
func TestSuperuserSetup(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("su")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "app")
	update := func(patch map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": resID, "patch": patch}
	}
	bad := map[string]any{"kind": "url", "from": []any{map[string]any{"logs": map[string]any{"regex": "(oops"}}}}
	if pr := owner.fails(422, "invalid", "POST", env+"/changeset/changes", update(map[string]any{"config": map[string]any{"superuserSetup": bad}})); !strings.Contains(pr.Detail, "config.superuserSetup.from[0].logs.regex") {
		t.Fatalf("bad regex: %+v", pr)
	}
	setup := map[string]any{"kind": "credentials", "from": []any{
		map[string]any{"env": map[string]any{"user": "ADMIN_USER", "password": "ADMIN_PASSWORD"}},
		map[string]any{"logs": map[string]any{"regex": `(?P<url>https?://\S+/setup/\S+)`, "rewrite": "public"}},
		map[string]any{"command": map[string]any{"run": []string{"sh", "-c", "echo user: admin password: s3cret"}, "regex": `user: (?P<user>\S+) password: (?P<password>\S+)`}},
	}}
	owner.ok("POST", env+"/changeset/changes", update(map[string]any{"variables": map[string]any{"ADMIN_USER": "root", "ADMIN_PASSWORD": "hunter22"}, "config": map[string]any{"superuserSetup": setup}}), nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"message": "Add app", "deploy": true}, nil)
	eventually(t, "app running", func() bool {
		var r struct{ Replicas []struct{ Handle string } }
		return owner.do("GET", "/v1/resources/"+resID+"/replicas", nil, &r).StatusCode == 200 && len(r.Replicas) > 0
	})
	su := "/v1/resources/" + resID + "/superuser"

	var v suView
	owner.ok("GET", su, nil, &v)
	if !v.Configured || !v.Found || v.Revealed || v.Password != "" || v.User != "root" || strings.Join(v.Has, ",") != "user,password" || v.Source.Type != "env" || v.Sources[1].Status != "skipped" || v.Sources[2].Status != "manual" {
		t.Fatalf("status without reveal: %+v", v)
	}
	owner.ok("GET", su+"?reveal=true", nil, &v)
	if v.User != "root" || v.Password != "hunter22" {
		t.Fatalf("reveal: %+v", v)
	}
	owner.ok("POST", su+"/run", map[string]any{}, &v)
	if !v.Found || v.Source.Type != "command" || v.User != "admin" || v.Password != "s3cret" {
		t.Fatalf("command run: %+v", v)
	}

	var a struct{ Items []struct{ Action string } }
	owner.ok("GET", "/v1/audit?action=superuser.", nil, &a)
	got := map[string]int{}
	for _, it := range a.Items {
		got[it.Action]++
	}
	if got["superuser.revealed"] != 1 || got["superuser.command_run"] != 1 {
		t.Fatalf("audit (a reveal and a run, the plain lookup not): %v", got)
	}

	viewer := h.user(owner, "viewer@example.com", "user")
	var who struct{ User struct{ ID string } }
	viewer.ok("GET", "/v1/session", nil, &who)
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+who.User.ID, map[string]any{"role": "viewer"}, nil)
	if pr := viewer.fails(403, "forbidden", "GET", su+"?reveal=true", nil); !strings.Contains(pr.Detail, "edit") {
		t.Fatalf("viewer: %+v", pr)
	}
	viewer.fails(403, "forbidden", "POST", su+"/run", map[string]any{})
}
