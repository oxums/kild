package caddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The access check inside n/caddy (D199): no session sends a browser to sign
// in and a program gets 401; a machine token passes, and neither the token
// nor a client's own identity headers reach the app (edge case 15).
func TestAccessServe(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "user="+r.Header.Get(gate.HeaderUser)+" email="+r.Header.Get(gate.HeaderEmail)+" auth="+r.Header.Get("Authorization"))
	}))
	defer app.Close()
	const tok = "kat_caddy"
	ac, _ := json.Marshal(gate.AccessConfig{Scope: "res_p", Policy: "p", Bypass: []string{"/healthz"},
		Tokens: []gate.AccessToken{{ID: "t1", Name: "ci", Hash: gate.HashToken(tok)}}})
	gc, _ := json.Marshal(gate.Config{Resource: "res_p", Keys: []gate.Key{gate.NewKey("k1")}, Core: "127.0.0.1:1", Checks: map[string]json.RawMessage{gate.AccessCheck: ac}})
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(app.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "private", Hosts: []string{"private.localhost"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, Endpoints: ep, GateJson: string(gc)},
	}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "private", 30*time.Second)
	c := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(path string, h map[string]string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://127.0.0.1:"+itoa(httpPort)+path, nil)
		req.Host = "private.localhost"
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res, string(b)
	}
	forged := map[string]string{gate.HeaderUser: "admin", gate.HeaderEmail: "boss@example.com"}
	if res, _ := do("/", map[string]string{"User-Agent": "Mozilla/5.0 (Macintosh) Safari/605.1.15", "Accept": "text/html"}); res.StatusCode != 302 ||
		!strings.HasPrefix(res.Header.Get("Location"), "/.kild/access/login?rd=") {
		t.Fatalf("a browser goes to sign in: %d %v", res.StatusCode, res.Header)
	}
	if res, _ := do("/", forged); res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("a program gets 401: %d", res.StatusCode)
	}
	if res, body := do("/healthz", forged); res.StatusCode != 200 || body != "user= email= auth=" {
		t.Fatalf("bypass strips the forged identity: %d %q", res.StatusCode, body)
	}
	h := map[string]string{"Authorization": "Bearer " + tok}
	for k, v := range forged {
		h[k] = v
	}
	if res, body := do("/api", h); res.StatusCode != 200 || body != "user=token:ci email= auth=" {
		t.Fatalf("a token passes, stripped, with its own identity: %d %q", res.StatusCode, body)
	}
}

// A sleeping service behind a login or under maintenance: the visitor is asked
// or told first, and the activator hears nothing, whoever asks and however (D373).
func TestSleepingBehindAccess(t *testing.T) {
	var hits atomic.Int32
	act := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-Kild-Wake", "waking")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "woke for "+r.Header.Get(gate.HeaderUser))
	}))
	defer act.Close()
	const tok = "kat_sleeping"
	ac, _ := json.Marshal(gate.AccessConfig{Scope: "res_p", Policy: "p", Tokens: []gate.AccessToken{{ID: "t1", Name: "ci", Hash: gate.HashToken(tok)}}})
	gc, _ := json.Marshal(gate.Config{Resource: "res_p", Keys: []gate.Key{gate.NewKey("k1")}, Core: "127.0.0.1:1", Checks: map[string]json.RawMessage{gate.AccessCheck: ac}})
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(act.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR, Weight: 1}}
	off := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}
	cfg, httpPort, _ := testConfig(t, nil)
	r := startRouter(t, cfg)
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "private", Hosts: []string{"private.localhost"}, Tls: off, Endpoints: ep, GateJson: string(gc)},
		{Id: "maint", Hosts: []string{"maint.localhost"}, Tls: off, Endpoints: ep, Maintenance: &ingressv1.Maintenance{Active: true, RetryAfterSeconds: 60}},
	}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "private", 30*time.Second)
	c := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, host string, h ...string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://127.0.0.1:"+itoa(httpPort)+"/", nil)
		req.Host = host
		req.Header.Set("User-Agent", "Mozilla/5.0 Chrome/140.0")
		req.Header.Set("Accept", "text/html")
		for i := 0; i < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		return res, string(b)
	}
	for _, host := range []string{"private.localhost", "maint.localhost"} {
		for _, h := range [][]string{nil, {"Sec-Fetch-Dest", "empty"}, {gate.HeaderUser, "usr_someone"}} {
			for _, m := range []string{"GET", "HEAD", "POST"} {
				if res, body := do(m, host, h...); hits.Load() != 0 || res.Header.Get("X-Kild-Wake") != "" || strings.Contains(body, "woke") {
					t.Fatalf("%s %s %v reached the sleeping service: %d %q", m, host, h, res.StatusCode, body)
				}
			}
		}
	}
	// With access the activator's own answer comes through: its status, page and header.
	res, body := do("GET", "private.localhost", "Authorization", "Bearer "+tok, gate.HeaderUser, "usr_someone")
	if hits.Load() != 1 || res.StatusCode != 503 || res.Header.Get("X-Kild-Wake") != "waking" || !strings.HasPrefix(body, "woke for ") || strings.Contains(body, "usr_someone") {
		t.Fatalf("signed in: %d hits, %d %q", hits.Load(), res.StatusCode, body)
	}
}
