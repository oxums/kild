package static

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/telemetry"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func TestPreviewHost(t *testing.T) {
	const dep = "dep_01jfx3k9w2c8v5n7m4q6r1t0yz"
	for _, c := range []struct{ pattern, site, base, want string }{
		{"{deployment}--{site}", "blog-x7k2", "apps.example.com", "01jfx3k9w2c8v5n7m4q6r1t0yz--blog-x7k2.apps.example.com"},
		{"{deployment}--{site}", "", ".Apps.Example.com.", "01jfx3k9w2c8v5n7m4q6r1t0yz.apps.example.com"}, // no site: no dangling dashes
		{"{site}-{deployment}", "blog", "a.b", "blog-01jfx3k9w2c8v5n7m4q6r1t0yz.a.b"},
		{"{deployment}--{site}", strings.Repeat("abcdefghij", 6), "a.b", "01jfx3k9w2c8v5n7m4q6r1t0yz--" + strings.Repeat("abcdefghij", 6)[:35] + ".a.b"}, // shortened to 63
		{"{deployment}--{site}", "abcdefghijklmnopqrstuvwxyzabcdefgh-xyz", "a.b", "01jfx3k9w2c8v5n7m4q6r1t0yz--abcdefghijklmnopqrstuvwxyzabcdefgh.a.b"},  // no trailing dash after the cut
		{"preview-{deployment}", "x", "a.b", "preview-01jfx3k9w2c8v5n7m4q6r1t0yz.a.b"},
	} {
		got, err := PreviewHost(c.pattern, dep, c.site, c.base)
		if err != nil || got != c.want {
			t.Errorf("%q %q: %q %v, want %q", c.pattern, c.site, got, err, c.want)
		}
		if l, _, _ := strings.Cut(got, "."); len(l) > 63 {
			t.Errorf("%q: label of %d characters", got, len(l))
		}
	}
	for _, c := range []struct{ pattern, base string }{
		{"{site}", "a.b"},                                 // no {deployment}: not unique
		{"{deployment}.{site}", "a.b"},                    // two labels: the wildcard does not cover it
		{"{deployment}_x", "a.b"},                         // not a host character
		{"{deployment}--{site}", ""},                      // no base
		{strings.Repeat("x", 40) + "{deployment}", "a.b"}, // too long without {site} to shorten
	} {
		if h, err := PreviewHost(c.pattern, dep, "site", c.base); err == nil {
			t.Errorf("%q %q made %q", c.pattern, c.base, h)
		}
	}
}

func TestSiteLabel(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"blog-x7k2.apps.example.com", "My Blog"}: "blog-x7k2",
		{"", "My Blog!"}:           "my-blog",
		{"", "  --Docs__Site  "}:   "docs-site",
		{"Shop_1.example.com", ""}: "shop-1",
	} {
		if got := SiteLabel(in[0], in[1]); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}

func TestPreviewOK(t *testing.T) {
	now := time.Now()
	old := domain.NewID(domain.PrefixDeployment) // made now
	if !PreviewOK(Kept{Deployment: old}, time.Hour, now) || PreviewOK(Kept{Deployment: old}, time.Hour, now.Add(2*time.Hour)) {
		t.Fatal("age from the deployment id")
	}
	if PreviewOK(Kept{Deployment: "d1", At: now.Add(-2 * time.Hour)}, time.Hour, now) || !PreviewOK(Kept{Deployment: "d1", At: now.Add(-2 * time.Hour)}, 0, now) {
		t.Fatal("age from the entry, or no limit")
	}
}

// A deployment staged before it goes live (an upload waiting for approval)
// is served on its preview with noindex, the live site is untouched, and an
// unknown or cleaned-up deployment is a 404. A deleted site loses its
// previews; the sweep keeps a staged deployment's files.
func TestPreviewServing(t *testing.T) {
	sv, st := site(t, map[string]string{"/index.html": "<h1>live</h1>"}, Site{}, FileSetOptions{})
	fs2, m2 := build(t, st, map[string]string{"/index.html": "<h1>waiting</h1>", "/only-new.txt": "new"}, Site{}, FileSetOptions{})
	if err := st.Stage("env1", "web", Kept{Deployment: "d2", FileSet: fs2, Manifest: m2, At: time.Now()}, 0); err != nil {
		t.Fatal(err)
	}
	if w := do(sv, "GET", "env1/web", "/"); !strings.Contains(w.Body.String(), "live") || w.Header().Get("X-Robots-Tag") != "" {
		t.Fatalf("live: %d %q %q", w.Code, w.Body.String(), w.Header().Get("X-Robots-Tag"))
	}
	w := do(sv, "GET", "env1/web@d2", "/")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "waiting") || w.Header().Get("X-Robots-Tag") != "noindex" {
		t.Fatalf("staged preview: %d %q %q", w.Code, w.Body.String(), w.Header().Get("X-Robots-Tag"))
	}
	if w := do(sv, "GET", "env1/web@d1", "/only-new.txt"); w.Code != 404 {
		t.Fatalf("the live deployment's preview has the other's file: %d", w.Code)
	}
	if w := do(sv, "GET", "env1/web@nope", "/"); w.Code != 404 || !strings.Contains(w.Body.String(), "Preview not found") || w.Header().Get("X-Robots-Tag") != "noindex" {
		t.Fatalf("unknown deployment: %d %s", w.Code, w.Body.String())
	}
	if w := do(sv, "GET", "env1/web@../x", "/"); w.Code != 404 {
		t.Fatalf("a path in the deployment: %d", w.Code)
	}
	list, err := st.Previews("env1", "web")
	if err != nil || len(list) != 2 || list[0].Deployment != "d1" || list[1].Deployment != "d2" {
		t.Fatalf("previews %+v %v", list, err)
	}

	// Every blob is old: the staged deployment's files survive a sweep.
	old := time.Now().Add(-48 * time.Hour)
	_ = filepath.WalkDir(filepath.Join(st.Root, "blobs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chtimes(p, old, old)
		}
		return nil
	})
	if _, err := st.Sweep(time.Now(), time.Hour, keepN(5), nil); err != nil {
		t.Fatal(err)
	}
	if !st.Has(m2) || !st.Has(fs2) || !st.Has(hashOf("new")) {
		t.Fatal("a staged deployment's files were swept")
	}
	if _, err := st.Sweep(time.Now(), time.Hour, keepN(5), func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Preview("env1", "web", "d2"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a deleted site's preview: %v", err)
	}
}

