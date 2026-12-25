package gh_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/gh"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

const (
	token     = "ghs_installation_token"
	shaOK     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaFail   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaCancel = "cccccccccccccccccccccccccccccccccccccccc"
	shaImage  = "dddddddddddddddddddddddddddddddddddddddd"
)

// ---- executables built for the test ----

var (
	exeOnce sync.Once
	exes    map[string][]byte
	exeErr  error
)

// helloExe builds a static Linux Go program per architecture, once.
func helloExe(t *testing.T, arch string) []byte {
	t.Helper()
	exeOnce.Do(func() {
		if pre := os.Getenv("KILD_GH_TEST_EXES"); pre != "" { // prebuilt hello-<arch>, for hosts without Go (the WSL run)
			exes = map[string][]byte{}
			for _, a := range []string{"amd64", "arm64"} {
				if exes[a], exeErr = os.ReadFile(filepath.Join(pre, "hello-"+a)); exeErr != nil {
					return
				}
			}
			return
		}
		dir, err := os.MkdirTemp("", "kild-gh-exe-*")
		if err != nil {
			exeErr = err
			return
		}
		defer func() { _ = os.RemoveAll(dir) }()
		src := filepath.Join(dir, "main.go")
		if exeErr = os.WriteFile(src, []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello\") }\n"), 0o600); exeErr != nil {
			return
		}
		if exeErr = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module hello\n\ngo 1.22\n"), 0o600); exeErr != nil {
			return
		}
		exes = map[string][]byte{}
		for _, a := range []string{"amd64", "arm64"} {
			out := filepath.Join(dir, "hello-"+a)
			cmd := exec.Command("go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", out, ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+a, "GOFLAGS=", "GOWORK=off")
			if b, err := cmd.CombinedOutput(); err != nil {
				exeErr = fmt.Errorf("go build: %v\n%s", err, b)
				return
			}
			if exes[a], exeErr = os.ReadFile(out); exeErr != nil {
				return
			}
		}
	})
	if exeErr != nil {
		t.Fatal(exeErr)
	}
	return exes[arch]
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(files[n])
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarOf(t *testing.T, files map[string][]byte, gz bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w io.Writer = &buf
	var g *gzip.Writer
	if gz {
		g = gzip.NewWriter(&buf)
		w = g
	}
	tw := tar.NewWriter(w)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg})
		_, _ = tw.Write(files[n])
	}
	_ = tw.Close()
	if g != nil {
		_ = g.Close()
	}
	return buf.Bytes()
}

// ---- fake GitHub ----

type fakeGH struct {
	t        *testing.T
	api      *httptest.Server // also the git host: https://host/owner/repo → host/api/v3
	storage  *httptest.Server // where artifact downloads redirect to
	zips     map[int64][]byte
	leaked   atomic.Int32 // requests to storage that carried a token
	noToken  atomic.Int32 // API requests without the token
	listHits atomic.Int32 // run list calls for shaOK
	runHits  atomic.Int32 // single-run polls of run 10
}

