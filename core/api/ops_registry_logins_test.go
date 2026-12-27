package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type regLogin struct {
	ID, Scope, ScopeID, Host, Path, Username, Hint, Place string
	Check                                                 *struct{ OK bool }
	Uses                                                  []struct{ ProjectName, Name, Image string }
}

type regLogins struct {
	Items  []regLogin
	Places []struct {
		Scope, ScopeID, Name string
		Manage               bool
	}
	GitHub bool
	For    *struct{ Host, LoginID, Problem string }
}

// A registry that takes one password: "right". Every image there is private.
func privateHub(t *testing.T, h *harness) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != "right-token-0123456789" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
	}))
	t.Cleanup(srv.Close)
	var ups []any
	for _, n := range []string{"ghcr.io", "docker.io"} {
		ups = append(ups, map[string]any{"name": n, "url": srv.URL, "enabled": true})
	}
	set(t, h, "registry.mirror.upstreams", ups)
}

// Who may do what, which service uses which login, and that no answer and no
// audit entry ever holds a token.
func TestRegistryLoginsAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	privateHub(t, h)
	owner := h.setupOwner()
	const token = "right-token-0123456789"
	shop := owner.project("shop")
	eve := h.user(owner, "eve@example.com", "user")

	see := func(res *http.Response) string {
		t.Helper()
		b, _ := io.ReadAll(res.Body)
		if strings.Contains(string(b), token) {
			t.Fatalf("the token came back: %s", b)
		}
		return string(b)
	}
	p := owner.fails(422, "registry_check_failed", "POST", "/v1/registry-logins", map[string]any{"host": "ghcr.io", "username": "me", "token": "wrong"})
	if p.Title == "" || p.Detail == "" {
		t.Errorf("a refusal without a way out: %+v", p)
	}
	var added struct{ Login regLogin }
	see(owner.do("POST", "/v1/registry-logins", map[string]any{"host": "ghcr.io", "username": "me", "token": token, "image": "ghcr.io/acme/web:1"}, &added))
	all := added.Login
	see(owner.do("POST", "/v1/registry-logins", map[string]any{"scope": "project", "scopeId": shop.Project.ID, "host": "docker.io", "username": "own", "token": token}, &added))
	own := added.Login
	if all.ID == "" || own.ScopeID != shop.Project.ID {
		t.Fatalf("%+v %+v", all, own)
	}

	var l regLogins
	see(owner.do("GET", "/v1/registry-logins?uses=true&image=ghcr.io/acme/web:1&projectId="+shop.Project.ID, nil, &l))
	if len(l.Items) != 2 || l.Items[0].ID != own.ID || l.For == nil || l.For.LoginID != all.ID || l.For.Problem != "" || !l.GitHub {
		t.Fatalf("%+v", l)
	}

	// Somebody else sees that this Kild has a login, not whose, and no project's.
	l = regLogins{}
	eve.ok("GET", "/v1/registry-logins?uses=true", nil, &l)
	if len(l.Items) != 1 || l.Items[0].Username != "" || l.Items[0].Hint != "" || len(l.Items[0].Uses) != 0 || l.Places[0].Manage {
		t.Errorf("a stranger sees %+v", l)
	}
	eve.fails(404, "not_found", "GET", "/v1/registry-logins?projectId="+shop.Project.ID, nil)
	body := map[string]any{"host": "ghcr.io", "username": "x", "token": "y", "skipCheck": true}
	eve.fails(403, "forbidden", "POST", "/v1/registry-logins", body)
	eve.fails(403, "forbidden", "POST", "/v1/registry-logins/check", body)
	eve.fails(403, "forbidden", "POST", "/v1/registry-logins/github", map[string]any{})
	eve.fails(403, "forbidden", "PATCH", "/v1/registry-logins/"+all.ID, map[string]any{"token": "y"})
	eve.fails(403, "forbidden", "DELETE", "/v1/registry-logins/"+all.ID, nil)
	eve.fails(404, "not_found", "DELETE", "/v1/registry-logins/"+own.ID, nil)
	eve.fails(403, "forbidden", "GET", "/v1/registry-logins/old", nil)
	eve.fails(403, "forbidden", "POST", "/v1/registry-logins/old/move", nil)
	mine := eve.project("mine")
	eve.ok("POST", "/v1/registry-logins", map[string]any{"scope": "project", "scopeId": mine.Project.ID, "host": "ghcr.io", "username": "eve", "token": token}, nil)
	h.client().fails(401, "unauthenticated", "GET", "/v1/registry-logins", nil)

	// A project's logins go with it.
	owner.ok("DELETE", "/v1/projects/"+shop.Project.ID+"?confirm=shop", nil, nil)
	owner.fails(404, "not_found", "POST", "/v1/registry-logins/"+own.ID+"/check", nil)

	see(owner.do("PATCH", "/v1/registry-logins/"+all.ID, map[string]any{"path": "acme"}, nil))
	see(owner.do("POST", "/v1/registry-logins/"+all.ID+"/check", nil, nil))
	if res := owner.do("DELETE", "/v1/registry-logins/"+all.ID, nil, nil); res.StatusCode != 204 {
		t.Errorf("remove: %d", res.StatusCode)
	}
	var log struct{ Items []struct{ Action string } }
	see(owner.do("GET", "/v1/audit?limit=200", nil, &log))
	for _, want := range []string{"added", "changed", "removed"} {
		if !slices.ContainsFunc(log.Items, func(e struct{ Action string }) bool { return e.Action == "registry.login."+want }) {
			t.Errorf("no audit entry for %s: %+v", want, log.Items)
		}
	}
}

