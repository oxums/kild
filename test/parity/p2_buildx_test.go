package parity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Buildx area (OXU-642): the pull-through registry cache, image auto-update
// and the GitHub Actions builder (b/gh). Upstream registries and GitHub are
// faked here with httptest servers.

// fakeRegistry is a tiny OCI distribution server: manifests by tag and digest, blobs.
type fakeRegistry struct {
	mu        sync.Mutex
	manifests map[string][]byte // "repo:tag" and "repo@digest"
	blobs     map[string][]byte
	hits      map[string]int // "manifest" / "blob" GETs and HEADs
	down      bool
	srv       *httptest.Server
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{manifests: map[string][]byte{}, blobs: map[string][]byte{}, hits: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func ociDigest(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }

// push stores an image whose layer holds content and tags it; it returns the manifest digest.
func (f *fakeRegistry) push(repo, tag, content string) string {
	cfg := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","config":{"Labels":{"parity":%q}}}`, content))
	layer := []byte(content)
	m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": ociDigest(cfg), "size": len(cfg)},
		"layers": []map[string]any{{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": ociDigest(layer), "size": len(layer)}}})
	dg := ociDigest(m)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobs[ociDigest(cfg)], f.blobs[ociDigest(layer)] = cfg, layer
	f.manifests[repo+":"+tag], f.manifests[repo+"@"+dg] = m, m
	return dg
}

func (f *fakeRegistry) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[kind]
}

func (f *fakeRegistry) setDown(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	if p == "" || p == "/v2" {
		_, _ = w.Write([]byte("{}"))
		return
	}
	if name, ref, ok := strings.Cut(p, "/manifests/"); ok {
		key := name + ":" + ref
		if strings.HasPrefix(ref, "sha256:") {
			key = name + "@" + ref
		}
		m, found := f.manifests[key]
		if !found {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"no such manifest"}]}`))
			return
		}
		f.hits["manifest"]++
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", ociDigest(m))
		w.Header().Set("Content-Length", fmt.Sprint(len(m)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(m)
		}
		return
	}
	if _, dg, ok := strings.Cut(p, "/blobs/"); ok {
		b, found := f.blobs[dg]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"code":"BLOB_UNKNOWN","message":"no such blob"}]}`))
			return
		}
		f.hits["blob"]++
		w.Header().Set("Docker-Content-Digest", dg)
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(b)
		}
		return
	}
	http.NotFound(w, r)
}

// registryGet fetches a path from Kild's embedded registry.
func registryGet(t *testing.T, method, url string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v (is the embedded registry running? another program may hold its port: run with KILD_REGISTRY_LISTEN=127.0.0.1:<free port>)", method, url, err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b
}

// mirrorUpstream adds the fake as a pull-through upstream named name (until
// the test ends) and returns the embedded registry's address.
func mirrorUpstream(t *testing.T, c *client, name string, f *fakeRegistry) string {
	t.Helper()
	var cfg struct {
		Values []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		} `json:"values"`
	}
	c.ok(t, "GET", "/v1/config", nil, &cfg)
	var ups []map[string]any
	for _, v := range cfg.Values {
		if v.Key == "registry.mirror.upstreams" {
			_ = json.Unmarshal(v.Value, &ups)
		}
	}
	ups = append(ups, map[string]any{"name": name, "url": f.srv.URL, "enabled": true})
	c.ok(t, "PUT", "/v1/config/instance/registry.mirror.upstreams", map[string]any{"value": ups}, nil)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/config/instance/registry.mirror.upstreams", nil, nil) })

	var hosts []struct{ Upstream, Mirror string }
	c.ok(t, "GET", "/v1/cache/mirrors/hosts", nil, &hosts)
	for _, h := range hosts {
		if h.Upstream == name {
			addr, _, _ := strings.Cut(h.Mirror, "/")
			return addr
		}
	}
	t.Fatalf("GET /v1/cache/mirrors/hosts does not list the new upstream %s: %+v", name, hosts)
	return ""
}

