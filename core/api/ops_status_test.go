package api_test

import (
	"io"
	"strings"
	"testing"
	"time"
)

type statusChoicesView struct {
	NewServices  bool
	Environments []struct {
		ID, Name, ProjectName string
		Production, Shown     bool
		Services              []struct {
			ID, Name, Kind string
			Shown, Chosen  bool
		}
	}
}

func (v statusChoicesView) env(t *testing.T, id string) (shown, production bool, services map[string][2]bool) {
	t.Helper()
	for _, e := range v.Environments {
		if e.ID == id {
			services = map[string][2]bool{}
			for _, s := range e.Services {
				services[s.Name] = [2]bool{s.Shown, s.Chosen}
			}
			return e.Shown, e.Production, services
		}
	}
	t.Fatalf("environment %s not listed: %+v", id, v)
	return
}

// TestStatusPageServices: the page is off for everyone (no signed-in
// preview); by default it lists production environments and their new
// services; an admin's choices replace that; turning new services off keeps
// what is shown now.
func TestStatusPageServices(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop") // its first environment is "production"
	owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var staging struct{ ID string }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/environments", map[string]any{"name": "staging"}, &staging)
	owner.stageService(staging.ID, "worker")
	owner.ok("POST", "/v1/environments/"+staging.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)

	owner.fails(404, "status_page_off", "GET", "/v1/status-page", nil)
	h.client().fails(404, "status_page_off", "GET", "/v1/status-page", nil)

	var v statusChoicesView
	owner.ok("GET", "/v1/status-page/services", nil, &v)
	if shown, prod, svc := v.env(t, p.Environment.ID); !shown || !prod || svc["web"] != [2]bool{true, false} {
		t.Fatalf("production: shown=%v prod=%v %v", shown, prod, svc)
	}
	if shown, prod, _ := v.env(t, staging.ID); shown || prod {
		t.Fatalf("staging is hidden by default: shown=%v prod=%v", shown, prod)
	}
	if !v.NewServices || v.Environments[0].ID != p.Environment.ID {
		t.Fatalf("production first, new services on: %+v", v)
	}

	other := h.user(owner, "eve@example.com", "user")
	other.fails(403, "", "GET", "/v1/status-page/services", nil)
	other.fails(403, "", "PUT", "/v1/status-page/services", map[string]any{"environments": map[string]bool{}, "services": map[string]bool{}})

	var webID string
	for _, s := range v.Environments[0].Services {
		webID = s.ID
	}
	owner.ok("PUT", "/v1/status-page/services", map[string]any{
		"environments": map[string]bool{staging.ID: true},
		"services":     map[string]bool{p.Environment.ID + "/" + webID: false},
	}, &v)
	if shown, _, svc := v.env(t, p.Environment.ID); !shown || svc["web"] != [2]bool{false, true} {
		t.Fatalf("web hidden by choice: %v", svc)
	}
	if shown, _, svc := v.env(t, staging.ID); !shown || svc["worker"] != [2]bool{true, false} {
		t.Fatalf("staging added, worker new: shown=%v %v", shown, svc)
	}

	// Turning new services off pins worker (shown now) so it stays on the page.
	owner.ok("PUT", "/v1/config/instance/statuspage.page.new_services", map[string]any{"value": false}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		owner.ok("GET", "/v1/status-page/services", nil, &v)
		_, _, svc := v.env(t, staging.ID)
		if svc["worker"] == [2]bool{true, true} && !v.NewServices {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker not pinned: %v", svc)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, _, svc := v.env(t, p.Environment.ID); svc["web"] != [2]bool{false, true} {
		t.Fatalf("a hidden choice stays hidden: %v", svc)
	}

	owner.ok("PUT", "/v1/config/instance/statuspage.page.enabled", map[string]any{"value": true}, nil)
	var page struct{ Overall string }
	h.client().ok("GET", "/v1/status-page", nil, &page)
	if page.Overall != "operational" {
		t.Fatalf("page: %+v", page)
	}

	// The HTML page: hashed CSP, no framing, an ETag that answers 304, gzip on request.
	anon := h.client()
	res := anon.do("GET", "/status", nil, nil, "Accept: text/html")
	body, _ := io.ReadAll(res.Body)
	csp, etag := res.Header.Get("Content-Security-Policy"), res.Header.Get("ETag")
	if res.StatusCode != 200 || !strings.Contains(csp, "script-src 'sha256-") || !strings.Contains(csp, "frame-ancestors 'none'") || etag == "" || !strings.Contains(string(body), `id="banner"`) {
		t.Fatalf("html: %d csp=%q etag=%q", res.StatusCode, csp, etag)
	}
	if res := anon.do("GET", "/status", nil, nil, "Accept: text/html", "If-None-Match: "+etag); res.StatusCode != 304 {
		t.Fatalf("revalidation: %d", res.StatusCode)
	}
	if res := anon.do("GET", "/status?format=json", nil, nil, "Accept-Encoding: gzip"); res.Header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("gzip json: %v", res.Header)
	}
	if res := anon.do("GET", "/status/cal-sans.woff2", nil, nil); res.StatusCode != 200 || res.Header.Get("Content-Type") != "font/woff2" || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("font: %d %v", res.StatusCode, res.Header)
	}

	// Maintenance needs its window; incidents and maintenance reach the page and the Atom feed.
	owner.fails(422, "bad_window", "POST", "/v1/status-page/incidents", map[string]any{"title": "Upgrade", "body": "Short.", "kind": "maintenance"})
	owner.fails(422, "bad_status", "POST", "/v1/status-page/incidents", map[string]any{"title": "Slow", "body": "x", "status": "scheduled"})
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	owner.ok("POST", "/v1/status-page/incidents", map[string]any{"title": "Upgrade", "body": "Short.", "kind": "maintenance", "startsAt": start, "endsAt": start.Add(time.Hour)}, nil)
	owner.ok("POST", "/v1/status-page/incidents", map[string]any{"title": "Slow builds", "body": "Looking.", "affected": []string{"0123456789"}, "nextUpdateAt": start}, nil)
	res = anon.do("GET", "/status", nil, nil, "Accept: text/html")
	body, _ = io.ReadAll(res.Body)
	if !strings.Contains(string(body), `<section id="upcoming"`) || !strings.Contains(string(body), "Upgrade") || !strings.Contains(string(body), "Next update by") {
		t.Fatalf("maintenance and the next update on the page:\n%s", body)
	}
	res = anon.do("GET", "/status?format=atom", nil, nil)
	feed, _ := io.ReadAll(res.Body)
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/atom+xml") || !strings.Contains(string(feed), "<title>Investigating: Slow builds</title>") || !strings.Contains(string(feed), "/status#inc-") {
		t.Fatalf("atom: %v\n%s", res.Header, feed)
	}

	owner.ok("PUT", "/v1/config/instance/statuspage.page.enabled", map[string]any{"value": false}, nil)
	if res := anon.do("GET", "/status/cal-sans.woff2", nil, nil); res.Header.Get("Content-Type") == "font/woff2" {
		t.Fatal("off: the page's paths pass through")
	}
}
