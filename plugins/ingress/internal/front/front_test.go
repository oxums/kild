package front

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

// seen is what the router got from a front.
type seen struct{ host, token, client, xff, cf, proto string }

func routerStub(t *testing.T) (*httptest.Server, *seen) {
	t.Helper()
	got := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = seen{r.Host, r.Header.Get(router.ExposureHeader), r.Header.Get(router.ClientIPHeader), r.Header.Get("X-Forwarded-For"), r.Header.Get("CF-Connecting-IP"), r.Header.Get("X-Forwarded-Proto")}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func newFront(t *testing.T, kind, routerURL string, hosts ...string) *Front {
	t.Helper()
	f := New(kind, t.TempDir(), nil)
	if err := f.Configure(routerURL, nil); err != nil {
		t.Fatal(err)
	}
	f.Set(hosts, "tok-"+kind)
	return f
}

func call(f *Front, host, peer string, hdr map[string]string) int {
	r := httptest.NewRequest(http.MethodGet, "http://"+host+"/v1/session", nil)
	r.RemoteAddr = peer
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	return w.Code
}

// TestFrontSeparatesConnectors (D140): a request counts as Cloudflare's only
// through n/cf's front and as Tailscale's only through n/ts's. A Cloudflare
// name sent through tailscaled is refused; a forged CF-Connecting-IP on the
// Tailscale path is dropped; the visitor's own token header is replaced.
func TestFrontSeparatesConnectors(t *testing.T) {
	rt, got := routerStub(t)
	cf := newFront(t, Cloudflare, rt.URL, "kild.example.com", "*.apps.example.com")
	ts := newFront(t, Tailscale, rt.URL, "box.tail1.ts.net")
	forged := map[string]string{router.ExposureHeader: "tok-ts", router.ClientIPHeader: "6.6.6.6", "X-Forwarded-Proto": "https"}

	// Through cloudflared: CF-Connecting-IP is the visitor; a client-sent X-Forwarded-For is not.
	h := map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "6.6.6.6, 198.51.100.1"}
	for k, v := range forged {
		h[k] = v
	}
	if code := call(cf, "kild.example.com", "127.0.0.1:4000", h); code != 200 || *got != (seen{"kild.example.com", "tok-cf", "203.0.113.7", "203.0.113.7", "203.0.113.7", "https"}) {
		t.Errorf("through Cloudflare: %d %+v", code, *got)
	}
	if code := call(cf, "web-1.apps.example.com", "127.0.0.1:4000", nil); code != 200 || got.host != "web-1.apps.example.com" || got.client != "" || got.xff != "" {
		t.Errorf("a name under the wildcard: %d %+v", code, *got)
	}

	// A tailnet member sends a Cloudflare name through tailscale serve: refused, never forwarded.
	*got = seen{}
	if code := call(ts, "kild.example.com", "127.0.0.1:5000", map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "100.64.0.9"}); code != http.StatusMisdirectedRequest || *got != (seen{}) {
		t.Errorf("a Cloudflare name through Tailscale: %d %+v, want 421 and nothing forwarded", code, *got)
	}

	// Through tailscaled: X-Forwarded-For is the tailnet visitor; CF-Connecting-IP is forged and dropped.
	h = map[string]string{"CF-Connecting-IP": "203.0.113.7", "X-Forwarded-For": "100.64.0.9", "X-Forwarded-Proto": "https"}
	for k, v := range forged {
		h[k] = v
	}
	h[router.ExposureHeader] = "tok-cf"
	if code := call(ts, "BOX.tail1.ts.net:443", "127.0.0.1:5000", h); code != 200 || *got != (seen{"BOX.tail1.ts.net:443", "tok-ts", "100.64.0.9", "100.64.0.9", "", "https"}) {
		t.Errorf("through Tailscale: %d %+v", code, *got)
	}

	// Only the connector's address may connect.
	*got = seen{}
	if code := call(cf, "kild.example.com", "192.0.2.10:4000", nil); code != http.StatusForbidden || *got != (seen{}) {
		t.Errorf("from another machine: %d, want 403", code)
	}
}

