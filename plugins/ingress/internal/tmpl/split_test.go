package tmpl

import (
	"strconv"
	"strings"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The decision service picks the group for nginx and Envoy: the group's
// upstream in X-Kild-Upstream and the sticky cookie as a response header.
func TestSplitDecisions(t *testing.T) {
	s := SplitTable(0) // blue-green before the switch: only the tester header reaches the new version
	m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" })
	r := m.Routes[0]
	if r.Split == nil || len(r.Split.Groups) != 2 || !r.Auth || r.Split.HeaderGroup != r.Split.Groups[1].Name {
		t.Fatalf("model route %+v split %+v", r, r.Split)
	}
	d := &responder{}
	d.set(s, m)
	for range 20 {
		w := decide(t, d, "envoy", "app.example.com", "/", nil)
		if got := w.Header().Get("X-Kild-Upstream"); got != r.Split.Groups[0].Name {
			t.Fatalf("at 0 permille the upstream is %q, want the old version's %q", got, r.Split.Groups[0].Name)
		}
		if c := w.Header().Get("Set-Cookie"); !strings.Contains(c, "kild_release=dep_old") || !strings.Contains(c, "HttpOnly") {
			t.Fatalf("cookie %q", c)
		}
	}
	w := decide(t, d, "envoy", "app.example.com", "/", map[string]string{"X-Kild-Preview": "tester-value-1", "Cookie": "kild_release=dep_old"})
	if w.Header().Get("X-Kild-Upstream") != r.Split.Groups[1].Name || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("tester header: %v", w.Header())
	}
	// nginx carries the cookie as a numbered response header.
	w = decide(t, d, "nginx", "app.example.com", "/", map[string]string{"Cookie": "kild_release=dep_gone"})
	found := false
	for i := range r.RespHeaders {
		found = found || r.RespHeaders[i] == "Set-Cookie" && strings.Contains(w.Header().Get("X-Kild-Resp-"+strconv.Itoa(i)), "kild_release=dep_old")
	}
	if !found {
		t.Errorf("nginx: no numbered Set-Cookie for an unknown cookie: %v (names %v)", w.Header(), r.RespHeaders)
	}

	// Traefik renders the split itself: no decision service for it.
	if m := build(s, Model{nativeSplit: true}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }); m.Routes[0].Auth {
		t.Error("traefik: a split alone sends requests through the decision service")
	}
	// A split whose groups have no live endpoints serves as without one.
	s.HttpRoutes[0].Endpoints = nil
	if m := build(s, Model{}, func(*ingressv1.HttpRoute, string) (string, string) { return "c", "k" }); m.Routes[0].Split != nil {
		t.Error("a split with no live endpoints stayed in the model")
	}
}