func newFakeGH(t *testing.T) *fakeGH {
	f := &fakeGH{t: t, zips: map[int64][]byte{}}
	amd, arm := helloExe(t, "amd64"), helloExe(t, "arm64")
	f.zips[100] = zipOf(t, map[string][]byte{"hello": amd, "README.txt": []byte("hi"), "static/index.html": []byte("<h1>hi</h1>")})
	f.zips[101] = zipOf(t, map[string][]byte{"hello": arm})
	f.zips[400] = zipOf(t, map[string][]byte{"image.tar": dockerSave(t)})

	f.storage = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			f.leaked.Add(1)
		}
		var id int64
		_, _ = fmt.Sscanf(r.URL.Path, "/blob/%d", &id)
		b, ok := f.zips[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(f.storage.Close)

	mux := http.NewServeMux()
	const p = "/api/v3/repos/acme/hello"
	j := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET "+p+"/actions/workflows", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"workflows": []map[string]any{
			{"id": 2, "name": "Lint", "path": ".github/workflows/lint.yml", "state": "active"},
			{"id": 1, "name": "Build", "path": ".github/workflows/build.yml", "state": "active"},
		}})
	})
	mux.HandleFunc("GET "+p+"/contents/.github/workflows/{file}", func(w http.ResponseWriter, r *http.Request) {
		body := "on: push\njobs:\n  lint:\n    runs-on: ubuntu-latest\n    steps:\n      - run: make lint\n"
		if r.PathValue("file") == "build.yml" {
			body = "on: push\njobs:\n  build:\n    steps:\n      - run: go build -o hello\n      - uses: actions/upload-artifact@v4\n        with: {name: app-amd64, path: hello}\n"
		}
		j(w, map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(body))})
	})
	runOf := func(id, num int64, sha, status, conclusion string) map[string]any {
		return map[string]any{"id": id, "run_number": num, "status": status, "conclusion": conclusion, "head_sha": sha, "head_branch": "main",
			"html_url": fmt.Sprintf("%s/acme/hello/actions/runs/%d", f.api.URL, id), "created_at": "2026-12-01T10:00:00Z"}
	}
	mux.HandleFunc("GET "+p+"/actions/workflows/1/runs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var runs []map[string]any
		switch {
		case q.Get("status") == "success":
			runs = append(runs, runOf(30, 7, shaOK, "completed", "success"))
		case q.Get("head_sha") == shaOK:
			if f.listHits.Add(1) > 1 { // the first poll finds no run yet
				runs = append(runs, runOf(10, 42, shaOK, "queued", ""))
			}
		case q.Get("head_sha") == shaFail:
			runs = append(runs, runOf(20, 43, shaFail, "completed", "failure"))
		case q.Get("head_sha") == shaCancel:
			runs = append(runs, runOf(21, 44, shaCancel, "completed", "cancelled"))
		case q.Get("head_sha") == shaImage:
			runs = append(runs, runOf(40, 45, shaImage, "completed", "success"))
		default:
			runs = append(runs, runOf(30, 7, q.Get("head_sha"), "completed", "success"))
		}
		j(w, map[string]any{"total_count": len(runs), "workflow_runs": runs})
	})
	mux.HandleFunc("GET "+p+"/actions/runs/10", func(w http.ResponseWriter, r *http.Request) {
		if f.runHits.Add(1) == 1 {
			j(w, runOf(10, 42, shaOK, "in_progress", ""))
			return
		}
		j(w, runOf(10, 42, shaOK, "completed", "success"))
	})
	mux.HandleFunc("GET "+p+"/actions/runs/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		art := func(id int64, name string) map[string]any {
			return map[string]any{"id": id, "name": name, "size_in_bytes": len(f.zips[id]), "expired": false,
				"archive_download_url": fmt.Sprintf("%s%s/actions/artifacts/%d/zip", f.api.URL, p, id)}
		}
		switch r.PathValue("id") {
		case "40":
			j(w, map[string]any{"artifacts": []any{art(400, "image")}})
		default:
			j(w, map[string]any{"artifacts": []any{art(101, "app-arm64"), art(100, "app-amd64")}})
		}
	})
	mux.HandleFunc("GET "+p+"/actions/artifacts/{id}/zip", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, f.storage.URL+"/blob/"+r.PathValue("id")+"?sig=short-lived", http.StatusFound)
	})
	f.api = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			f.noToken.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeGH) repoURL() string { return f.api.URL + "/acme/hello.git" }

// dockerSave is a minimal `docker save` archive: one layer, one config.
func dockerSave(t *testing.T) []byte {
	layer := tarOf(t, map[string][]byte{"srv/run": []byte("#!/bin/sh\necho hi\n")}, false)
	cfg, _ := json.Marshal(ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		Config: ocispec.ImageConfig{Entrypoint: []string{"/srv/run"}, ExposedPorts: map[string]struct{}{"9000/tcp": {}}, User: "1000"},
		RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer)}}})
	man, _ := json.Marshal([]map[string]any{{"Config": "cfg.json", "RepoTags": []string{"acme/hello:latest"}, "Layers": []string{"l1/layer.tar"}}})
	return tarOf(t, map[string][]byte{"manifest.json": man, "cfg.json": cfg, "l1/layer.tar": layer}, false)
}

// ---- registries ----

func host(s *httptest.Server) string { u, _ := url.Parse(s.URL); return u.Host }

