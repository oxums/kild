package api_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/config"
)

// oidcIssuer is a fake OIDC provider: discovery + JWKS, RS256.
type oidcIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newOIDCIssuer(t *testing.T) *oidcIssuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	o := &oidcIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": o.srv.URL, "jwks_uri": o.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

func (o *oidcIssuer) token(t *testing.T, over map[string]any) string {
	c := map[string]any{"iss": o.srv.URL, "aud": "kild", "sub": "repo:acme/shop:environment:production", "exp": time.Now().Add(5 * time.Minute).Unix(),
		"iat": time.Now().Unix(), "repository": "acme/shop", "repository_owner_id": "42", "environment": "production"}
	for k, v := range over {
		c[k] = v
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: o.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	obj, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := obj.CompactSerialize()
	return raw
}

type apiTok struct {
	Token struct {
		ID, Type, ProjectID, EnvironmentID string
		ExpiresAt                          time.Time
		RevokedAt                          *time.Time
	}
	Secret   string
	Previous struct {
		ExpiresAt time.Time
		RevokedAt *time.Time
	}
}

func (h *harness) bearer(secret string) *client {
	c := h.client()
	c.hdr.Set("Authorization", "Bearer "+secret)
	return c
}

func postForm(t *testing.T, h *harness, form url.Values) (int, map[string]any, http.Header) {
	t.Helper()
	res, err := http.Post(h.srv.URL+"/v1/tokens/exchange", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("exchange answer %s: %v", raw, err)
	}
	return res.StatusCode, out, res.Header
}

func TestTokenTypesRotationAndFederationThroughAPI(t *testing.T) {
	h := newHarness(t)
	for k, v := range map[string]any{"outbound.allowed_hosts": "127.0.0.0/8", "tokens.federation.allow_http_issuers": true} {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	owner := h.setupOwner()
	p := owner.project("shop")
	exp := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)

	// Types: a deploy token reads and deploys its environment only; a project token binds a whole project.
	var dep, prj apiTok
	owner.fails(422, "", "POST", "/v1/me/tokens", map[string]any{"type": "dep", "name": "ci", "expiresAt": exp})
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "dep", "name": "ci", "environmentId": p.Environment.ID, "expiresAt": exp}, &dep)
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "all", "projectId": p.Project.ID, "expiresAt": exp}, &prj)
	if dep.Token.Type != "dep" || dep.Token.ProjectID != p.Project.ID || prj.Token.EnvironmentID != "" {
		t.Fatalf("created: %+v %+v", dep.Token, prj.Token)
	}
	h.bearer(dep.Secret).ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, nil)
	h.bearer(dep.Secret).fails(404, "not_found", "GET", "/v1/projects/"+p.Project.ID, nil)
	h.bearer(prj.Secret).ok("GET", "/v1/projects/"+p.Project.ID, nil, nil)

	var opts struct {
		Limits struct {
			GraceSeconds    int
			DefaultAudience string
		}
		Scopes []struct{ Scope string }
	}
	owner.ok("GET", "/v1/token-options", nil, &opts)
	if opts.Limits.GraceSeconds != 3600 || opts.Limits.DefaultAudience != "kild" || len(opts.Scopes) == 0 {
		t.Fatalf("options: %+v", opts)
	}

	// Rotation: the old secret keeps working for the grace period.
	var rot apiTok
	owner.ok("POST", "/v1/me/tokens/"+dep.Token.ID+"/rotate", map[string]any{"graceSeconds": 120}, &rot)
	if rot.Secret == "" || rot.Token.ID == dep.Token.ID || time.Until(rot.Previous.ExpiresAt) > 2*time.Minute {
		t.Fatalf("rotate: %+v", rot)
	}
	h.bearer(dep.Secret).ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, nil)
	h.bearer(rot.Secret).ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, nil)
	var rot2 apiTok
	h.bearer(rot.Secret).ok("POST", "/v1/me/tokens/"+rot.Token.ID+"/rotate", map[string]any{"graceSeconds": 0}, &rot2) // a token rotates itself
	h.bearer(rot.Secret).fails(401, "unauthenticated", "GET", "/v1/environments/"+p.Environment.ID+"/view", nil)
	owner.fails(409, "token_revoked", "POST", "/v1/me/tokens/"+rot.Token.ID+"/rotate", map[string]any{})

	// Trust rules: CRUD, refusals, typed delete confirmation.
	iss := newOIDCIssuer(t)
	owner.fails(422, "", "POST", "/v1/projects/"+p.Project.ID+"/token-trusts", map[string]any{"name": "all of github", "issuer": "https://token.actions.githubusercontent.com", "subject": "*"})
	var tr struct{ ID, Audience string }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/token-trusts", map[string]any{"name": "prod", "provider": "custom", "issuer": iss.srv.URL,
		"subject": "repo:*:environment:production", "claims": map[string]string{"repository": "acme/shop"}, "environmentId": p.Environment.ID, "scopes": []string{"deploy", "read"}}, &tr)
	if tr.ID == "" || tr.Audience != "kild" || len(owner.audited("action=token.trust_created")) != 1 {
		t.Fatalf("trust: %+v", tr)
	}
	var list []struct{ ID string }
	owner.ok("GET", "/v1/projects/"+p.Project.ID+"/token-trusts", nil, &list)
	if len(list) != 1 {
		t.Fatalf("trusts: %+v", list)
	}
	var test struct {
		Match  bool
		Checks []struct {
			Condition string
			Pass      bool
		}
	}
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/token-trusts/test", map[string]any{"trustId": tr.ID, "token": iss.token(t, nil), "verify": true}, &test)
	if !test.Match || test.Checks[0].Condition != "signature" {
		t.Fatalf("test: %+v", test)
	}

	// Exchange (RFC 8693), form-encoded: the issued token deploys the bound environment.
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {iss.token(t, nil)},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"}}
	status, out, hdr := postForm(t, h, form)
	if status != 200 || out["token_type"] != "Bearer" || out["issued_token_type"] != "urn:ietf:params:oauth:token-type:access_token" ||
		hdr.Get("Cache-Control") != "no-store" || out["expires_in"].(float64) < 800 {
		t.Fatalf("exchange: %d %v", status, out)
	}
	fed := h.bearer(out["access_token"].(string))
	fed.ok("GET", "/v1/environments/"+p.Environment.ID+"/view", nil, nil)
	fed.fails(403, "forbidden", "POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "x", "expiresAt": exp})

	// JSON works too; errors follow RFC 6749 §5.2 and explain the fix.
	var bad map[string]any
	res := h.client().do("POST", "/v1/tokens/exchange", map[string]any{"grant_type": "urn:ietf:params:oauth:grant-type:token-exchange",
		"subject_token": iss.token(t, map[string]any{"aud": "other"}), "subject_token_type": "urn:ietf:params:oauth:token-type:id_token"}, &bad)
	if res.StatusCode != 400 || bad["error"] != "invalid_grant" || !strings.Contains(bad["error_description"].(string), "Fix:") {
		t.Fatalf("json exchange error: %d %v", res.StatusCode, bad)
	}
	status, out, _ = postForm(t, h, url.Values{"grant_type": {"password"}})
	if status != 400 || out["error"] != "unsupported_grant_type" {
		t.Fatalf("grant type: %d %v", status, out)
	}

	// Two rules match: 409 lists them.
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/token-trusts", map[string]any{"name": "any", "issuer": iss.srv.URL, "subject": "repo:*", "claims": map[string]string{"repository": "acme/*"}}, nil)
	form.Set("subject_token", iss.token(t, nil))
	status, out, _ = postForm(t, h, form)
	if status != 409 || out["error"] != "invalid_target" || len(out["kild_matches"].([]any)) != 2 {
		t.Fatalf("multiple rules: %d %v", status, out)
	}
	form.Set("trust_id", tr.ID)
	if status, out, _ = postForm(t, h, form); status != 200 || out["kild_trust_id"] != tr.ID {
		t.Fatalf("trust_id: %d %v", status, out)
	}

	owner.fails(428, "confirmation_required", "DELETE", "/v1/projects/"+p.Project.ID+"/token-trusts/"+tr.ID, nil)
	if res := owner.do("DELETE", "/v1/projects/"+p.Project.ID+"/token-trusts/"+tr.ID+"?confirm=prod", nil, nil); res.StatusCode != 204 {
		t.Fatalf("delete trust: %d", res.StatusCode)
	}

	// Documented in OpenAPI.
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		}
	}
	owner.ok("GET", "/v1/openapi.json", nil, &spec)
	for path, method := range map[string]string{"/v1/tokens/exchange": "post", "/v1/me/tokens/{id}/rotate": "post", "/v1/projects/{id}/token-trusts/test": "post"} {
		if spec.Paths[path][method].OperationID == "" {
			t.Errorf("%s %s missing from OpenAPI", method, path)
		}
	}
}
