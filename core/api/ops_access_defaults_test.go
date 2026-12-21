package api_test

import (
	"strings"
	"testing"
	"time"
)

type dfltScope struct {
	Kind, ID, Name, WorkspaceID  string
	Set, PreviewsOnly, CanManage bool
	Default                      *struct {
		PreviewsOnly bool
		Policy       struct{ Protected bool }
	}
}

type dfltList struct {
	Scopes  []dfltScope
	Next    string
	Ready   struct{ ReservedPath string }
	Suggest []string
}

func (l dfltList) at(kind, id string) *dfltScope {
	for i, r := range l.Scopes {
		if r.Kind == kind && r.ID == id {
			return &l.Scopes[i]
		}
	}
	return nil
}

// Default access policies at the three scopes (D313): the same routes and
// rights at each, a question before a change that opens or closes everything
// below, and a service that says which one it follows.
func TestAccessDefaultScopes(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	ws, pid := p.Project.WorkspaceID, p.Project.ID
	id, _ := owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "web", "deploy": false}, nil)
	password := map[string]any{"protected": true, "methods": map[string]any{"password": true}}
	inst, wsp, prj := "/v1/instance/access-default", "/v1/workspaces/"+ws+"/access-default", "/v1/projects/"+pid+"/access-default"

	type view struct {
		Policy      struct{ Protected bool }
		Own         bool
		FromDefault bool
		Default     *struct{ PreviewsOnly bool }
		DefaultFrom *struct{ Kind, ID, Name string }
	}
	follows := func(kind string, protected bool) {
		t.Helper()
		var v view
		owner.ok("GET", "/v1/resources/"+id+"/access", nil, &v)
		got := ""
		if v.DefaultFrom != nil {
			got = v.DefaultFrom.Kind
			if v.DefaultFrom.Name == "" {
				t.Fatal("the scope is named")
			}
		}
		if got != kind || v.Policy.Protected != protected || v.FromDefault != (kind != "") || (v.Default != nil) != (kind != "") {
			t.Fatalf("follows %q protected %v, want %q %v: %+v", got, v.Policy.Protected, kind, protected, v)
		}
	}
	follows("", false)
	for _, sc := range []struct{ kind, path string }{{"instance", inst}, {"workspace", wsp}} {
		if pr := owner.fails(428, "confirmation_required", "PUT", sc.path, map[string]any{"policy": password, "previewsOnly": false}); !strings.Contains(pr.Detail, "sign in") {
			t.Fatalf("it says what happens: %q", pr.Detail)
		}
		var d *struct{ PreviewsOnly bool }
		if owner.ok("GET", sc.path, nil, &d); d != nil {
			t.Fatal("a refused change is not stored")
		}
		owner.ok("PUT", sc.path, map[string]any{"policy": password, "previewsOnly": true}, nil) // previews only: nothing in use changes
		if owner.ok("GET", sc.path, nil, &d); d == nil || !d.PreviewsOnly {
			t.Fatalf("stored: %+v", d)
		}
		owner.ok("PUT", sc.path+"?confirm=true", map[string]any{"policy": password, "previewsOnly": false}, nil)
		follows(sc.kind, true)
		owner.ok("PUT", sc.path, map[string]any{"policy": map[string]any{"protected": true, "methods": map[string]any{"tokens": true}}, "previewsOnly": false}, nil) // still protected
		owner.fails(428, "confirmation_required", "PUT", sc.path, map[string]any{"policy": map[string]any{"protected": false, "methods": map[string]any{}}, "previewsOnly": false})
		owner.ok("DELETE", sc.path+"?confirm=true", nil, nil)
		follows("", false)
	}
	// Under a protected instance a public workspace default opens services, so it asks; a protected one changes nothing.
	owner.ok("PUT", inst+"?confirm=true", map[string]any{"policy": password, "previewsOnly": false}, nil)
	public := map[string]any{"protected": false, "methods": map[string]any{}}
	for _, previews := range []bool{true, false} {
		if pr := owner.fails(428, "confirmation_required", "PUT", wsp, map[string]any{"policy": public, "previewsOnly": previews}); !strings.Contains(pr.Detail, "become public") {
			t.Fatalf("it says what happens: %q", pr.Detail)
		}
	}
	owner.ok("PUT", wsp, map[string]any{"policy": password, "previewsOnly": false}, nil)
	follows("workspace", true)
	// The project's own route is as it was: no question on PUT.
	owner.ok("PUT", prj, map[string]any{"policy": map[string]any{"protected": false, "methods": map[string]any{}}, "previewsOnly": false}, nil)
	follows("project", false)
	owner.fails(428, "confirmation_required", "DELETE", prj, nil)
	owner.ok("DELETE", prj+"?confirm=true", nil, nil)
	follows("workspace", true)
	// A default this instance can't run is refused with the setting to fix.
	if pr := owner.fails(422, "", "PUT", inst+"?confirm=true", map[string]any{"previewsOnly": false, "policy": map[string]any{"protected": true, "methods": map[string]any{"kild": map[string]any{}}}}); !strings.Contains(pr.Detail, "server.public_url") || strings.Contains(pr.Detail, "stage again") {
		t.Fatalf("refusal: %q", pr.Detail)
	}

	// A project viewer reads the scopes above it by name, and manages none.
	bob := h.user(owner, "bob@example.com", "user")
	var bobMe struct{ User struct{ ID string } }
	bob.ok("GET", "/v1/session", nil, &bobMe)
	owner.ok("PUT", "/v1/projects/"+pid+"/members/"+bobMe.User.ID, map[string]any{"role": "viewer"}, nil)
	var l dfltList
	bob.ok("GET", "/v1/access-defaults?projectId="+pid, nil, &l)
	for _, k := range []struct{ kind, id string }{{"instance", ""}, {"workspace", ws}, {"project", pid}} {
		r := l.at(k.kind, k.id)
		if r == nil || r.CanManage || r.Default != nil || r.Set != (k.kind != "project") || r.Name == "" {
			t.Fatalf("bob's %s: %+v", k.kind, r)
		}
	}
	bob.fails(403, "admin_only", "GET", inst, nil)
	bob.fails(403, "admin_only", "PUT", inst+"?confirm=true", map[string]any{"policy": password, "previewsOnly": true})
	bob.fails(404, "", "GET", wsp, nil) // not a member: the workspace is not revealed
	bob.ok("GET", prj, nil, nil)
	bob.fails(403, "", "PUT", prj, map[string]any{"policy": password, "previewsOnly": true})
	bob.fails(403, "", "DELETE", prj+"?confirm=true", nil)
	// A stranger sees the instance and their own workspace only.
	eve := h.user(owner, "eve@example.com", "user")
	eve.fails(404, "", "GET", "/v1/access-defaults?projectId="+pid, nil)
	eve.ok("GET", "/v1/access-defaults", nil, &l)
	if l.at("workspace", ws) != nil || l.at("project", pid) != nil || l.at("instance", "") == nil {
		t.Fatalf("eve sees %+v", l.Scopes)
	}

	// The owner's overview, page by page: the scopes above come once.
	other := owner.project("blog").Project.ID
	owner.ok("GET", "/v1/access-defaults?limit=1", nil, &l)
	if r := l.at("workspace", ws); r == nil || !r.CanManage || r.Default == nil || !r.Default.Policy.Protected || l.Next == "" || len(l.Suggest) == 0 || l.Ready.ReservedPath == "" {
		t.Fatalf("overview: %+v", l)
	}
	next := l.Next
	l = dfltList{}
	owner.ok("GET", "/v1/access-defaults?limit=1&after="+next, nil, &l)
	if len(l.Scopes) != 1 || l.Scopes[0].Kind != "project" {
		t.Fatalf("second page: %+v", l.Scopes)
	}

	// A token bound to a project sees its project and nothing else.
	var tok apiTok
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "ci", "projectId": pid, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	ci := h.bearer(tok.Secret)
	l = dfltList{}
	ci.ok("GET", "/v1/access-defaults", nil, &l)
	if len(l.Scopes) != 1 || l.Scopes[0].ID != pid || l.Scopes[0].CanManage {
		t.Fatalf("the token sees %+v (not %s)", l.Scopes, other)
	}
	if res := ci.do("DELETE", inst+"?confirm=true", nil, nil); res.StatusCode != 403 {
		t.Fatalf("a project token on the instance: %d", res.StatusCode)
	}

	owner.fails(428, "confirmation_required", "DELETE", wsp, nil)
	owner.ok("DELETE", wsp+"?confirm=true", nil, nil)
	follows("instance", true)
	owner.ok("DELETE", inst+"?confirm=true", nil, nil)
	owner.ok("DELETE", inst+"?confirm=true", nil, nil) // twice is fine
	follows("", false)
	var log struct {
		Items []struct{ Action, TargetKind string }
	}
	owner.ok("GET", "/v1/audit?limit=200", nil, &log)
	seen := map[string]bool{}
	for _, e := range log.Items {
		seen[e.Action+" "+e.TargetKind] = true
	}
	for _, want := range []string{"access.default.set instance", "access.default.set workspace", "access.default.set project", "access.default.remove instance", "access.default.remove workspace", "access.default.remove project"} {
		if !seen[want] {
			t.Errorf("not audited: %s", want)
		}
	}
}