// newRegistry is the embedded registry; with upstream set it mirrors docker.io from there.
func newRegistry(t *testing.T, upstream string) (*httptest.Server, http.Handler) {
	var file map[string]any
	if upstream != "" {
		file = map[string]any{"registry.mirror.upstreams": []any{map[string]any{"name": "docker.io", "url": upstream, "enabled": true}}}
	}
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, file)})
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(reg.Handler())
	t.Cleanup(srv.Close)
	return srv, reg.Handler()
}

// seedBase pushes a tiny amd64 base image, as an index, to repo:1.
func seedBase(t *testing.T, regHost, repo string) {
	t.Helper()
	ctx := context.Background()
	c := &artifact.Registry{HTTP: http.DefaultClient, Insecure: func(string) bool { return true }}
	target := artifact.Repo{Host: regHost, Name: repo}
	layer := tarOf(t, map[string][]byte{"etc/base-release": []byte("tiny 1\n")}, true)
	diff := digest.FromBytes(tarOf(t, map[string][]byte{"etc/base-release": []byte("tiny 1\n")}, false))
	cfg, _ := json.Marshal(ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		Config: ocispec.ImageConfig{Env: []string{"PATH=/usr/bin:/bin"}, User: "65532"}, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diff}}})
	put := func(b []byte) ocispec.Descriptor {
		d := digest.FromBytes(b)
		if err := c.PutBlob(ctx, target, d, int64(len(b)), bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		return ocispec.Descriptor{Digest: d, Size: int64(len(b))}
	}
	cd, ld := put(cfg), put(layer)
	cd.MediaType, ld.MediaType = ocispec.MediaTypeImageConfig, ocispec.MediaTypeImageLayerGzip
	man, _ := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: cd, Layers: []ocispec.Descriptor{ld}})
	md, err := c.PutManifest(ctx, target, digest.FromBytes(man).String(), ocispec.MediaTypeImageManifest, man)
	if err != nil {
		t.Fatal(err)
	}
	idx, _ := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageManifest, Digest: md, Size: int64(len(man)), Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"}}}})
	if _, err := c.PutManifest(ctx, target, "1", ocispec.MediaTypeImageIndex, idx); err != nil {
		t.Fatal(err)
	}
}

// upstream is a registry that wants an anonymous Bearer token, like Docker Hub.
func newUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	inner, h := newRegistry(t, "")
	seedBase(t, host(inner), "library/tiny")
	var tokens atomic.Int32
	var srv *httptest.Server
	srv = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if !strings.HasPrefix(r.URL.Query().Get("scope"), "repository:library/tiny:pull") {
				http.Error(w, "bad scope", http.StatusForbidden)
				return
			}
			tokens.Add(1)
			_, _ = w.Write([]byte(`{"token":"anon"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer anon" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="up",scope="repository:library/tiny:pull"`, srv.URL))
			http.Error(w, `{"errors":[{"code":"UNAUTHORIZED"}]}`, http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &tokens
}

// ---- the builder under test ----

type env struct {
	gh     *fakeGH
	up     *httptest.Server
	tokens *atomic.Int32
	reg    *httptest.Server
	client builderv1connect.BuilderServiceClient
	cfg    map[string]any
}

func (e *env) config() json.RawMessage { b, _ := json.Marshal(e.cfg); return b }

func setup(t *testing.T, extra map[string]any) *env {
	e := &env{gh: newFakeGH(t)}
	e.up, e.tokens = newUpstream(t)
	e.reg, _ = newRegistry(t, e.up.URL)
	e.cfg = map[string]any{"registry": host(e.reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1, "detectDownloadMB": 64, "insecureRegistries": []string{host(e.up)}}
	for k, v := range extra {
		e.cfg[k] = v
	}
	p, err := gh.New(&sdk.Env{InstanceID: "test", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), e.config()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.Close(); p.Close() })
	e.client = builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL)
	return e
}

func (e *env) source(sha string) *builderv1.Source {
	return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: e.gh.repoURL(), Ref: "refs/heads/main", Commit: sha, Username: "x-access-token", Password: token}}}
}

