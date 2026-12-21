package fj_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/fj"
	"github.com/lu2000luk/kild/plugins/builder/internal/cibuild/citest"
	"github.com/lu2000luk/kild/test/conformance"
)

const token = "fj-kild-test"

var (
	shaOK     = strings.Repeat("a", 40)
	shaFail   = strings.Repeat("b", 40)
	shaDigest = strings.Repeat("c", 40)
)

type fakeRun struct {
	id     int64
	sha    string
	seq    []string // Forgejo status words, one per read; the last one stays
	digest string
}

// fakeFJ answers as Forgejo (bare arrays, commit_sha, one status word,
// artifacts served directly) or as Gitea (GitHub's shapes, a redirect to
// blob storage), from the recorded shapes in testdata.
type fakeFJ struct {
	t       *testing.T
	gitea   bool
	version string
	api     *httptest.Server
	storage *httptest.Server
	zip     []byte

	mu      sync.Mutex
	runs    []*fakeRun
	leaked  atomic.Int32
	noToken atomic.Int32
}

func load(t *testing.T, name string) map[string]any {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func newFake(t *testing.T, gitea bool, version string) *fakeFJ {
	f := &fakeFJ{t: t, gitea: gitea, version: version,
		zip: citest.Zip(t, map[string][]byte{"hello": citest.HelloExe(t, "amd64")})}
	f.runs = []*fakeRun{
		{id: 500, sha: shaOK, seq: []string{"waiting", "running", "success"}},
		{id: 501, sha: shaFail, seq: []string{"failure"}},
		{id: 502, sha: shaDigest, seq: []string{"success"}, digest: "sha256:" + strings.Repeat("0", 64)},
	}
	f.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			f.leaked.Add(1)
		}
		_, _ = w.Write(f.zip)
	}))
	t.Cleanup(f.storage.Close)
	mux := http.NewServeMux()
	const p = "/api/v1/repos/acme/hello/actions"
	j := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	list := func(w http.ResponseWriter, key string, items []any) {
		if f.gitea {
			j(w, map[string]any{key: items, "total_count": len(items)})
			return
		}
		if key == "workflow_runs" { // Forgejo wraps runs too, but not artifacts or jobs
			j(w, map[string]any{key: items, "total_count": len(items)})
			return
		}
		j(w, items)
	}
	mux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, r *http.Request) { j(w, map[string]string{"version": f.version}) })
	mux.HandleFunc("GET "+p+"/runs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		defer f.mu.Unlock()
		known := false
		for _, run := range f.runs {
			known = known || run.sha == q.Get("head_sha")
		}
		if !known && q.Get("head_sha") != "" {
			f.runs = append(f.runs, &fakeRun{id: 600 + int64(len(f.runs)), sha: q.Get("head_sha"), seq: []string{"success"}})
		}
		var out []any
		for _, run := range f.runs {
			if (q.Get("head_sha") == "" || run.sha == q.Get("head_sha")) && (q.Get("status") == "" || run.seq[0] == q.Get("status")) {
				out = append(out, f.runJSON(run, false))
			}
		}
		list(w, "workflow_runs", out)
	})
	mux.HandleFunc("GET "+p+"/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if run := f.run(r.PathValue("id")); run != nil {
			j(w, f.runJSON(run, true))
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET "+p+"/runs/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		run := f.run(r.PathValue("id"))
		f.mu.Unlock()
		a := load(t, "forgejo_artifact.json")
		a["id"], a["size_in_bytes"] = run.id*10, len(f.zip)
		a["archive_download_url"] = fmt.Sprintf("%s%s/artifacts/%d/zip", f.api.URL, p, run.id*10)
		if run.digest != "" {
			a["digest"] = run.digest
		}
		list(w, "artifacts", []any{a})
	})
	mux.HandleFunc("GET "+p+"/artifacts/{id}/zip", func(w http.ResponseWriter, r *http.Request) {
		if f.gitea {
			http.Redirect(w, r, f.storage.URL+"/blob?sig=short", http.StatusFound)
			return
		}
		_, _ = w.Write(f.zip)
	})
	mux.HandleFunc("GET "+p+"/runs/{id}/jobs", func(w http.ResponseWriter, r *http.Request) {
		list(w, "jobs", []any{map[string]any{"id": 9001, "status": "running"}})
	})
	mux.HandleFunc("GET "+p+"/jobs/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("Set up job\nRun go build\n"))
	})
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token "+token {
			f.noToken.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeFJ) run(id string) *fakeRun {
	n, _ := strconv.ParseInt(id, 10, 64)
	for _, r := range f.runs {
		if r.id == n {
			return r
		}
	}
	return nil
}

// runJSON renders a run in the server's shape; advance moves it one status on.
func (f *fakeFJ) runJSON(r *fakeRun, advance bool) map[string]any {
	st := r.seq[0]
	if advance && len(r.seq) > 1 {
		r.seq = r.seq[1:]
	}
	url := fmt.Sprintf("%s/acme/hello/actions/runs/%d", f.api.URL, r.id-480)
	if !f.gitea {
		m := load(f.t, "forgejo_run.json")
		m["id"], m["commit_sha"], m["status"], m["html_url"], m["index_in_repo"] = r.id, r.sha, st, url, r.id-480
		return m
	}
	m := load(f.t, "gitea_run.json")
	m["id"], m["head_sha"], m["html_url"], m["run_number"] = r.id, r.sha, url, r.id-480
	switch st {
	case "waiting":
		m["status"], m["conclusion"] = "queued", ""
	case "running":
		m["status"], m["conclusion"] = "in_progress", ""
	default:
		m["status"], m["conclusion"] = "completed", st
	}
	return m
}

