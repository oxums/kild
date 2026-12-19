package functions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
)

// TestGateway: the gateway runs a function only for its own domains (any
// case, with a port, or through X-Forwarded-Host), explains every refusal,
// keeps the body limit and passes cookies both ways (the domain is the
// function's own origin).
func TestGateway(t *testing.T) {
	var got Request
	invoke := func(_ context.Context, envID, resID string, req Request) (*Response, error) {
		got = req
		if envID != "env_1" || resID != "res_fn" {
			return nil, fmt.Errorf("invoked %s/%s", envID, resID)
		}
		return &Response{Invocation: Invocation{Status: 201}, Header: http.Header{"Set-Cookie": {"s=1"}, "X-Fn": {"yes"}}, Body: []byte("hi")}, nil
	}
	hosts := func(_ context.Context, envID, resID string) (string, []string, error) {
		if resID == "res_gone" {
			return "", nil, fmt.Errorf("%w: deploy it first", ErrNotDeployed)
		}
		return "hello", []string{"hello.kild.localhost", "*.apps.example.com"}, nil
	}
	h := gatewayHandler(hosts, func(w http.ResponseWriter, r *http.Request, envID, resID string, c HTTPCall) {
		serveTrigger(w, r, envID, resID, c, 8, invoke)
	})
	do := func(host, fn, body string, hdr ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://x/path?q=1", strings.NewReader(body))
		r.Host = host
		if fn != "" {
			r.Header.Set(deploy.FunctionHeader, fn)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	text := func(w *httptest.ResponseRecorder) string { b, _ := io.ReadAll(w.Body); return string(b) }

	w := do("Hello.KILD.localhost:8443", "env_1/res_fn", "ping", "Cookie", "a=b", "X-Kild-Trigger", "schedule")
	if w.Code != 201 || text(w) != "hi" || w.Header().Get("Set-Cookie") != "s=1" || w.Header().Get("Content-Security-Policy") != "" {
		t.Errorf("own domain: %d %v", w.Code, w.Header())
	}
	if got.Header.Get("Cookie") != "a=b" || got.Header.Get("X-Kild-Trigger") != "" || got.Path != "/path" || got.Query != "q=1" || string(got.Body) != "ping" || got.Trigger != TriggerHTTP {
		t.Errorf("request reached the function as %+v", got)
	}
	if w := do("x.apps.example.com", "env_1/res_fn", ""); w.Code != 201 {
		t.Errorf("wildcard domain: %d", w.Code)
	}
	if w := do("127.0.0.1:4100", "env_1/res_fn", "", "X-Forwarded-Host", "hello.kild.localhost"); w.Code != 201 {
		t.Errorf("X-Forwarded-Host fallback: %d", w.Code)
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"wrong host":      do("evil.localhost", "env_1/res_fn", ""),
		"two labels deep": do("a.b.apps.example.com", "env_1/res_fn", ""),
		"no header":       do("hello.kild.localhost", "", ""),
		"bad header":      do("hello.kild.localhost", "res_fn", ""),
	} {
		if w.Code != http.StatusNotFound || !strings.Contains(text(w), "detail") {
			t.Errorf("%s: %d, want 404 with an explanation", name, w.Code)
		}
	}
	if w := do("hello.kild.localhost", "env_1/res_gone", ""); w.Code != http.StatusServiceUnavailable || !strings.Contains(text(w), "deploy") {
		t.Errorf("not deployed: %d, want 503 saying to deploy", w.Code)
	}
	if w := do("hello.kild.localhost", "env_1/res_fn", "123456789"); w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(text(w), "functions.http.max_body") {
		t.Errorf("over the body limit: %d", w.Code)
	}
}

// TestServeTriggerOnKildsOrigin: /fn/ and /v1/functions/{id}/invoke/ keep
// Kild's cookies and credentials away from the function and sandbox its answer.
func TestServeTriggerOnKildsOrigin(t *testing.T) {
	var got Request
	invoke := func(_ context.Context, _, _ string, req Request) (*Response, error) {
		got = req
		return &Response{Invocation: Invocation{Status: 200}, Header: http.Header{"Set-Cookie": {"s=1"}}}, nil
	}
	r := httptest.NewRequest(http.MethodGet, "http://kild.example/fn/res_fn/x", nil)
	r.Header.Set("Cookie", "kild_session=secret")
	r.Header.Set("Authorization", "Bearer kild_x")
	w := httptest.NewRecorder()
	serveTrigger(w, r, "env_1", "res_fn", HTTPCall{Path: "x", ClientIP: "203.0.113.9", StripAuth: true}, 1<<20, invoke)
	if got.Header.Get("Cookie") != "" || got.Header.Get("Authorization") != "" || got.Header.Get("X-Forwarded-For") != "203.0.113.9" || got.Path != "/x" {
		t.Errorf("request %+v", got)
	}
	if w.Header().Get("Set-Cookie") != "" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("answer headers %v", w.Header())
	}
}

// TestGatewayServerTiming (D168): an answer gets kild-fn (the function's own
// run) and kild-gw (the gateway's whole handling) after the function's own
// Server-Timing entries, durations only; none when net.server_timing is off.
func TestGatewayServerTiming(t *testing.T) {
	on := true
	invoke := func(context.Context, string, string, Request) (*Response, error) {
		return &Response{Invocation: Invocation{Status: 200, DurationMs: 12}, Header: http.Header{"Server-Timing": {"db;dur=4"}}, serverTiming: on}, nil
	}
	get := func() []string {
		w := httptest.NewRecorder()
		serveTrigger(w, httptest.NewRequest(http.MethodGet, "http://fn.example.com/", nil), "env_1", "res_fn", HTTPCall{OwnOrigin: true}, 1<<10, invoke)
		return w.Header().Values("Server-Timing")
	}
	got := get()
	if len(got) != 3 || got[0] != "db;dur=4" || got[1] != "kild-fn;dur=12.0" || !strings.HasPrefix(got[2], "kild-gw;dur=") {
		t.Fatalf("Server-Timing %q, want the function's entry, kild-fn;dur=12.0, then kild-gw", got)
	}
	on = false
	if got := get(); len(got) != 1 {
		t.Errorf("net.server_timing off: %q, want only the function's own entry", got)
	}
}