func TestBuildxPullThroughCache(t *testing.T) {
	c := item(t, "buildx.pull-through-cache")
	f := newFakeRegistry(t)
	dg := f.push("library/app", "1", "layer one")
	up := fmt.Sprintf("fake%d.parity.test", seq.Add(1))
	addr := mirrorUpstream(t, c, up, f)
	base := "http://" + addr + "/v2/mirror/" + up + "/library/app"

	code, hdr, body := registryGet(t, "GET", base+"/manifests/1")
	if code != 200 || hdr.Get("Docker-Content-Digest") != dg {
		t.Fatalf("first pull through the cache: %d digest %q (want %s) %s", code, hdr.Get("Docker-Content-Digest"), dg, body)
	}
	var m struct{ Layers []struct{ Digest string } }
	if err := json.Unmarshal(body, &m); err != nil || len(m.Layers) != 1 {
		t.Fatalf("the cached manifest is not the upstream's: %s", body)
	}
	code, _, blob := registryGet(t, "GET", base+"/blobs/"+m.Layers[0].Digest)
	if code != 200 || string(blob) != "layer one" {
		t.Fatalf("pulling the layer through the cache: %d %q", code, blob)
	}
	manifests, blobs := f.count("manifest"), f.count("blob")

	// Pulled again: served from the cache, upstream untouched.
	registryGet(t, "GET", base+"/manifests/1")
	registryGet(t, "GET", base+"/manifests/"+dg)
	if code, _, blob = registryGet(t, "GET", base+"/blobs/"+m.Layers[0].Digest); code != 200 || string(blob) != "layer one" {
		t.Fatalf("second pull of the layer: %d %q", code, blob)
	}
	if f.count("blob") != blobs || f.count("manifest") != manifests {
		t.Errorf("a second pull reached upstream: manifests %d→%d, blobs %d→%d", manifests, f.count("manifest"), blobs, f.count("blob"))
	}

	// Upstream down: what is cached still pulls.
	f.setDown(true)
	if code, _, _ = registryGet(t, "GET", base+"/manifests/"+dg); code != 200 {
		t.Errorf("with upstream down the cached manifest answers %d", code)
	}
	if code, _, _ = registryGet(t, "GET", base+"/blobs/"+m.Layers[0].Digest); code != 200 {
		t.Errorf("with upstream down the cached layer answers %d", code)
	}
	f.setDown(false)

	// The cache is read-only.
	if code, _, _ = registryGet(t, "PUT", base+"/manifests/2"); code != 405 && code != 401 && code != 403 {
		t.Errorf("pushing into the pull-through cache answered %d", code)
	}

	var st struct {
		Upstreams []struct {
			Name  string `json:"name"`
			Stats struct {
				Hits   int64 `json:"hits"`
				Misses int64 `json:"misses"`
			} `json:"stats"`
		} `json:"upstreams"`
	}
	c.ok(t, "GET", "/v1/cache/mirrors", nil, &st)
	ok := false
	for _, u := range st.Upstreams {
		if u.Name == up {
			ok = u.Stats.Misses >= 1 && u.Stats.Hits >= 1
		}
	}
	if !ok {
		t.Errorf("GET /v1/cache/mirrors shows no hits and misses for %s: %s", up, toJSON(st.Upstreams))
	}

	// Purging one upstream: the next pull fetches again.
	c.ok(t, "POST", "/v1/cache/mirrors/"+up+"/purge", map[string]any{"confirm": up}, nil)
	manifests = f.count("manifest")
	if code, _, _ = registryGet(t, "GET", base+"/manifests/1"); code != 200 || f.count("manifest") == manifests {
		t.Errorf("after a purge the image was served without asking upstream (%d)", code)
	}
}

type imageUpdate struct {
	Image, Mode, Status, Current, Latest, Target, DeploymentID, Error string
}