// A login that is used is named with its users once the service is deployed.
func TestRegistryLoginUses(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	privateHub(t, h)
	owner := h.setupOwner()
	shop := owner.project("shop")
	env := "/v1/environments/" + shop.Environment.ID
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "web", "kind": "service", "source": map[string]string{"image": "ghcr.io/acme/web:1"}}}, nil)
	owner.ok("POST", "/v1/registry-logins", map[string]any{"host": "ghcr.io", "username": "me", "token": "x", "skipCheck": true}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var l regLogins
	owner.ok("GET", "/v1/registry-logins?uses=true", nil, &l)
	if len(l.Items) != 1 || len(l.Items[0].Uses) != 1 || l.Items[0].Uses[0].Name != "web" || l.Items[0].Uses[0].ProjectName != "shop" {
		t.Errorf("%+v", l.Items)
	}
}

// The setting for the pull-through cache moves into the list and is emptied; what cannot be moved stays, with the reason.
func TestMoveOldRegistryLogins(t *testing.T) {
	h := newHarness(t)
	privateHub(t, h)
	owner := h.setupOwner()
	set(t, h, "registry.mirror.logins", `{"auths":{"ghcr.io":{"username":"me","password":"right-token-0123456789"}}}`)
	var old struct {
		Items []struct {
			ID, Problem string
			Hosts       []string
		}
	}
	owner.ok("GET", "/v1/registry-logins/old", nil, &old)
	if len(old.Items) != 1 || !slices.Equal(old.Items[0].Hosts, []string{"ghcr.io"}) || old.Items[0].Problem != "" {
		t.Fatalf("%+v", old)
	}
	var moved struct {
		Added []regLogin
		Left  []json.RawMessage
	}
	owner.ok("POST", "/v1/registry-logins/old/move", nil, &moved)
	if len(moved.Added) != 1 || len(moved.Left) != 0 {
		t.Fatalf("%+v", moved)
	}
	owner.ok("GET", "/v1/registry-logins/old", nil, &old)
	if len(old.Items) != 0 {
		t.Errorf("the setting stayed: %+v", old)
	}
	// Another login for the same registry: nothing is lost.
	set(t, h, "registry.mirror.logins", `{"auths":{"ghcr.io":{"username":"me","password":"another"}}}`)
	owner.ok("POST", "/v1/registry-logins/old/move", nil, &moved)
	owner.ok("GET", "/v1/registry-logins/old", nil, &old)
	if len(moved.Left) != 1 || len(old.Items) != 1 {
		t.Errorf("left %s, old %+v", moved.Left, old)
	}
}
