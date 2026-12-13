package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	coreregistry "github.com/lu2000luk/kild/core/registry"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// embedded starts Kild's own registry on a test server and returns host:port.
func embedded(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	reg, err := coreregistry.Open(coreregistry.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), srv
}

func TestConformance(t *testing.T) {
	host, _ := embedded(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "buildcache", Config: json.RawMessage(`{"registry":"` + host + `"}`),
		Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestNames(t *testing.T) {
	cases := map[string]string{"": "0--project", "web": "web", "my-svc.v2": "my-svc.v2", "Web": "", "a--b": "", "_x": "", "feature/x": ""}
	for in, want := range cases {
		got := seg(in, "project")
		if want == "" {
			if !strings.HasPrefix(got, "h--") {
				t.Errorf("seg(%q) = %q, want a hash", in, got)
			}
		} else if got != want {
			t.Errorf("seg(%q) = %q, want %q", in, got, want)
		}
		if !nameRe.MatchString(got) {
			t.Errorf("seg(%q) = %q is not a repository component", in, got)
		}
	}
	if seg("Web", "") == seg("web", "") || seg("feature/x", "") == seg("feature-x", "") {
		t.Error("distinct values share a segment")
	}
	for _, a := range []string{"", "amd64", "arm64", "linux/arm64"} {
		if g := tag(a); !regexpTag(g) {
			t.Errorf("tag(%q) = %q is not a valid tag", a, g)
		}
	}
	c := &cache{cfg: Config{RepositoryPrefix: "kild-cache"}}
	m := c.locate(meta{Workspace: "ws_01jabc", Project: "p1", Branch: "Feature/X", Architecture: "amd64"})
	if !nameRe.MatchString(m.Repo) || !strings.HasPrefix(m.Repo, "kild-cache/ws_01jabc/p1/0--project/h--") || m.Tag != "amd64" {
		t.Errorf("repo %q tag %q", m.Repo, m.Tag)
	}
}

func regexpTag(s string) bool {
	return len(s) <= 128 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789._-") == "" && s[0] != '-' && s[0] != '.'
}

func TestConfigChecks(t *testing.T) {
	ok := Config{Registry: "r:5000", RepositoryPrefix: "kild-cache", ImageManifest: true, OCIMediaTypes: true, Compression: "gzip"}
	if err := check(ok); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Config){
		"scheme":   func(c *Config) { c.Registry = "http://r:5000" },
		"empty":    func(c *Config) { c.Registry = "" },
		"prefix":   func(c *Config) { c.RepositoryPrefix = "Kild_Cache/" },
		"manifest": func(c *Config) { c.OCIMediaTypes = false },
		"zstd":     func(c *Config) { c.ImageManifest, c.OCIMediaTypes, c.Compression = false, false, "zstd" },
	} {
		c := ok
		mut(&c)
		if check(c) == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
}

func TestChallenge(t *testing.T) {
	ch := parseChallenge(`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull,delete"`)
	if ch["realm"] != "https://ghcr.io/token" || ch["service"] != "ghcr.io" || ch["scope"] != "repository:a/b:pull,delete" {
		t.Errorf("%v", ch)
	}
	if parseChallenge(`Basic realm="x"`) != nil {
		t.Error("Basic parsed as Bearer")
	}
}

// TestBearer checks the token dance against a registry that demands it.
func TestBearer(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if u, p, _ := r.BasicAuth(); u != "me" || p != "pw" || r.URL.Query().Get("scope") != "repository:x:pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"token":"tok"}`))
		case r.Header.Get("Authorization") != "Bearer tok":
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="t",scope="repository:x:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	c := newClient(Config{Registry: strings.TrimPrefix(srv.URL, "http://"), Insecure: true, Username: "me", Password: "pw", RequestTimeoutSeconds: 5})
	if err := c.ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.pass = "wrong"
	c.tokens = map[string]string{}
	if err := c.ping(context.Background()); err == nil || !strings.Contains(err.Error(), "username and password") {
		t.Errorf("wrong password: %v", err)
	}
}

// TestPushUsagePrune pushes a small cache manifest into a scope's repository,
// as BuildKit would, and checks Usage counts it and Prune deletes it.
func TestPushUsagePrune(t *testing.T) {
	host, regSrv := embedded(t)
	env := &sdk.Env{InstanceID: "t", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)}
	p, err := New(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), json.RawMessage(`{"registry":"`+host+`"}`)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	bc := buildcachev1connect.NewBuildCacheServiceClient(srv.Client(), srv.URL)
	ctx := context.Background()
	scope := &buildcachev1.Scope{WorkspaceId: "ws_a", ProjectId: "p1", ServiceId: "web", Branch: "main", DefaultBranch: "main", Architecture: "amd64"}
	res, err := bc.Resolve(ctx, connect.NewRequest(&buildcachev1.ResolveRequest{Scope: scope}))
	if err != nil {
		t.Fatal(err)
	}
	ex := res.Msg.Descriptors.Exports[0]
	if ex.Type != "registry" || ex.Attrs["registry.insecure"] != "true" || ex.Attrs["mode"] != "max" || ex.Attrs["image-manifest"] != "true" {
		t.Fatalf("export %v", ex)
	}
	if im := res.Msg.Descriptors.Imports; len(im) != 2 || im[0].Attrs["ref"] != ex.Attrs["ref"] || im[1].Attrs["registry.insecure"] != "true" {
		t.Fatalf("imports %v", im)
	}
	ref := strings.TrimPrefix(ex.Attrs["ref"], host+"/")
	repo, tg, _ := strings.Cut(ref, ":")

	push := func(method, path, ct string, body []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, regSrv.URL+path, bytes.NewReader(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("%s %s: %s", method, path, r.Status)
		}
	}
	digest := func(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }
	cfgBlob, layer := []byte(`{"layers":[]}`), bytes.Repeat([]byte("x"), 1000)
	for _, b := range [][]byte{cfgBlob, layer} {
		push(http.MethodPost, "/v2/"+repo+"/blobs/uploads/?digest="+digest(b), "application/octet-stream", b)
	}
	manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.buildkit.cacheconfig.v0","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		digest(cfgBlob), len(cfgBlob), digest(layer), len(layer))
	push(http.MethodPut, "/v2/"+repo+"/manifests/"+tg, "application/vnd.oci.image.manifest.v1+json", manifest)

	ws := &buildcachev1.Scope{WorkspaceId: "ws_a"}
	u, err := bc.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: ws}))
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(len(manifest) + len(cfgBlob) + len(layer)); u.Msg.Bytes != want || u.Msg.Entries != 1 || u.Msg.LastHitMs == 0 {
		t.Fatalf("usage %v, want %d bytes in 1 entry", u.Msg, want)
	}
	if other, _ := bc.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: &buildcachev1.Scope{WorkspaceId: "ws_b"}})); other.Msg.Entries != 0 {
		t.Fatalf("another workspace sees %v", other.Msg)
	}
	pr, err := bc.Prune(ctx, connect.NewRequest(&buildcachev1.PruneRequest{Scope: ws, MaxBytes: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if pr.Msg.RemovedEntries != 1 || pr.Msg.FreedBytes != u.Msg.Bytes {
		t.Fatalf("prune %v", pr.Msg)
	}
	r, err := http.Get(regSrv.URL + "/v2/" + repo + "/manifests/" + tg)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("manifest still served after prune: %s", r.Status)
	}
	if u, _ := bc.Usage(ctx, connect.NewRequest(&buildcachev1.UsageRequest{Scope: ws})); u.Msg.Bytes != 0 || u.Msg.Entries != 0 {
		t.Fatalf("usage after prune %v", u.Msg)
	}
}

// TestDeleteRefused checks the advice when a registry refuses deletes.
func TestDeleteRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"errors":[{"code":"UNSUPPORTED","message":"The operation is unsupported."}]}`))
	}))
	defer srv.Close()
	c := newClient(Config{Registry: strings.TrimPrefix(srv.URL, "http://"), Insecure: true, RequestTimeoutSeconds: 5})
	err := c.deleteManifest(context.Background(), "a/b", "sha256:00")
	if err == nil || !strings.Contains(err.Error(), "REGISTRY_STORAGE_DELETE_ENABLED=true") {
		t.Errorf("got %v", err)
	}
}