func (e *env) build(t *testing.T, sha string, opts map[string]string) ([]*builderv1.BuildResponse, *builderv1.BuildResult, error) {
	t.Helper()
	if opts == nil {
		opts = map[string]string{}
	}
	if _, ok := opts["workflow"]; !ok {
		opts["workflow"] = "build.yml"
	}
	req := &builderv1.BuildRequest{BuildId: "b-" + sha[:4] + fmt.Sprint(len(opts)), Source: e.source(sha), Options: opts,
		ImageRef: host(e.reg) + "/p/hello:" + sha[:6]}
	stream, err := e.client.Build(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	var evs []*builderv1.BuildResponse
	var res *builderv1.BuildResult
	for stream.Receive() {
		evs = append(evs, stream.Msg())
		if r := stream.Msg().GetResult(); r != nil {
			res = r
		}
	}
	return evs, res, stream.Err()
}

func logs(evs []*builderv1.BuildResponse) string {
	var b strings.Builder
	for _, ev := range evs {
		if l := ev.GetLog(); l != nil {
			b.WriteString(l.Text + "\n")
		}
		if f := ev.GetStepFinished(); f != nil && f.Error != "" {
			b.WriteString("ERROR " + f.Error + "\n")
		}
	}
	return b.String()
}

// pulled reads the pushed image back: manifest, config, last layer's entries.
func pulled(t *testing.T, regHost, repo, dg string) (ocispec.Manifest, ocispec.Image, map[string]*tar.Header) {
	t.Helper()
	ctx := context.Background()
	c := &artifact.Registry{HTTP: http.DefaultClient, Insecure: func(string) bool { return true }}
	r := artifact.Repo{Host: regHost, Name: repo}
	body, _, err := c.Manifest(ctx, r, dg)
	if err != nil {
		t.Fatal(err)
	}
	var m ocispec.Manifest
	_ = json.Unmarshal(body, &m)
	var cfg ocispec.Image
	if err := c.BlobJSON(ctx, r, m.Config.Digest, &cfg); err != nil {
		t.Fatal(err)
	}
	rc, err := c.Blob(ctx, r, m.Layers[len(m.Layers)-1].Digest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(raw)) // docker save layers are plain tars
	if gz, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
		tr = tar.NewReader(gz)
	}
	hdrs := map[string]*tar.Header{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		hdrs[h.Name] = h
	}
	return m, cfg, hdrs
}

// ---- tests ----

func TestBuildThroughMirror(t *testing.T) {
	e := setup(t, nil)
	evs, res, err := e.build(t, shaOK, map[string]string{"artifact": "app-{arch}", "args": `--greeting "hi there"`, "port": "8080"})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs(evs))
	}
	out := logs(evs)
	for _, want := range []string{"Waiting for build.yml to start", "(queued)", "(in_progress)", "/acme/hello/actions/runs/10", "from Kild's mirror", "statically linked"} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lack %q:\n%s", want, out)
		}
	}
	if res.Skipped || !strings.HasPrefix(res.Digest, "sha256:") || res.ExternalUrl != e.gh.api.URL+"/acme/hello/actions/runs/10" {
		t.Fatalf("result: %v", res)
	}
	if res.StartCommand != `/app/hello --greeting 'hi there'` || !slices.Equal(res.Ports, []uint32{8080}) || res.User != "65532" || res.Platforms[0] != "linux/amd64" {
		t.Errorf("result: %v", res)
	}
	if res.Plan.GetOptions()["executable"] != "hello" || res.Plan.GetOptions()["artifact"] != "app-amd64" {
		t.Errorf("plan options: %v", res.Plan.GetOptions())
	}
	if e.gh.leaked.Load() != 0 {
		t.Errorf("the token was sent to the artifact storage host %d times", e.gh.leaked.Load())
	}
	if e.gh.noToken.Load() != 0 {
		t.Errorf("%d API calls went without the installation token", e.gh.noToken.Load())
	}
	m, cfg, hdrs := pulled(t, host(e.reg), "p/hello", res.Digest)
	if len(m.Layers) != 2 {
		t.Errorf("want base layer + artifact layer, got %d", len(m.Layers))
	}
	if !slices.Equal(cfg.Config.Entrypoint, []string{"/app/hello", "--greeting", "hi there"}) || cfg.Config.WorkingDir != "/app" || cfg.Config.Cmd != nil {
		t.Errorf("config: %+v", cfg.Config)
	}
	if _, ok := cfg.Config.ExposedPorts["8080/tcp"]; !ok || !slices.Contains(cfg.Config.Env, "PORT=8080") || !slices.Contains(cfg.Config.Env, "PATH=/usr/bin:/bin") {
		t.Errorf("ports/env: %+v", cfg.Config)
	}
	if cfg.Config.Labels["org.opencontainers.image.revision"] != shaOK || len(cfg.RootFS.DiffIDs) != 2 || len(cfg.History) == 0 {
		t.Errorf("labels/rootfs/history: %+v", cfg)
	}
	exe := hdrs["app/hello"]
	if exe == nil || exe.Mode != 0o755 || exe.Uid != 0 || exe.Gid != 0 {
		t.Fatalf("app/hello header: %+v (entries %v)", exe, keys(hdrs))
	}
	if h := hdrs["app/README.txt"]; h == nil || h.Mode != 0o644 {
		t.Errorf("README mode: %+v", h)
	}
	if hdrs["app/"] == nil || hdrs["app/static/"] == nil || hdrs["app/static/index.html"] == nil {
		t.Errorf("entries: %v", keys(hdrs))
	}

	// The same build id again returns the stored result without building.
	_, again, err := e.build(t, shaOK, map[string]string{"artifact": "app-{arch}", "args": `--greeting "hi there"`, "port": "8080"})
	if err != nil || again.Digest != res.Digest {
		t.Errorf("replay: %v %v", again, err)
	}
}

