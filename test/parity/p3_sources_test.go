package parity

import (
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/plugins/source/gitlab/gltest"
)

// P3 sources (docs/29, D101–D104). Public API only; GitLab and Railway are
// fakes in this test process, never the real services.

// A GitLab source: added like any component, its webhook refuses a wrong
// secret and accepts the right one, and it reports OAuth as not set up.
func TestSourcesGitLabWebhook(t *testing.T) {
	c := item(t, "sources.gitlab-webhook")
	fake := gltest.New()
	defer fake.Close()
	var ci struct{ ID string }
	name := fmt.Sprintf("Parity GitLab %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "g/gitlab", "name": name,
		"config": map[string]any{"url": fake.Srv.URL, "token": gltest.Token, "webhookSecret": "parity-secret"}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })
	var comp struct {
		Instance struct{ State, LastError string }
	}
	eventually(t, func() string { return fmt.Sprintf("the GitLab source never started serving: %+v", comp.Instance) }, func() bool {
		return c.call("GET", "/v1/components/"+ci.ID, nil, &comp) == nil && comp.Instance.State == "serving"
	})

	var oauth struct{ Enabled, Connected bool }
	c.ok(t, "GET", "/v1/sources/"+ci.ID+"/oauth", nil, &oauth)
	if oauth.Enabled || oauth.Connected {
		t.Fatalf("oauth = %+v, want not set up", oauth)
	}

	push := map[string]any{"object_kind": "push", "ref": "refs/heads/main", "before": strings.Repeat("0", 40), "after": gltest.SHA("parity"),
		"user_username": "dev", "project": map[string]any{"path_with_namespace": "acme/web"}, "commits": []any{}}
	code, _, body, err := c.raw("POST", "/webhooks/"+ci.ID, push, "X-Gitlab-Event: Push Hook", "X-Gitlab-Token: wrong")
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: %d %s %v", code, body, err)
	}
	code, _, body, err = c.raw("POST", "/webhooks/"+ci.ID, push, "X-Gitlab-Event: Push Hook", "X-Gitlab-Token: parity-secret")
	if err != nil || code != http.StatusAccepted {
		t.Fatalf("right secret: %d %s %v", code, body, err)
	}
}

// A deploy key for g/git: an OpenSSH ed25519 pair whose halves match.
func TestSourcesGitDeployKey(t *testing.T) {
	c := item(t, "sources.git-deploy-key")
	var k struct{ PrivateKey, PublicKey string }
	c.ok(t, "POST", "/v1/sources/deploy-keys", nil, &k)
	priv, err := ssh.ParseRawPrivateKey([]byte(k.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv.(*ed25519.PrivateKey))
	if err != nil || string(signer.PublicKey().Marshal()) != string(pub.Marshal()) {
		t.Fatalf("the public key does not match the private one: %v", err)
	}
}

// A Railway project read over a (fake) GraphQL API: preview reports what it
// can't map, stage puts the services in the draft, nothing deploys.
func TestImportsRailway(t *testing.T) {
	c := item(t, "imports.railway")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rw-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		switch {
		case strings.Contains(q, "volumes"):
			_, _ = io.WriteString(w, `{"data":{"project":{"volumes":{"edges":[]}}}}`)
		case strings.Contains(q, "environments"):
			_, _ = io.WriteString(w, `{"data":{"project":{"name":"shop","services":{"edges":[{"node":{"id":"s1","name":"web"}},{"node":{"id":"s2","name":"Postgres"}}]},"environments":{"edges":[{"node":{"id":"e1","name":"production"}}]}}}}`)
		case strings.Contains(q, `"s1"`):
			_, _ = io.WriteString(w, `{"data":{"serviceInstance":{"source":{"image":"nginx:1"},"startCommand":"","healthcheckPath":"/","numReplicas":1},"variables":{"DATABASE_URL":"${{ Postgres.DATABASE_URL }}"},"domains":{"serviceDomains":[{"domain":"web.up.railway.app","targetPort":80}],"customDomains":[{"domain":"shop.example.com"}]}}}`)
		default:
			_, _ = io.WriteString(w, `{"data":{"serviceInstance":{"source":{"image":"ghcr.io/railwayapp-templates/postgres-ssl:16"}},"variables":{},"domains":{"serviceDomains":[],"customDomains":[]}}}`)
		}
	}))
	defer api.Close()
	opsSet(t, c, "imports.api.railway_url", api.URL)
	p := newProject(t, c)
	var pv struct {
		Result struct {
			Source   string
			Unmapped []struct{ Item, Why string }
		}
		Plan struct{ Resources []struct{ Key, Name string } }
	}
	c.ok(t, "POST", p.envPath()+"/imports/preview", map[string]any{"from": "railway", "railway": map[string]any{"token": "rw-token", "projectId": "p1"}}, &pv)
	if len(pv.Plan.Resources) < 2 || !strings.Contains(fmt.Sprint(pv.Result.Unmapped), "shop.example.com") {
		t.Fatalf("preview: %+v", pv)
	}
	var staged struct{ IDs map[string]string }
	c.ok(t, "POST", p.envPath()+"/imports/stage", map[string]any{"source": pv.Result.Source}, &staged)
	if staged.IDs["web"] == "" || staged.IDs["postgres"] == "" {
		t.Fatalf("staged %v", staged.IDs)
	}
	if v := p.view(t); v.Changeset == nil {
		t.Fatal("the import is not in a draft changeset") // staged for review, never applied
	}
}

