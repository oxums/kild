package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeUpstream is a real registry behind a Docker Hub-style token challenge,
// counting manifest and blob requests by method.
type fakeUpstream struct {
	reg               *Registry
	plain             *httptest.Server // pushes go here, unauthenticated
	srv               *httptest.Server
	gets, heads, blob atomic.Int32
	tokens            atomic.Int32
}

func newUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{}
	f.reg, f.plain = newReg(t)
	h := f.reg.Handler()
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			f.tokens.Add(1)
			if !strings.HasPrefix(req.URL.Query().Get("scope"), "repository:library/") {
				http.Error(w, "bad scope", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "t0k", "expires_in": 300})
			return
		}
		if req.Header.Get("Authorization") != "Bearer t0k" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+f.srv.URL+`/token",service="fake"`)
			w.WriteHeader(401)
			return
		}
		switch {
		case strings.Contains(req.URL.Path, "/manifests/") && req.Method == http.MethodGet:
			f.gets.Add(1)
		case strings.Contains(req.URL.Path, "/manifests/") && req.Method == http.MethodHead:
			f.heads.Add(1)
		case strings.Contains(req.URL.Path, "/blobs/"):
			f.blob.Add(1)
		}
		h.ServeHTTP(w, req)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func mirrorReg(t *testing.T, up *fakeUpstream, extra map[string]any) (*Registry, *httptest.Server) {
	file := map[string]any{"registry.mirror.upstreams": []any{map[string]any{"name": "docker.io", "url": up.srv.URL, "enabled": true}}}
	for k, v := range extra {
		file[k] = v
	}
	return open(t, t.TempDir(), file)
}