func keys(m map[string]*tar.Header) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestFailedRunsSkip(t *testing.T) {
	e := setup(t, nil)
	for sha, want := range map[string]string{shaFail: "finished as failure", shaCancel: "finished as cancelled"} {
		_, res, err := e.build(t, sha, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Skipped || !strings.Contains(res.SkipReason, want) || res.Digest != "" || !strings.Contains(res.ExternalUrl, "/actions/runs/") {
			t.Errorf("%s: %v", want, res)
		}
	}
}

func TestArchMismatch(t *testing.T) {
	e := setup(t, nil)
	evs, _, err := e.build(t, shaOK, map[string]string{"artifact": "app-arm64"})
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeAborted || !strings.Contains(err.Error(), "built for arm64, but the service runs on linux/amd64") {
		t.Fatalf("got %v\n%s", err, logs(evs))
	}
}

func TestUpstreamFallback(t *testing.T) {
	e := setup(t, nil)
	before := e.tokens.Load()
	evs, res, err := e.build(t, shaOK, map[string]string{"artifact": "app-amd64", "baseImage": host(e.up) + "/library/tiny:1"})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs(evs))
	}
	if out := logs(evs); !strings.Contains(out, "is not in Kild's mirror") || !strings.Contains(out, "0 mounted, 1 copied") {
		t.Errorf("logs:\n%s", out)
	}
	if e.tokens.Load() == before {
		t.Error("the upstream's Bearer challenge was never answered")
	}
	if m, _, _ := pulled(t, host(e.reg), "p/hello", res.Digest); len(m.Layers) != 2 {
		t.Errorf("layers: %d", len(m.Layers))
	}
}

func TestImageArchivePushedAsIs(t *testing.T) {
	e := setup(t, nil)
	evs, res, err := e.build(t, shaImage, nil)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs(evs))
	}
	if !strings.Contains(logs(evs), "image archive (docker)") || res.StartCommand != "/srv/run" || res.User != "1000" || !slices.Equal(res.Ports, []uint32{9000}) {
		t.Errorf("result %v\n%s", res, logs(evs))
	}
	if _, cfg, hdrs := pulled(t, host(e.reg), "p/hello", res.Digest); hdrs["srv/run"] == nil || cfg.Architecture != "amd64" {
		t.Errorf("pushed image: %v %v", cfg, keys(hdrs))
	}
}

func TestDetect(t *testing.T) {
	e := setup(t, nil)
	res, err := e.client.Detect(context.Background(), connect.NewRequest(&builderv1.DetectRequest{Source: e.source(shaOK)}))
	if err != nil {
		t.Fatal(err)
	}
	o := res.Msg.Plan.GetOptions()
	if !res.Msg.Matched || o["workflow"] != "build.yml" || o["executable"] != "hello" {
		t.Fatalf("detect: %v", res.Msg)
	}
	if want := "app-{arch}"; o["artifact"] != want && !strings.Contains(o["artifact"], "app-") {
		t.Errorf("artifact %q", o["artifact"])
	}
	if len(res.Msg.Plan.Steps) != 4 || res.Msg.Plan.StartCommand != "/app/hello" {
		t.Errorf("plan: %v", res.Msg.Plan)
	}

	res, err = e.client.Detect(context.Background(), connect.NewRequest(&builderv1.DetectRequest{Source: e.source(shaOK), Options: map[string]string{"workflow": "nope.yml"}}))
	if err != nil || res.Msg.Matched || !strings.Contains(strings.Join(res.Msg.Plan.Warnings, " "), "build.yml") {
		t.Errorf("unknown workflow: %v %v", res.Msg, err)
	}
	res, err = e.client.Detect(context.Background(), connect.NewRequest(&builderv1.DetectRequest{Source: &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: "https://x/a.tgz"}}}}))
	if err != nil || res.Msg.Matched || len(res.Msg.Plan.Warnings) == 0 {
		t.Errorf("archive source: %v %v", res.Msg, err)
	}
}

