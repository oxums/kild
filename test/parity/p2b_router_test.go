package parity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

// P2b router: rules, maintenance, error pages and uploaded certificates
// (core/router, docs/06-networking.md, D62). On kild dev the fake ingress
// runs the same rules over its synthetic traffic, so hit counts prove the
// rules reached the router.

type ruleHits struct {
	Hits map[string]uint64 `json:"hits"`
}

func routerService(t *testing.T, p project, name string, rules any) (id, host string) {
	host = strings.ToLower(name + "-" + p.ID[len(p.ID)-6:] + ".kild.localhost")
	cfg := map[string]any{"domains": []map[string]any{{"kind": "generated", "host": host, "port": 8080}}}
	if rules != nil {
		cfg["routerRules"] = rules
	}
	return p.service(t, name, cfg, nil), host
}

// wantStatus asserts an API error with this status.
func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var e *apiError
	if !errors.As(err, &e) || e.Status != status {
		t.Fatalf("want %d, got %v", status, err)
	}
}

func TestRouterRules(t *testing.T) {
	c := item(t, "router.rules")
	p := newProject(t, c)
	id, host := routerService(t, p, "edge", []map[string]any{
		{"id": "deny-all", "name": "Block everything", "then": map[string]any{"type": "block", "status": 451}},
	})

	// Refused when staged: a bad regex and a protected header.
	err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"routerRules": []map[string]any{{"id": "x", "when": map[string]any{"field": "path", "op": "regex", "value": "("}, "then": map[string]any{"type": "block"}}},
	}}}, nil)
	wantStatus(t, err, 422)
	err = c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"routerRules": []map[string]any{{"id": "x", "then": map[string]any{"type": "headers", "headers": []map[string]any{{"where": "request", "name": "Host", "value": "other"}}}}},
	}}}, nil)
	wantStatus(t, err, 422)

	var format struct {
		Actions []string `json:"actions"`
		Limits  struct {
			MaxRules int `json:"maxRules"`
		} `json:"limits"`
	}
	c.ok(t, "GET", "/v1/router/format?project="+p.ID, nil, &format)
	if !slices.Contains(format.Actions, "redirect") || format.Limits.MaxRules == 0 {
		t.Fatalf("format: %+v", format)
	}

	p.deployOne(t, id)

	// Try a draft: rules see earlier rewrites; the applied rule decides otherwise.
	var try struct {
		Valid  bool `json:"valid"`
		Result struct {
			Outcome, DecidedBy, Location string
			Status                       int
		} `json:"result"`
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/router/try", map[string]any{"request": map[string]any{"url": "https://" + host + "/admin"}}, &try)
	if !try.Valid || try.Result.Outcome != "block" || try.Result.DecidedBy != "deny-all" || try.Result.Status != 451 {
		t.Fatalf("try applied: %+v", try)
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/router/try", map[string]any{
		"rules":   []map[string]any{{"id": "old", "then": map[string]any{"type": "redirect", "status": 308, "pattern": "^/old/(.*)$", "location": "/new/$1"}}},
		"request": map[string]any{"url": "/old/a"},
	}, &try)
	if try.Result.Outcome != "redirect" || try.Result.Location != "/new/a" || try.Result.Status != 308 {
		t.Fatalf("try draft: %+v", try)
	}

	// The router ran it: access logs name the rule.
	var hits ruleHits
	eventually(t, func() string { return "no hits for deny-all: " + toJSON(hits) }, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/router/hits?hours=1", nil, &hits)
		return hits.Hits["deny-all"] > 0
	})
}

func TestRouterMaintenance(t *testing.T) {
	c := item(t, "router.maintenance")
	p := newProject(t, c)
	id, _ := routerService(t, p, "shop", nil)
	p.deployOne(t, id)

	on := map[string]any{"enabled": true, "message": "Upgrading the database", "bypass": []string{"192.0.2.7"}}
	wantStatus(t, c.call("PUT", "/v1/resources/"+id+"/maintenance", on, nil), 428)
	on["confirm"] = true
	var m struct {
		Active bool     `json:"active"`
		Bypass []string `json:"bypass"`
	}
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", on, &m)
	if !m.Active || len(m.Bypass) != 1 || m.Bypass[0] != "192.0.2.7/32" {
		t.Fatalf("maintenance on: %+v", m)
	}
	var hits ruleHits
	eventually(t, func() string { return "the router never served the maintenance page: " + toJSON(hits) }, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/router/hits?hours=1", nil, &hits)
		return hits.Hits["maintenance"] > 0
	})

	// A schedule that already ended is off; switching off needs no confirm.
	past := time.Now().Add(-time.Hour)
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": true, "confirm": true, "startsAt": past.Add(-time.Hour), "endsAt": past}, &m)
	if m.Active {
		t.Error("a window in the past is not active")
	}
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": false}, &m)
	if m.Active {
		t.Error("still active after switching off")
	}
}

