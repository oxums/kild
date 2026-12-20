package parity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// P3b edge gate (D197, D198, D200) through the public API on the dev
// instance: the cap template stages, a challenge provider is linked to a
// fake Cap, rate limit and challenge rules are refused or tried as staging
// would, and country rules are refused while no GeoIP database is set up.
// The challenge round trip itself (page, nonce, siteverify, clearance
// cookie) needs a real router: core/challenge's and n/caddy's tests run it.

// fakeCap answers siteverify like capd: "good-*" tokens pass once.
func fakeCap(t *testing.T) string {
	var mu sync.Mutex
	used := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Secret, Response string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path != "/sk/siteverify":
			http.NotFound(w, r)
		case in.Secret != "parity-secret":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success":false,"error":"Invalid site key or secret"}`))
		default:
			mu.Lock()
			ok := strings.HasPrefix(in.Response, "good") && !used[in.Response]
			used[in.Response] = true
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"error":"Token not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestGateChallengeProvider(t *testing.T) {
	c := item(t, "gate.challenge")
	p := newProject(t, c)
	capURL := fakeCap(t)

	// The cap template stages (Cap with Valkey).
	c.ok(t, "POST", p.envPath()+"/templates/deploy", map[string]any{"templateId": "cap", "name": "cap"}, nil)

	// Link it: a test with a wrong secret says so; the right one passes.
	type testOut struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	var res testOut
	c.ok(t, "POST", "/v1/challenge-provider/test", map[string]any{"url": capURL, "siteKey": "sk", "secret": "wrong"}, &res)
	if res.OK || !strings.Contains(res.Message, "site key and secret") {
		t.Fatalf("wrong secret: %+v", res)
	}
	c.ok(t, "POST", "/v1/challenge-provider/test", map[string]any{"url": capURL, "siteKey": "sk", "secret": "parity-secret"}, &res)
	if !res.OK {
		t.Fatalf("right secret: %+v", res)
	}
	var view struct {
		Bound *struct {
			URL       string `json:"url"`
			HasSecret bool   `json:"hasSecret"`
			Secret    string `json:"secret"`
		} `json:"bound"`
		Effective *struct {
			Scope struct{ Kind string } `json:"scope"`
		} `json:"effective"`
	}
	path := "/v1/projects/" + p.ID + "/challenge-provider"
	c.ok(t, "PUT", path, map[string]any{"url": capURL + "/", "siteKey": "sk", "secret": "parity-secret"}, &view)
	if view.Bound == nil || !view.Bound.HasSecret || view.Bound.Secret != "" || view.Bound.URL != capURL || view.Effective.Scope.Kind != "project" {
		t.Fatalf("linked: %s", toJSON(view))
	}
	// The stored secret is used when the test sends none.
	c.ok(t, "POST", "/v1/challenge-provider/test", map[string]any{"url": capURL, "siteKey": "sk", "project": p.ID}, &res)
	if !res.OK {
		t.Fatalf("stored secret: %+v", res)
	}

	// A challenge rule stages, and Try says what a browser and a program get.
	id, host := routerService(t, p, "shop", []map[string]any{
		{"id": "human", "when": map[string]any{"field": "path", "op": "prefix", "value": "/api/", "not": true}, "then": map[string]any{"type": "challenge", "mode": "auto"}},
		{"id": "api-limit", "when": map[string]any{"field": "path", "op": "prefix", "value": "/api/"}, "then": map[string]any{"type": "rate_limit", "key": "ip", "rate": 5, "per": "minute"}},
	})
	var try struct {
		Result struct {
			Outcome, DecidedBy, Location string
			Status                       int
		} `json:"result"`
	}
	browser := map[string]string{"User-Agent": "Mozilla/5.0 (Macintosh) Safari/605.1.15", "Accept": "text/html"}
	c.ok(t, "POST", "/v1/resources/"+id+"/router/try", map[string]any{"request": map[string]any{"url": "https://" + host + "/cart", "headers": browser}}, &try)
	if try.Result.Outcome != "challenge" || try.Result.Status != 302 || !strings.HasPrefix(try.Result.Location, "/.kild/challenge?rd=") {
		t.Fatalf("browser: %s", toJSON(try))
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/router/try", map[string]any{"request": map[string]any{"url": "https://" + host + "/cart", "headers": map[string]string{"User-Agent": "curl/8"}}}, &try)
	if try.Result.Status != 403 {
		t.Fatalf("program: %s", toJSON(try))
	}

	// Refused when staged: a bad rate, and a country rule without GeoIP.
	err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"routerRules": []map[string]any{{"id": "x", "then": map[string]any{"type": "rate_limit", "rate": 0}}},
	}}}, nil)
	wantStatus(t, err, 422)
	var geo struct {
		Ready       bool `json:"ready"`
		Databases   []struct{ ID, State string }
		Attribution struct{ Text, License string }
	}
	c.ok(t, "GET", "/v1/geoip/status", nil, &geo)
	if len(geo.Databases) != 2 || geo.Attribution.License != "CC BY 4.0" {
		t.Fatalf("geoip: %s", toJSON(geo))
	}
	if !geo.Ready {
		err = c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
			"routerRules": []map[string]any{{"id": "geo", "when": map[string]any{"field": "country", "op": "in", "values": []string{"KP"}}, "then": map[string]any{"type": "block"}}},
		}}}, nil)
		wantStatus(t, err, 422)
		if !strings.Contains(err.Error(), "geoip.database.path") {
			t.Fatalf("the refusal should name the setting: %v", err)
		}
	}

	// Unlinking asks first.
	wantStatus(t, c.call("DELETE", path, nil, nil), 428)
	c.ok(t, "DELETE", path+"?confirm=true", nil, &view)
	if view.Bound != nil {
		t.Fatalf("still linked: %s", toJSON(view))
	}
}
