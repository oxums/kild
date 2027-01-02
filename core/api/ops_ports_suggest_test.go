package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oxums/kild/core/api"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/store"
)

func suggestURL(id string) string { return "/v1/resources/" + id + "/ports/suggested" }

func (c *client) suggested(id string) (v api.SuggestedPorts) {
	c.h.t.Helper()
	c.ok("GET", suggestURL(id), nil, &v)
	return v
}

func has(v api.SuggestedPorts, port int, from string) bool {
	return slices.ContainsFunc(v.Items, func(p api.SuggestedPort) bool { return p.Port == port && slices.Contains(p.From, from) })
}

// One of two machines takes calls and never answers: what the other one says still counts, and nobody waits longer
// than net.ports.suggest.timeout. When it has the only replica, the answer does not say that nothing runs.
func TestSuggestedPortsWithASilentMachine(t *testing.T) {
	h, owner, n := viaHarness(t, withAgent)
	berlin := owner.joins(n, "berlin", berlinAddress)
	owner.takes("berlin")
	env := owner.project("suggest").Environment.ID
	run := func(name string, cfg map[string]any) string {
		t.Helper()
		id, _ := owner.stageService(env, name)
		cfg["domains"] = []map[string]any{viaPort(0, "")}
		delete(cfg["domains"].([]map[string]any)[0], "publicPort")
		owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", configChange(id, cfg), nil)
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
		owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" })
		return id
	}
	both := run("both", map[string]any{"replicas": 2, "placement": map[string]any{"nodes": []string{"server", "berlin"}, "spread": "spread"}})
	there := run("there", map[string]any{"placement": map[string]any{"nodes": []string{"berlin"}}})
	for _, id := range []string{both, there} { // over the link too
		if v := owner.suggested(id); !v.Live || !has(v, 25565, "listening") {
			t.Fatalf("while both answer: %+v", v)
		}
	}

	h.set("cluster.call.timeout", 60_000)
	h.set("net.ports.suggest.timeout", 2000)
	berlin.Hang.Store(true)
	start := time.Now()
	if v := owner.suggested(both); !v.Live || !has(v, 25565, "listening") {
		t.Errorf("the server's replica was not heard: %+v", v)
	}
	if v := owner.suggested(there); v.Live || strings.Contains(v.Reason, "no running") {
		t.Errorf("nobody knows what runs on berlin: %+v", v)
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Errorf("two answers took %s", took)
	}
}

// Who may only look at a service learns nothing of its ports. And a service gets no look into an image in Kild's own
// registry that was not built for it, whichever way its reference got into the service.
func TestSuggestedPortsRights(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	mine, other := owner.project("mine"), owner.project("other")
	env := mine.Environment.ID

	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
	srv := httptest.NewServer(reg.Handler())
	defer srv.Close()
	digest := pushExposing(t, reg, srv.URL, "other/app", 7777)
	secret := registry.RefHost(h.cfg) + "/other/app@" + digest

	deployed := func(p created, name string, source map[string]string) string {
		t.Helper()
		var cs changeset
		owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "service", "source": source}}, &cs)
		id := cs.Changes[len(cs.Changes)-1].ResourceID
		owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
		dep := owner.waitStatus(p.Environment.ID, id, func(s statusOut) bool { return s.State == "active" }).DeploymentID
		d, err := h.st.GetDeployment(t.Context(), dep)
		if err != nil {
			t.Fatal(err)
		}
		d.ImageDigest = secret // of the other service as its build left it, of this one as hold.go writes it down
		if err := h.st.UpdateDeploymentProgress(store.WithActor(t.Context(), "system"), d); err != nil {
			t.Fatal(err)
		}
		return id
	}
	built := deployed(other, "app", map[string]string{"repo": "github.com/acme/app"})
	if v := owner.suggested(built); !has(v, 7777, "image") {
		t.Fatalf("the service it was built for does not get it: %+v", v)
	}
	web := deployed(mine, "web", map[string]string{"image": secret})
	if v := owner.suggested(web); has(v, 7777, "image") {
		t.Errorf("a typed reference shows another project's image: %+v", v)
	}
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]string{"repo": "github.com/acme/web"}}}, nil)
	if v := owner.suggested(web); has(v, 7777, "image") {
		t.Errorf("staging a repository over it shows what it was: %+v", v)
	}

	viewer, editor, stranger := h.user(owner, "vera@example.com", "user"), h.user(owner, "ed@example.com", "user"), h.user(owner, "sam@example.com", "user")
	for who, role := range map[string]string{"vera@example.com": "viewer", "ed@example.com": "editor"} {
		owner.ok("PUT", "/v1/projects/"+mine.Project.ID+"/members/"+memberID(t, owner, who), map[string]any{"role": role}, nil)
	}
	editor.ok("GET", suggestURL(web), nil, nil)
	viewer.ok("GET", "/v1/environments/"+env+"/view", nil, nil)
	viewer.fails(http.StatusForbidden, "", "GET", suggestURL(web), nil)
	stranger.fails(http.StatusNotFound, "", "GET", suggestURL(web), nil)
	editor.fails(http.StatusNotFound, "", "GET", suggestURL(built), nil)
}

// pushExposing puts an image without layers that exposes a port into the registry.
func pushExposing(t *testing.T, reg *registry.Registry, base, repo string, port int) string {
	t.Helper()
	user, password := reg.Credentials()
	sum := func(b string) string { s := sha256.Sum256([]byte(b)); return "sha256:" + hex.EncodeToString(s[:]) }
	send := func(method, url, kind, body string) *http.Response {
		t.Helper()
		if !strings.HasPrefix(url, "http") {
			url = base + url
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		req.SetBasicAuth(user, password)
		req.Header.Set("Content-Type", kind)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d", method, url, res.StatusCode)
		}
		return res
	}
	conf := fmt.Sprintf(`{"os":"linux","architecture":"amd64","config":{"ExposedPorts":{"%d/tcp":{}}}}`, port)
	up := send("POST", "/v2/"+repo+"/blobs/uploads/", "", "").Header.Get("Location")
	send("PUT", up+"?digest="+sum(conf), "application/octet-stream", conf)
	const kind = "application/vnd.oci.image.manifest.v1+json"
	m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, kind, sum(conf), len(conf))
	send("PUT", "/v2/"+repo+"/manifests/"+sum(m), kind, m)
	return sum(m)
}