func TestMirrorPullThrough(t *testing.T) {
	up := newUpstream(t)
	dg, body := pushImage(t, up.plain, "library/hello", "1", []byte("layer-one"))
	r, srv := mirrorReg(t, up, nil)

	// docker.io/hello means docker.io/library/hello.
	res := do(t, srv, "GET", "/v2/mirror/docker.io/hello/manifests/1", nil, "Accept", mtOCIManifest)
	want(t, res, 200)
	if res.h.Get("Docker-Content-Digest") != dg || string(res.body) != string(body) {
		t.Fatalf("manifest %s %q", res.h.Get("Docker-Content-Digest"), res.body)
	}
	want(t, do(t, srv, "GET", "/v2/mirror/docker.io/hello/manifests/1", nil, "Accept", mtOCIManifest), 200)
	if up.gets.Load() != 1 || up.heads.Load() != 0 {
		t.Fatalf("a fresh tag must be served from the cache: %d GET, %d HEAD upstream", up.gets.Load(), up.heads.Load())
	}
	if up.tokens.Load() != 1 {
		t.Fatalf("token fetched %d times, want 1 (cached)", up.tokens.Load())
	}

	layer := digestOf([]byte("layer-one"))
	for range 2 {
		b := do(t, srv, "GET", "/v2/mirror/docker.io/library/hello/blobs/"+layer, nil)
		want(t, b, 200)
		if string(b.body) != "layer-one" {
			t.Fatalf("blob %q", b.body)
		}
	}
	if up.blob.Load() != 1 {
		t.Fatalf("layer fetched upstream %d times, want 1", up.blob.Load())
	}
	// The same layer under another mirrored repository is shared, not fetched again.
	pushImage(t, up.plain, "library/other", "x", []byte("layer-one"))
	want(t, do(t, srv, "GET", "/v2/mirror/docker.io/library/other/blobs/"+layer, nil), 200)
	if up.blob.Load() != 1 {
		t.Fatalf("a layer already cached was fetched again")
	}

	// Pushing into the cache is refused with an explanation.
	if res := do(t, srv, "POST", "/v2/mirror/docker.io/library/hello/blobs/uploads/", nil); res.code != 405 || !strings.Contains(string(res.body), "read-only") {
		t.Fatalf("push into the mirror: %d %s", res.code, res.body)
	}
	// Unknown upstream: an error that says how to add it.
	if res := do(t, srv, "GET", "/v2/mirror/quay.io/x/manifests/1", nil); res.code != 404 || !strings.Contains(string(res.body), "registry.mirror.upstreams") {
		t.Fatalf("unknown upstream: %d %s", res.code, res.body)
	}
	// Missing upstream image: 404 naming the image.
	if res := do(t, srv, "GET", "/v2/mirror/docker.io/library/nope/manifests/1", nil); res.code != 404 || !strings.Contains(string(res.body), "does not exist") {
		t.Fatalf("missing image: %d %s", res.code, res.body)
	}

	st, err := r.MirrorStatus(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(st) != 1 || st[0].Images < 1 || st[0].Bytes == 0 || st[0].Stats.Hits == 0 || st[0].Stats.Misses == 0 || st[0].Items[0].Repository == "" {
		t.Fatalf("status %+v", st)
	}
}

// A build machine names the images that a build started from, and this server asks
// for newer ones. That must not lead it into its own network: not by an address,
// a redirect or the place where a login is given.
func TestRemoteDigestOnInternet(t *testing.T) {
	up := newUpstream(t)
	dg, _ := pushImage(t, up.plain, "library/app", "1", []byte("x"))
	inside := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { t.Errorf("a server inside was asked for %s", req.URL) }))
	t.Cleanup(inside.Close)
	leads := func(name string, h http.HandlerFunc) map[string]any {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return map[string]any{"name": name, "url": s.URL, "enabled": true}
	}
	r, _ := open(t, t.TempDir(), map[string]any{"registry.mirror.upstreams": []any{
		map[string]any{"name": "docker.io", "url": up.srv.URL, "enabled": true},
		leads("away.test", func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, inside.URL+req.URL.Path, http.StatusFound)
		}),
		leads("login.test", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+inside.URL+`/token",service="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		}),
	}})
	ctx := OnInternet(t.Context())
	if got, err := r.RemoteDigest(ctx, "app:1"); err != nil || got != dg {
		t.Errorf("a registry that the admin named: %q, %v", got, err)
	}
	for _, ref := range []string{strings.TrimPrefix(inside.URL, "http://") + "/library/app:1", "away.test/library/app:1", "login.test/library/app:1"} {
		if got, err := r.RemoteDigest(ctx, ref); err == nil || !strings.Contains(err.Error(), "may not reach") {
			t.Errorf("%s: %q, %v", ref, got, err)
		}
	}
}

func TestMirrorRevalidateAndStale(t *testing.T) {
	up := newUpstream(t)
	pushImage(t, up.plain, "library/app", "latest", []byte("v1"))
	_, srv := mirrorReg(t, up, map[string]any{"registry.mirror.tag_ttl": 0})

	want(t, do(t, srv, "GET", "/v2/mirror/docker.io/library/app/manifests/latest", nil), 200)
	want(t, do(t, srv, "GET", "/v2/mirror/docker.io/library/app/manifests/latest", nil), 200)
	if up.gets.Load() != 1 || up.heads.Load() != 1 {
		t.Fatalf("an unchanged tag must be revalidated with HEAD only: %d GET, %d HEAD", up.gets.Load(), up.heads.Load())
	}
	// The tag moves upstream: the next pull gets the new digest.
	dg2, _ := pushImage(t, up.plain, "library/app", "latest", []byte("v2"))
	res := do(t, srv, "GET", "/v2/mirror/docker.io/library/app/manifests/latest", nil)
	want(t, res, 200)
	if res.h.Get("Docker-Content-Digest") != dg2 {
		t.Fatalf("moved tag served as %s, want %s", res.h.Get("Docker-Content-Digest"), dg2)
	}
	// Upstream gone: the cached tag is still served.
	up.srv.Close()
	res = do(t, srv, "GET", "/v2/mirror/docker.io/library/app/manifests/latest", nil)
	want(t, res, 200)
	if res.h.Get("Docker-Content-Digest") != dg2 {
		t.Fatalf("stale copy %s", res.h.Get("Docker-Content-Digest"))
	}
	// A tag never cached cannot be served offline: the error says why.
	if res := do(t, srv, "GET", "/v2/mirror/docker.io/library/app/manifests/other", nil); res.code != 502 || !strings.Contains(string(res.body), "cannot reach") {
		t.Fatalf("offline miss: %d %s", res.code, res.body)
	}
}

func TestMirrorPruneAndRetention(t *testing.T) {
	up := newUpstream(t)
	pushImage(t, up.plain, "library/a", "1", []byte("aaaa"))
	pushImage(t, up.plain, "library/b", "1", []byte("bbbbbbbb"))
	r, srv := mirrorReg(t, up, map[string]any{"registry.retention.keep": 1, "registry.gc.grace": 60_000, "registry.mirror.ttl": 86_400_000})
	for _, n := range []string{"a", "b"} {
		want(t, do(t, srv, "GET", "/v2/mirror/docker.io/library/"+n+"/manifests/1", nil), 200)
	}
	// Retention (newest N per repository) never touches the cache.
	r.SetProtect(func(context.Context) (func(string, string) bool, error) {
		return func(string, string) bool { return false }, nil
	})
	if err := r.maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.MirrorStatus(context.Background(), false); st[0].Images != 2 {
		t.Fatalf("retention pruned the cache: %+v", st)
	}
	// Age: backdate a's use past the TTL.
	backdate(t, r.repoDir("mirror/docker.io/library/a"))
	n, _, err := r.MirrorPrune(context.Background(), "", false)
	if err != nil || n != 1 {
		t.Fatalf("prune by age removed %d (%v), want 1", n, err)
	}
	// Purge one upstream.
	n, _, err = r.MirrorPrune(context.Background(), "docker.io", true)
	if err != nil || n != 1 {
		t.Fatalf("purge removed %d (%v)", n, err)
	}
	if st, _ := r.MirrorStatus(context.Background(), false); st[0].Images != 0 {
		t.Fatalf("after purge: %+v", st)
	}
}

func TestMirrorHostsAndChallenge(t *testing.T) {
	r, _ := newReg(t)
	hs := MirrorHosts(r.cfg, "127.0.0.1:5100")
	if len(hs) != 8 || hs[0].Upstream != "docker.io" || !strings.Contains(hs[0].HostsTOML, `[host."http://127.0.0.1:5100/v2/mirror/docker.io"]`) ||
		!strings.Contains(hs[0].HostsTOML, "override_path = true") || !strings.Contains(hs[0].Buildkit, `mirrors = ["127.0.0.1:5100/mirror/docker.io"]`) {
		t.Fatalf("hosts %+v", hs[0])
	}
	// One document: every [registry."…"] table at most once, or buildkitd refuses to start.
	tm := BuildkitTOML(r.cfg, "127.0.0.1:5100", true)
	if strings.Count(tm, `[registry."127.0.0.1:5100"]`) != 1 || strings.Count(tm, `[registry."docker.io"]`) != 1 || strings.Count(tm, "mirrors = ") != 8 {
		t.Fatalf("buildkitd.toml:\n%s", tm)
	}
	if strings.Contains(BuildkitTOML(r.cfg, "127.0.0.1:5100", false), "http = true") {
		t.Fatal("http table for a TLS registry")
	}
	s, p := parseChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/nginx:pull"`)
	if s != "bearer" || p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" || p["scope"] != "repository:library/nginx:pull" {
		t.Fatalf("challenge %s %v", s, p)
	}
	if ups, errs := Upstreams(r.cfg); len(ups) != 8 || len(errs) != 0 {
		t.Fatalf("default upstreams %v %v", ups, errs)
	}
	_ = time.Second
}

func TestSplitImageRefAndRemoteDigest(t *testing.T) {
	for in, want := range map[string][3]string{
		"nginx":                       {"docker.io", "library/nginx", "latest"},
		"nginx:1.27@sha256:abc":       {"docker.io", "library/nginx", "1.27"},
		"ghcr.io/org/app:main":        {"ghcr.io", "org/app", "main"},
		"localhost:5000/a/b":          {"localhost:5000", "a/b", "latest"},
		"index.docker.io/user/img:v1": {"docker.io", "user/img", "v1"},
	} {
		h, r, tg := SplitImageRef(in)
		if [3]string{h, r, tg} != want {
			t.Errorf("%s: %s %s %s", in, h, r, tg)
		}
	}
	up := newUpstream(t)
	dg, _ := pushImage(t, up.plain, "library/web", "stable", []byte("w"))
	r, _ := mirrorReg(t, up, nil)
	got, err := r.RemoteDigest(context.Background(), "web:stable")
	if err != nil || got != dg {
		t.Fatalf("RemoteDigest = %s, %v; want %s", got, err, dg)
	}
	if _, err := r.RemoteDigest(context.Background(), "web:missing"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing tag: %v", err)
	}
}
