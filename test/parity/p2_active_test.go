package parity

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// P2 items whose base already exists. The rest of P2 is in p2_pending_test.go.

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestEnvsCreate(t *testing.T) {
	c := item(t, "envs.create")
	p := newProject(t, c)
	p.live(t, "web", nil, map[string]string{"MODE": "prod"})
	p.apply(t, false, "prod")
	var staging struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/environments", map[string]string{"name": "staging"}, &staging)
	other := project{ID: p.ID, Env: staging.ID, c: c}
	if v := other.view(t); len(v.Resources) != 0 {
		t.Fatalf("a new environment starts with %d resources", len(v.Resources))
	}
	id := other.live(t, "web", nil, map[string]string{"MODE": "staging"})
	other.apply(t, false, "staging")
	if got, _ := other.resolved(t, id); got["MODE"].Value != "staging" || got["KILD_ENVIRONMENT_NAME"].Value != "staging" {
		t.Fatalf("staging resolves MODE=%q env=%q", got["MODE"].Value, got["KILD_ENVIRONMENT_NAME"].Value)
	}
	if n := len(p.view(t).Resources); n != 1 {
		t.Fatalf("production has %d resources after editing staging", n)
	}
}

func TestTeamsRoles(t *testing.T) {
	c := item(t, "teams.roles")
	email := "member-" + time.Now().Format("150405.000") + "@parity.test"
	c.ok(t, "POST", "/v1/users", map[string]string{"email": email, "password": "correct horse battery staple", "role": "user"}, nil)
	m := newClient(c.base)
	m.ok(t, "POST", "/v1/session", map[string]string{"email": email, "password": "correct horse battery staple"}, nil)
	var me struct{ Role string }
	m.ok(t, "GET", "/v1/me", nil, &me)
	if me.Role != "user" {
		t.Fatalf("role %q", me.Role)
	}
	m.fails(t, 403, "", "POST", "/v1/users", map[string]string{"email": "x-" + email, "password": "correct horse battery staple"})
	m.fails(t, 403, "", "GET", "/v1/admin/doctor", nil)
	// The owner's project is not the member's.
	p := newProject(t, c)
	code, _, _, err := m.raw("GET", p.envPath()+"/view", nil)
	if err != nil || (code != 403 && code != 404) {
		t.Fatalf("a member read the owner's environment: %d %v", code, err)
	}
}

func TestStorageVolumeAttach(t *testing.T) {
	c := item(t, "storage.volume-attach")
	p := newProject(t, c)
	vol := p.create(t, map[string]any{"name": "uploads", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}})
	web := p.service(t, "web", nil, nil)
	p.update(t, web, map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "/data"}}})
	c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "relative"}}}})
	p.deployOne(t, web)
	r := p.view(t).res(t, web)
	if len(r.Volumes) != 1 || r.Volumes[0].ID != vol || r.Volumes[0].MountPath != "/data" {
		t.Fatalf("volumes after deploying: %+v", r.Volumes)
	}
}

func TestApiOpenapi(t *testing.T) {
	c := item(t, "api.openapi")
	var spec struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	c.ok(t, "GET", "/v1/openapi.json", nil, &spec)
	if !strings.HasPrefix(spec.OpenAPI, "3.1") {
		t.Fatalf("openapi %q, want 3.1", spec.OpenAPI)
	}
	// Every endpoint these parity tests use is documented.
	for _, path := range []string{"/v1/projects", "/v1/environments/{id}/changeset/changes", "/v1/environments/{id}/changeset/apply",
		"/v1/environments/{id}/view", "/v1/resources/{id}/variables/resolved", "/v1/resources/{id}/logs", "/v1/resources/{id}/logs/stream",
		"/v1/resources/{id}/metrics", "/v1/me/tokens", "/v1/environments/{id}/document", "/v1/live", "/v1/live/stream"} {
		if spec.Paths[path] == nil {
			t.Errorf("%s is not in the OpenAPI document", path)
		}
	}
}

var tokenFormat = regexp.MustCompile(`^kild_pat_[A-Za-z0-9]+_[A-Za-z0-9]+$`)

func TestApiPersonalToken(t *testing.T) {
	c := item(t, "api.personal-token")
	var tok struct {
		Token  struct{ ID, Hint string }
		Secret string
	}
	c.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "parity", "expiresAt": time.Now().Add(time.Hour)}, &tok)
	if !tokenFormat.MatchString(tok.Secret) {
		t.Errorf("token %q is not kild_pat_<random>_<checksum>", tok.Secret)
	}
	b := c.withToken(tok.Secret)
	var me struct{ Email string }
	b.ok(t, "GET", "/v1/me", nil, &me)
	if me.Email != "owner@parity.test" {
		t.Fatalf("the token acts as %q", me.Email)
	}
	// D54: an every-scope personal token may mint tokens, but none that outlive it
	b.fails(t, 422, "", "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "child", "expiresAt": time.Now().Add(2 * time.Hour)})
	b.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "child", "expiresAt": time.Now().Add(30 * time.Minute)}, nil)
	c.fails(t, 422, "", "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "forever"}) // expiry is mandatory
	var list []struct{ ID, Hint string }
	c.ok(t, "GET", "/v1/me/tokens", nil, &list)
	if strings.Contains(toJSON(list), tok.Secret) {
		t.Fatal("listing tokens returns a secret")
	}
	c.ok(t, "DELETE", "/v1/me/tokens/"+tok.Token.ID, nil, nil)
	b.fails(t, 401, "", "GET", "/v1/me", nil)
}

func TestApiProjectToken(t *testing.T) {
	c := item(t, "api.project-token")
	p := newProject(t, c)
	q := newProject(t, c)
	var tok struct{ Secret string }
	c.ok(t, "POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "ci", "environmentId": p.Env, "expiresAt": time.Now().Add(time.Hour)}, &tok)
	if !strings.HasPrefix(tok.Secret, "kild_prj_") {
		t.Errorf("project token %q lacks the kild_prj_ prefix", tok.Secret)
	}
	b := c.withToken(tok.Secret)
	b.ok(t, "GET", p.envPath()+"/view", nil, nil)
	code, _, _, err := b.raw("GET", q.envPath()+"/view", nil)
	if err != nil || (code != 403 && code != 404) {
		t.Fatalf("a project token read another environment: %d %v", code, err)
	}
}

func TestIacDocument(t *testing.T) {
	c := item(t, "iac.document")
	p := newProject(t, c)
	p.service(t, "web", nil, map[string]string{"A": "1"})
	p.apply(t, false, "base")
	code, hdr, body, err := c.raw("GET", p.envPath()+"/document", nil)
	if err != nil || code != 200 || hdr.Get("ETag") == "" {
		t.Fatalf("GET document: %d %v etag %q", code, err, hdr.Get("ETag"))
	}
	var rev struct {
		Number   int64
		Document map[string]any
	}
	if err := json.Unmarshal(body, &rev); err != nil {
		t.Fatal(err)
	}
	etag := hdr.Get("ETag")
	var out struct{ Number int64 }
	c.ok(t, "PUT", p.envPath()+"/document", map[string]any{"document": rev.Document, "message": "round trip"}, &out, "If-Match: "+etag)
	if out.Number != rev.Number+1 {
		t.Fatalf("PUT made revision %d, want %d", out.Number, rev.Number+1)
	}
	err = c.call("PUT", p.envPath()+"/document", map[string]any{"document": rev.Document}, nil, "If-Match: "+etag)
	if e, ok := err.(*apiError); !ok || e.Status != 412 {
		t.Fatalf("a stale If-Match should answer 412, got %v", err)
	}
}