func TestStageKeepsNewest(t *testing.T) {
	st := newStore(t)
	for _, d := range []string{"d1", "d2", "d3", "d2"} {
		if err := st.Stage("e", "s", Kept{Deployment: d, FileSet: hashOf(d), Manifest: hashOf("m" + d)}, 2); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := st.Staged("e", "s")
	if len(list) != 2 || list[0].Deployment != "d3" || list[1].Deployment != "d2" {
		t.Fatalf("%+v", list)
	}
	if err := st.Stage("e", "s", Kept{Deployment: "d4", FileSet: hashOf("x")}, 2); !errors.Is(err, ErrBadHash) {
		t.Fatalf("no manifest: %v", err)
	}
}

// Routes: one per preview of a routed site, the site's endpoints, the
// deployment in SiteHeader, noindex; hosts something routes are left alone;
// old deployments and sites with previews off get none.
func TestPreviewRoutes(t *testing.T) {
	st := newStore(t)
	cfg := newResolver()
	svc := &Service{Blobs: st, Config: cfg, Log: discardLog(), Now: time.Now}
	setInstance(t, cfg, "ui.forms.domains.base", "apps.example.com")
	fresh, other := domain.NewID(domain.PrefixDeployment), domain.NewID(domain.PrefixDeployment)
	for _, d := range []string{fresh, other} {
		if err := st.Stage("env1", "web", Kept{Deployment: d, FileSet: hashOf(d), Manifest: hashOf("m" + d)}, 0); err != nil {
			t.Fatal(err)
		}
	}
	// An old one, made before previews: only in the history, created 40 days ago.
	if err := st.Remember("env1", "web", Kept{Deployment: "dep_old", FileSet: hashOf("o"), Manifest: hashOf("mo"), At: time.Now().Add(-40 * 24 * time.Hour)}, 0); err != nil {
		t.Fatal(err)
	}
	otherHost, _ := PreviewHost("{deployment}--{site}", other, "blog-x7k2", "apps.example.com")
	tables := map[string]*ingressv1.RouteSnapshot{"r1": {HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "web:site", ResourceId: "web", Hosts: []string{"blog-x7k2.apps.example.com"}, DnsTarget: "blog-x7k2.apps.example.com", TimeoutMs: 30000}, // no endpoints: the first deployment waits for approval
		{Id: "api", ResourceId: "api", Hosts: []string{otherHost}},
	}}}
	meta := map[string]deploy.RouteMeta{"web": {ProjectID: "p1", EnvironmentID: "env1", ResourceID: "web", Name: "Blog"}, "api": {ProjectID: "p1", EnvironmentID: "env1", ResourceID: "api"}}
	svc.PreviewRoutes(t.Context(), tables, meta, nil)
	rs := tables["r1"].HttpRoutes
	if len(rs) != 3 {
		t.Fatalf("%d routes", len(rs))
	}
	p := rs[2]
	want, _ := PreviewHost("{deployment}--{site}", fresh, "blog-x7k2", "apps.example.com")
	if p.Id != "web:site:p:"+fresh || p.Hosts[0] != want || p.DnsTarget != want || p.ResourceId != "web" || len(p.Endpoints) != 1 || p.Endpoints[0].Address != "127.0.0.1:7391" || p.Endpoints[0].DeploymentId != fresh ||
		p.TimeoutMs != 30000 || p.RequestHeaders[SiteHeader] != "env1/web@"+fresh || p.ResponseHeaders["X-Robots-Tag"] != "noindex" {
		t.Fatalf("route %+v", p)
	}
	if !telemetry.IsPreviewRoute(p.Id) || telemetry.IsPreviewRoute(rs[0].Id) { // the router's request events mark previews by this id (D310)
		t.Fatalf("telemetry does not tell preview route %q from site route %q", p.Id, rs[0].Id)
	}

	setInstance(t, cfg, "static.previews.enabled", false)
	tables["r1"].HttpRoutes = rs[:2]
	svc.PreviewRoutes(t.Context(), tables, meta, nil)
	if len(tables["r1"].HttpRoutes) != 2 {
		t.Fatal("previews off still routed")
	}
	if c := svc.PreviewConfigFor("p1"); c.Off == "" || c.URL(Kept{Deployment: fresh}, "x", time.Now()) != "" {
		t.Fatalf("off: %+v", c)
	}
}