func TestVisitor(t *testing.T) {
	for _, c := range []struct {
		kind string
		h    map[string]string
		want string
	}{
		{Cloudflare, map[string]string{"CF-Connecting-IP": " 2001:db8::1 "}, "2001:db8::1"},
		{Cloudflare, map[string]string{"CF-Connecting-IP": "nope", "X-Forwarded-For": "6.6.6.6"}, ""},
		{Tailscale, map[string]string{"X-Forwarded-For": "100.64.0.9"}, "100.64.0.9"},
		{Tailscale, map[string]string{"X-Forwarded-For": "6.6.6.6, 100.64.0.9"}, "100.64.0.9"},
		{Tailscale, map[string]string{"CF-Connecting-IP": "6.6.6.6"}, ""},
	} {
		h := http.Header{}
		for k, v := range c.h {
			h.Set(k, v)
		}
		if got := Visitor(c.kind, h); got != c.want {
			t.Errorf("Visitor(%s, %v) = %q, want %q", c.kind, c.h, got, c.want)
		}
	}
}

// TestFrontListen: port 0 keeps the port it picked across restarts, so the
// connector's target stays valid; a bad address says how to fix it.
func TestFrontListen(t *testing.T) {
	rt, _ := routerStub(t)
	dir := t.TempDir()
	f := New(Cloudflare, dir, nil)
	if err := f.Configure(rt.URL, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Listen("127.0.0.1:0", time.Second); err != nil {
		t.Fatal(err)
	}
	first := f.URL()
	f.Set([]string{"kild.example.com"}, "tok")
	req, _ := http.NewRequest(http.MethodGet, first+"/", nil)
	req.Host = "kild.example.com"
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("through the listener: %v %v", res, err)
	}
	_ = res.Body.Close()
	f.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, portFile)); !strings.HasSuffix(first, ":"+strings.TrimSpace(string(b))) {
		t.Fatalf("kept port %q, listened at %s", b, first)
	}
	g := New(Cloudflare, dir, nil)
	if err := g.Listen("127.0.0.1:0", time.Second); err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if g.URL() != first {
		t.Errorf("after a restart: %s, want the same %s", g.URL(), first)
	}
	if err := New(Tailscale, "", nil).Listen("nonsense", time.Second); err == nil || !strings.Contains(err.Error(), "originListen") {
		t.Errorf("a bad address: %v, want the setting to fix", err)
	}
	if errs := ValidateConfig("127.0.0.1:99999", []string{"10.0.0.0/8", "bad"}); len(errs) != 2 {
		t.Errorf("ValidateConfig: %v", errs)
	}
}

// TestFrontServerTiming (D168): the answer gets a kild-front entry next to the
// router's own, with no name or address in it, and none once turned off; the
// front keeps its own pool to the router.
func TestFrontServerTiming(t *testing.T) {
	rt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Server-Timing", "kild-router;dur=3")
		_, _ = io.WriteString(w, "ok")
	}))
	defer rt.Close()
	f := newFront(t, Cloudflare, rt.URL, "app.example.com")
	get := func() []string {
		r := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		return w.Result().Header.Values("Server-Timing")
	}
	got := get()
	if len(got) != 2 || got[0] != "kild-router;dur=3" || !strings.HasPrefix(got[1], "kild-front;dur=") || strings.ContainsAny(got[1], ":/") {
		t.Fatalf("Server-Timing %q, want the router's entry then kild-front;dur=<ms>", got)
	}
	f.Tune(7, 3*time.Second, false)
	if got := get(); len(got) != 1 {
		t.Errorf("turned off: %q, want only the router's entry", got)
	}
	if tr := f.transport; tr.MaxIdleConnsPerHost != 7 || tr.IdleConnTimeout != 3*time.Second || tr.Proxy != nil {
		t.Errorf("pool %d idle %s, want 7 and 3s with no proxy", tr.MaxIdleConnsPerHost, tr.IdleConnTimeout)
	}
}