func TestBuildxImageAutoUpdate(t *testing.T) {
	c := item(t, "buildx.image-auto-update")
	f := newFakeRegistry(t)
	first := f.push("parity/app", "1", "version one")
	host := strings.TrimPrefix(f.srv.URL, "http://")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "follower", "kind": "service", "source": map[string]string{"image": host + "/parity/app:1"},
		"config": map[string]any{"imageUpdates": "notify"}})
	p.deployOne(t, id)

	var st imageUpdate
	check := func() {
		t.Helper()
		c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
		if st.Error != "" {
			t.Fatalf("checking the tag failed: %s", st.Error)
		}
	}
	check()
	if st.Mode != "notify" || st.Latest != first || st.Status != "up-to-date" {
		t.Fatalf("first check: %+v, want notify, up-to-date at %s", st, first)
	}

	second := f.push("parity/app", "1", "version two")
	check()
	if st.Status != "available" || st.Latest != second {
		t.Fatalf("after the tag moved: %+v, want available %s", st, second)
	}
	var list []imageUpdate
	c.ok(t, "GET", "/v1/image-updates?projectId="+p.ID, nil, &list)
	if len(list) != 1 || list[0].Status != "available" {
		t.Errorf("GET /v1/image-updates lists %+v", list)
	}

	// notify mode deploys nothing by itself; apply deploys the new digest, pinned.
	if n := len(p.deployments(t, id)); n != 1 {
		t.Errorf("notify mode deployed by itself (%d deployments)", n)
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/apply", nil, &st)
	eventually(t, func() string {
		return fmt.Sprintf("the update never went live: %+v; deployments %s", st, toJSON(p.deployments(t, id)))
	}, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/image-update", nil, &st)
		// It goes live at once and counts once it soaked (autoupdate.soak).
		return st.Current == second || (st.Target == second && st.DeploymentID != "" && (st.Status == "soaking" || st.Status == "up-to-date"))
	})
	ds := p.deployments(t, id)
	if len(ds) < 2 {
		t.Fatalf("applying the update made no deployment (%d)", len(ds))
	}
	p.waitActive(t, id)
}

// fakeGitHub answers the Actions API calls b/gh makes for one repository.
func fakeGitHub(t *testing.T, repo, conclusion string) (*httptest.Server, *sync.Map) {
	t.Helper()
	seen := &sync.Map{}
	run := map[string]any{"id": 99, "run_number": 5, "run_attempt": 1, "status": "completed", "conclusion": conclusion,
		"html_url": "https://github.example/" + repo + "/actions/runs/99", "head_sha": "0123456789abcdef0123456789abcdef01234567", "head_branch": "main", "event": "push"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.Path, true)
		w.Header().Set("Content-Type", "application/json")
		pre := "/repos/" + repo + "/actions/"
		switch r.URL.Path {
		case pre + "workflows":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "workflows": []map[string]any{{"id": 7, "name": "build", "path": ".github/workflows/build.yml", "state": "active"}}})
		case pre + "workflows/7/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "workflow_runs": []any{run}})
		case pre + "runs/99":
			_ = json.NewEncoder(w).Encode(run)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func TestBuildxGhBuilder(t *testing.T) {
	c := item(t, "buildx.gh-builder")
	name := fmt.Sprintf("ghapp%d", seq.Add(1))
	gh, seen := fakeGitHub(t, "acme/"+name, "failure")
	newComponent(t, c, "b/gh", "parity-gh-"+name, map[string]any{"apiURL": gh.URL, "token": "ghp_parity", "pollIntervalSeconds": 1})

	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": name, "kind": "service", "source": map[string]string{"repo": "github.com/acme/" + name, "branch": "main"},
		"config": map[string]any{"builder": "actions", "ghWorkflow": "build.yml", "ghExecutable": "app"}})
	p.apply(t, true, "parity: b/gh")
	var d deployment
	eventually(t, func() string { return fmt.Sprintf("the b/gh deployment never finished: %+v", d) }, func() bool {
		ds := p.deployments(t, id)
		if len(ds) == 0 {
			return false
		}
		d = ds[0]
		return d.State != "queued" && d.State != "building" && d.State != "deploying"
	})
	if _, ok := seen.Load("/repos/acme/" + name + "/actions/workflows/7/runs"); !ok {
		t.Errorf("b/gh never asked GitHub for the workflow's runs (deployment %+v)", d)
	}
	// A failed workflow run means nothing to deploy: skipped, with the run named.
	if d.State != "skipped" || !strings.Contains(d.Message, "#5") || !strings.Contains(d.Message, "failure") {
		t.Errorf("a failed workflow run should skip the deployment and say so; got %s: %q", d.State, d.Message)
	}
}