// Team members get through maintenance (D66): the project default comes from
// router.maintenance.allow_team, the service can override it, and a link is
// minted per request; switching maintenance on again makes a new secret.
func TestRouterMaintenanceTeam(t *testing.T) {
	c := item(t, "router.maintenance-team")
	p := newProject(t, c)
	id, host := routerService(t, p, "admin", nil)
	p.deployOne(t, id)
	type view struct {
		Active          bool   `json:"active"`
		TeamBypass      bool   `json:"teamBypass"`
		TeamDefault     bool   `json:"teamDefault"`
		TeamDefaultFrom string `json:"teamDefaultFrom"`
	}
	var link struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	mint := "/v1/resources/" + id + "/maintenance/bypass-link"
	wantStatus(t, c.call("POST", mint, nil, nil), 409) // maintenance is off

	var v view
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": true, "confirm": true, "allowTeam": false}, &v)
	if !v.Active || v.TeamBypass {
		t.Fatalf("allowTeam false: %+v", v)
	}
	wantStatus(t, c.call("POST", mint, nil, nil), 409) // team bypass is off

	// Inherited: the project turns it on.
	c.ok(t, "PUT", "/v1/config/project/router.maintenance.allow_team?id="+p.ID, map[string]any{"value": true}, nil)
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": true, "confirm": true}, &v)
	if !v.TeamBypass || !v.TeamDefault || v.TeamDefaultFrom != "project" {
		t.Fatalf("inherited from the project: %+v", v)
	}
	c.ok(t, "POST", mint+"?path=/admin%3Ftab%3D1", nil, &link)
	secret := func() string {
		_, q, _ := strings.Cut(link.URL, "kild_bypass=")
		q, _, _ = strings.Cut(q, "&")
		return q
	}
	first := secret()
	if !strings.HasPrefix(link.URL, "https://"+host+"/admin?") || !strings.Contains(link.URL, "tab=1") || len(first) < 22 || !link.ExpiresAt.After(time.Now()) {
		t.Fatalf("link: %+v", link)
	}
	// Editing while on keeps links working; off and on again ends them.
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": true, "confirm": true, "message": "Still upgrading"}, &v)
	c.ok(t, "POST", mint, nil, &link)
	if secret() != first {
		t.Error("editing maintenance while on changed the team secret")
	}
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": false}, &v)
	wantStatus(t, c.call("POST", mint, nil, nil), 409)
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": true, "confirm": true}, &v)
	c.ok(t, "POST", mint, nil, &link)
	if secret() == first {
		t.Error("switching maintenance on again kept the old team secret")
	}
	// The secret never shows in the maintenance view.
	var raw map[string]any
	c.ok(t, "GET", "/v1/resources/"+id+"/maintenance", nil, &raw)
	if strings.Contains(toJSON(raw), secret()) {
		t.Error("the maintenance view leaks the team secret")
	}
	c.ok(t, "PUT", "/v1/resources/"+id+"/maintenance", map[string]any{"enabled": false}, &v)
}

func TestRouterErrorPages(t *testing.T) {
	c := item(t, "router.error-pages")
	p := newProject(t, c)
	page := "<h1>{{service}} is resting</h1>"
	var got struct {
		UpstreamError string `json:"upstreamError"`
	}
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/error-pages", map[string]any{"upstreamError": page}, &got)
	c.ok(t, "GET", "/v1/projects/"+p.ID+"/error-pages", nil, &got)
	if got.UpstreamError != page {
		t.Fatalf("project page: %+v", got)
	}
	err := c.call("PUT", "/v1/projects/"+p.ID+"/error-pages", map[string]any{"maintenance": strings.Repeat("x", 100<<10)}, nil)
	if err == nil {
		t.Fatal("an oversized page was accepted")
	}
	// Per service, in config: staged like any other setting.
	routerService(t, p, "web", nil)
	err = c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "big", "kind": "service",
		"source": map[string]string{"image": "nginx:1"}, "config": map[string]any{"errorPages": map[string]any{"deploying": strings.Repeat("x", 100<<10)}}}}, nil)
	wantStatus(t, err, 422)
}

func selfSignedPEM(t *testing.T, host string, notAfter time.Time) (cert, key string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
}

func TestRouterCertificates(t *testing.T) {
	c := item(t, "router.certificates")
	p := newProject(t, c)
	id, host := routerService(t, p, "secure", nil)
	cert, key := selfSignedPEM(t, host, time.Now().Add(90*24*time.Hour))
	_, otherKey := selfSignedPEM(t, host, time.Now().Add(time.Hour))

	wantStatus(t, c.call("POST", "/v1/projects/"+p.ID+"/certificates", map[string]any{"certificate": cert, "privateKey": otherKey}, nil), 422)
	type certView struct {
		ID       string   `json:"id"`
		Hosts    []string `json:"hosts"`
		InUse    []string `json:"inUse"`
		Warnings []string `json:"warnings"`
	}
	var up certView
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/certificates", map[string]any{"certificate": cert, "privateKey": key}, &up)
	if up.ID == "" || !slices.Contains(up.Hosts, host) || len(up.Warnings) == 0 {
		t.Fatalf("upload: %+v (a self-signed certificate is accepted with a warning)", up)
	}

	// Serving: the route that covers the host uses it.
	p.deployOne(t, id)
	var list []certView
	eventually(t, func() string { return "the certificate never served " + host + ": " + toJSON(list) }, func() bool {
		c.ok(t, "GET", "/v1/projects/"+p.ID+"/certificates", nil, &list)
		return len(list) == 1 && slices.Contains(list[0].InUse, host)
	})

	// A signing request made in Kild keeps the key on the server.
	var req struct {
		ID      string `json:"id"`
		Pending bool   `json:"pending"`
		CSR     string `json:"csr"`
	}
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/certificates/requests", map[string]any{"hosts": []string{"*.example.com"}}, &req)
	if !req.Pending || !strings.Contains(req.CSR, "CERTIFICATE REQUEST") {
		t.Fatalf("csr: %+v", req)
	}

	wantStatus(t, c.call("DELETE", "/v1/certificates/"+up.ID, nil, nil), 428)
	c.ok(t, "DELETE", "/v1/certificates/"+up.ID+"?confirm=true", nil, nil)
	c.ok(t, "GET", "/v1/projects/"+p.ID+"/certificates", nil, &list)
	if len(list) != 1 || list[0].ID != req.ID {
		t.Fatalf("after delete: %+v", list)
	}
}