func TestValidate(t *testing.T) {
	e := setup(t, nil)
	res, err := e.client.Validate(context.Background(), connect.NewRequest(&builderv1.ValidateRequest{Request: &builderv1.BuildRequest{
		Source: e.source(shaOK), Options: map[string]string{"port": "99999", "args": `"open`, "executable": "../x"}, Platforms: []string{"linux/s390x"}}}))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, fe := range res.Msg.Diagnostics.GetErrors() {
		paths = append(paths, fe.Path)
	}
	for _, want := range []string{"/options/workflow", "/options/port", "/options/args", "/options/executable", "/platforms/0"} {
		if !slices.Contains(paths, want) {
			t.Errorf("no error at %s (got %v)", want, paths)
		}
	}
}

// A server takes the build for its own processor without a change of settings, whichever Kild has a release for.
func TestDefaultPlatforms(t *testing.T) {
	p, err := gh.New(&sdk.Env{})
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties struct{ Platforms struct{ Default []string } }
	}
	if err := json.Unmarshal(p.Info.InstanceSchema, &s); err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64", "riscv64"} {
		if def := s.Properties.Platforms.Default; !slices.Contains(def, "linux/"+arch) {
			t.Errorf("%s is not in %v: a server of that kind builds for another one", arch, def)
		}
	}
}

func TestConformance(t *testing.T) {
	f := newFakeGH(t)
	up, _ := newUpstream(t)
	reg, _ := newRegistry(t, up.URL)
	settings := config.NewResolver(nil, map[string]any{"conformance.builder.git_url": f.repoURL(), "conformance.builder.image_ref": host(reg) + "/conf/hello"})
	cfg, _ := json.Marshal(map[string]any{"registry": host(reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "builder", Settings: settings, Config: cfg,
		Definition: component.Definition{ID: gh.ID, Mode: component.ModeInProc, Factory: gh.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

var fixturePort atomic.Int32

// newServer is httptest.NewServer, on consecutive fixed ports from
// KILD_GH_FIXTURE_PORT when set (a manual run on a host with a port plan).
func newServer(h http.Handler) *httptest.Server {
	base, _ := strconv.Atoi(os.Getenv("KILD_GH_FIXTURE_PORT"))
	if base == 0 {
		return httptest.NewServer(h)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", base+int(fixturePort.Add(1))-1))
	if err != nil {
		panic(err)
	}
	srv := httptest.NewUnstartedServer(h)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	return srv
}

// TestServeFixtures serves the fake GitHub and registries for the real
// `kild conformance b/gh` CLI: it prints the config and env to use, then
// holds until the file KILD_GH_FIXTURE_HOLD names is removed (at most 15 min).
func TestServeFixtures(t *testing.T) {
	hold := os.Getenv("KILD_GH_FIXTURE_HOLD")
	if hold == "" {
		t.Skip("set KILD_GH_FIXTURE_HOLD (and KILD_GH_FIXTURE_PORT) to serve the conformance fixtures")
	}
	f := newFakeGH(t)
	up, _ := newUpstream(t)
	reg, _ := newRegistry(t, up.URL)
	cfg, _ := json.Marshal(map[string]any{"registry": host(reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1})
	fmt.Printf("FIXTURE_CONFIG=%s\nFIXTURE_GIT_URL=%s\nFIXTURE_IMAGE_REF=%s\n", cfg, f.repoURL(), host(reg)+"/conf/hello")
	if err := os.WriteFile(hold, []byte("serving\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(15 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(hold); err != nil {
			return
		}
	}
}