// Heroku: Procfile processes, add-ons and config vars become a reviewable draft.
func TestImportsHeroku(t *testing.T) {
	c := item(t, "imports.heroku")
	p := newProject(t, c)
	var pv struct {
		Result struct {
			Source   string
			Config   map[string]map[string]any
			Unmapped []struct{ Item, Why string }
		}
	}
	c.ok(t, "POST", p.envPath()+"/imports/preview", map[string]any{"from": "heroku", "heroku": map[string]any{
		"appJson":    `{"name":"blog","addons":["heroku-postgresql:essential-0","papertrail"]}`,
		"procfile":   "web: node server.js\nworker: node worker.js\nrelease: node migrate.js",
		"configVars": `{"API_KEY":"k"}`,
		"repository": "https://github.com/acme/blog",
	}}, &pv)
	if !strings.Contains(fmt.Sprint(pv.Result.Unmapped), "papertrail") || pv.Result.Config["web"]["preDeployCommand"] != "node migrate.js" {
		t.Fatalf("preview: %+v", pv.Result)
	}
	var staged struct{ IDs map[string]string }
	c.ok(t, "POST", p.envPath()+"/imports/stage", map[string]any{"source": pv.Result.Source, "config": pv.Result.Config}, &staged)
	for _, k := range []string{"web", "worker", "postgres"} {
		if staged.IDs[k] == "" {
			t.Fatalf("%s not staged: %v", k, staged.IDs)
		}
	}
}

// The public status page: off until turned on, then anyone can read it,
// with the incidents an admin posts.
func TestStatusPagePublic(t *testing.T) {
	c := item(t, "statuspage.public")
	anon := newClient(c.base)
	if code, _, _, _ := anon.raw("GET", "/v1/status-page", nil); code != http.StatusNotFound {
		t.Fatalf("status page answered %d while off", code)
	}
	opsSet(t, c, "statuspage.page.enabled", true)
	opsSet(t, c, "statuspage.page.cache_ttl", 0)
	var inc struct{ ID string }
	title := fmt.Sprintf("Parity incident %d", seq.Add(1))
	c.ok(t, "POST", "/v1/status-page/incidents", map[string]any{"title": title, "impact": "major", "body": "Builds are slow."}, &inc)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/status-page/incidents/"+inc.ID, nil, nil) })

	code, _, body, err := anon.raw("GET", "/status", nil, "Accept: text/html")
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), title) {
		t.Fatalf("public page: %d %v\n%s", code, err, body)
	}
	var page struct {
		Overall   string
		Incidents []struct{ Title string }
	}
	if err := anon.call("GET", "/v1/status-page", nil, &page); err != nil || page.Overall == "operational" || len(page.Incidents) == 0 {
		t.Fatalf("json: %+v %v", page, err)
	}
	c.ok(t, "POST", "/v1/status-page/incidents/"+inc.ID+"/updates", map[string]any{"status": "resolved", "body": "Fixed."}, nil)
}