func (f *fakeFJ) repoURL() string { return f.api.URL + "/acme/hello.git" }

func build(t *testing.T, b *citest.Builder, f *fakeFJ, id, sha string, opts map[string]string) ([]*builderv1.BuildResponse, *builderv1.BuildResult, error) {
	t.Helper()
	if opts == nil {
		opts = map[string]string{}
	}
	opts["workflow"] = "build.yml"
	return b.Build(t, id, citest.Source(f.repoURL(), "refs/heads/main", sha, token), opts)
}

// Forgejo and Gitea: the run is waited for, its artifact downloaded (Gitea's
// redirect without the token) and the CI log copied.
func TestBuildBothShapes(t *testing.T) {
	for _, c := range []struct {
		gitea   bool
		version string
	}{{false, "16.0.1+gitea-1.22.0"}, {true, "1.25.2"}} {
		f := newFake(t, c.gitea, c.version)
		b := citest.Start(t, fj.New, nil)
		evs, res, err := build(t, b, f, fmt.Sprintf("ok-%v", c.gitea), shaOK, map[string]string{"artifact": "hello-{arch}"})
		if err != nil {
			t.Fatalf("gitea=%v: %v\n%s", c.gitea, err, citest.Logs(evs))
		}
		out := citest.Logs(evs)
		for _, want := range []string{"build.yml run #20", "Run go build", "statically linked"} {
			if !strings.Contains(out, want) {
				t.Errorf("gitea=%v: logs lack %q:\n%s", c.gitea, want, out)
			}
		}
		if res.Skipped || res.ExternalUrl != f.api.URL+"/acme/hello/actions/runs/20" || res.StartCommand != "/app/hello" || res.Plan.GetOptions()["artifact"] != "hello-{arch}" {
			t.Errorf("gitea=%v: %v", c.gitea, res)
		}
		if f.leaked.Load() != 0 || f.noToken.Load() != 0 {
			t.Errorf("gitea=%v: token leaked %d, missing %d", c.gitea, f.leaked.Load(), f.noToken.Load())
		}
	}
}

// 11: a server too old for the API names the minimum version.
func TestForgejoVersion(t *testing.T) {
	for version, want := range map[string]string{
		"15.0.2+gitea-1.22.0": "Forgejo 15.0.2+gitea-1.22.0 is too old for b/fj",
		"1.24.6":              "came with Gitea 1.25",
	} {
		f := newFake(t, !strings.Contains(version, "+gitea"), version)
		b := citest.Start(t, fj.New, nil)
		evs, _, err := build(t, b, f, "old", shaOK, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\n%s", version, err, citest.Logs(evs))
		}
	}
	f := newFake(t, false, "17.0.0-178-4e13368+gitea-1.22.0") // a development build of a new enough release
	b := citest.Start(t, fj.New, map[string]any{"minVersion": "17.0"})
	if evs, _, err := build(t, b, f, "dev", strings.Repeat("d", 40), nil); err != nil {
		t.Errorf("dev build: %v\n%s", err, citest.Logs(evs))
	}
}

func TestFailedRunSkips(t *testing.T) {
	f := newFake(t, false, "16.0.0+gitea-1.22.0")
	b := citest.Start(t, fj.New, nil)
	_, res, err := build(t, b, f, "fail", shaFail, nil)
	if err != nil || !res.Skipped || !strings.Contains(res.SkipReason, "failed: there is nothing to deploy") {
		t.Fatalf("%v %v", res, err)
	}
}

// A checksum the forge announces must match what arrived.
func TestChecksum(t *testing.T) {
	f := newFake(t, true, "1.25.0")
	b := citest.Start(t, fj.New, nil)
	_, _, err := build(t, b, f, "sum", shaDigest, nil)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("got %v", err)
	}
}

func TestDetect(t *testing.T) {
	f := newFake(t, false, "16.0.0+gitea-1.22.0")
	b := citest.Start(t, fj.New, nil)
	f.mu.Lock()
	f.runs[0].seq = []string{"success"}
	f.runs[2].seq = []string{"failure"} // the newest successful run is the one to read
	f.mu.Unlock()
	res, err := b.Client.Detect(context.Background(), connect.NewRequest(&builderv1.DetectRequest{Source: citest.Source(f.repoURL(), "refs/heads/main", shaOK, token)}))
	if err != nil {
		t.Fatal(err)
	}
	if o := res.Msg.Plan.GetOptions(); !res.Msg.Matched || o["workflow"] != "build.yml" || o["executable"] != "hello" {
		t.Fatalf("detect: %v", res.Msg)
	}
}

func TestConformance(t *testing.T) {
	f := newFake(t, false, "16.0.0+gitea-1.22.0")
	reg, _ := citest.Registry(t)
	settings := config.NewResolver(nil, map[string]any{"conformance.builder.git_url": f.repoURL(), "conformance.builder.image_ref": citest.Host(reg) + "/conf/hello"})
	cfg, _ := json.Marshal(map[string]any{"registry": citest.Host(reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1, "token": token})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "builder", Settings: settings, Config: cfg,
		Definition: component.Definition{ID: fj.ID, Mode: component.ModeInProc, Factory: fj.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
