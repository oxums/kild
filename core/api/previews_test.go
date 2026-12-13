package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	_ "github.com/lu2000luk/kild/plugins/buildcache/none" // bc/none for fork previews
)

type previewList struct {
	Previews []struct {
		EnvironmentID, Name, State, HeadSha, ApprovedSha, Note string
		Number                                                 int
		Fork                                                   bool
		URLs                                                   []struct{ ResourceID, Name, URL string }
	}
	Settings struct {
		Enabled         bool
		BaseEnvironment string
	}
}

// webhook sends a g/fake pull_request webhook (unsigned: the fake has no secret).
func (h *harness) webhook(event string, body map[string]any) {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", h.srv.URL+"/webhooks/fake", bytes.NewReader(raw))
	req.Header.Set("x-kild-event", event)
	req.Header.Set("x-kild-delivery", domain.NewID("dlv"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		h.t.Fatalf("webhook: %d", res.StatusCode)
	}
}

func pr(number int, action, commit string, fork bool) map[string]any {
	return map[string]any{"repository": "web", "ref": "feature/login", "commit": commit, "author": "grace", "message": "Add login\n\nlong body",
		"pr": map[string]any{"number": number, "action": action, "fromFork": fork}}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// previewProject makes a project whose production follows acme/web, with a generated domain and a sealed variable, and turns previews on.
func previewProject(t *testing.T, h *harness, owner *client) created {
	p := owner.project("shop")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Web", "kind": "service", "source": map[string]string{"repo": "acme/web", "branch": "main"},
		"config": map[string]any{"domains": []any{map[string]any{"kind": "generated", "host": "web-x7k2.kild.localhost", "port": 8080}}}}}, nil)
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Cache", "kind": "service", "source": map[string]string{"image": "redis:7"}}}, nil)
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "Add web", "deploy": false}, nil)
	owner.ok("PUT", "/v1/config/project/previews.enabled?id="+p.Project.ID, map[string]any{"value": true}, nil)
	for k, v := range map[string]any{"previews.teardown.grace": 0, "previews.comment.debounce": 0} {
		owner.ok("PUT", "/v1/config/instance/"+k, map[string]any{"value": v}, nil)
	}
	return p
}

func resourcesOf(c *client, envID string) map[string]string {
	var v struct{ Resources []struct{ ID, Name string } }
	c.ok("GET", "/v1/environments/"+envID+"/view", nil, &v)
	out := map[string]string{}
	for _, r := range v.Resources {
		out[r.Name] = r.ID
	}
	return out
}

func latestState(c *client, resID string) string {
	var deps []struct{ State, Title string }
	c.ok("GET", "/v1/resources/"+resID+"/deployments", nil, &deps)
	if len(deps) == 0 {
		return ""
	}
	return deps[0].State
}

// P2 exit: a PR creates a preview with its own URL and removes it on merge.
func TestPreviewLifecycle(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := previewProject(t, h, owner)

	var list previewList
	owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
	if !list.Settings.Enabled || list.Settings.BaseEnvironment != "production" || len(list.Previews) != 0 {
		t.Fatalf("before: %+v", list)
	}

	h.webhook("pull_request", pr(7, "opened", "c0ffee0000000000000000000000000000000001", false))
	eventually(t, "the preview", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 1
	})
	pv := list.Previews[0]
	if pv.Name != "pr-7" || pv.State != "active" || pv.Fork || pv.Number != 7 || pv.HeadSha == "" {
		t.Fatalf("preview %+v", pv)
	}
	if len(pv.URLs) != 1 || pv.URLs[0].URL != "https://web-x7k2-pr-7.kild.localhost" {
		t.Fatalf("urls %+v", pv.URLs)
	}

	// Its own resources (new ids), deployed: the repo service at the PR's commit, the image service as is.
	res := resourcesOf(owner, pv.EnvironmentID)
	prod := resourcesOf(owner, p.Environment.ID)
	if len(res) != 2 || res["Web"] == "" || res["Web"] == prod["Web"] {
		t.Fatalf("preview resources %v (production %v)", res, prod)
	}
	eventually(t, "the preview's services to go live", func() bool {
		return latestState(owner, res["Web"]) == "active" && latestState(owner, res["Cache"]) == "active"
	})
	var deps []struct{ Title, CommitSha, Branch string }
	owner.ok("GET", "/v1/resources/"+res["Web"]+"/deployments", nil, &deps)
	if len(deps) != 1 || !strings.HasPrefix(deps[0].Title, "PR #7: Add login") {
		t.Fatalf("preview deployment %+v", deps)
	}
	// Production deployed nothing.
	if latestState(owner, prod["Web"]) != "" {
		t.Fatal("the PR deployed production")
	}

	// A second "opened" (redelivery or reopen) does not make a second preview.
	h.webhook("pull_request", pr(7, "synchronize", "c0ffee0000000000000000000000000000000002", false))
	eventually(t, "the new head", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 1 && strings.HasSuffix(list.Previews[0].HeadSha, "2")
	})

	// Merge: services stop, the environment goes.
	h.webhook("pull_request", pr(7, "closed", "", false))
	eventually(t, "the preview to be removed", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 0
	})
	owner.fails(404, "not_found", "GET", "/v1/environments/"+pv.EnvironmentID, nil)

	var feed []struct{ Kind, Text string }
	owner.ok("GET", "/v1/projects/"+p.Project.ID+"/activity", nil, &feed)
	kinds := map[string]bool{}
	for _, e := range feed {
		kinds[e.Kind] = true
	}
	if !kinds["preview.created"] || !kinds["preview.closed"] {
		t.Fatalf("activity %+v", feed)
	}
}

// D15: a fork PR waits for approval, needs bc/none, and every new push needs a new approval.
func TestForkPreviewApproval(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := previewProject(t, h, owner)

	h.webhook("pull_request", pr(8, "opened", "f0f0000000000000000000000000000000000001", true))
	var list previewList
	eventually(t, "the fork preview", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 1
	})
	pv := list.Previews[0]
	if !pv.Fork || pv.State != "awaiting_approval" {
		t.Fatalf("fork preview %+v", pv)
	}
	res := resourcesOf(owner, pv.EnvironmentID)
	time.Sleep(300 * time.Millisecond)
	if latestState(owner, res["Web"]) != "" || latestState(owner, res["Cache"]) != "" {
		t.Fatal("a fork preview deployed before approval")
	}
	// Maintainers hear about it through core/notify (the owner's in-app inbox).
	eventually(t, "the approval_needed notification", func() bool {
		var inbox struct {
			Items []struct {
				Event, Link string
			} `json:"items"`
		}
		owner.ok("GET", "/v1/me/notifications", nil, &inbox)
		for _, it := range inbox.Items {
			if it.Event == "preview.approval_needed" && strings.HasSuffix(it.Link, pv.EnvironmentID) {
				return true
			}
		}
		return false
	})

	// No cache-less build cache yet: refused with the fix.
	pb := owner.fails(412, "no_bc_none", "POST", "/v1/environments/"+pv.EnvironmentID+"/preview/approve", map[string]any{})
	if !strings.Contains(pb.Detail, "bc/none") {
		t.Fatalf("detail %q", pb.Detail)
	}
	ctx := store.WithActor(context.Background(), "system")
	if _, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "bc/none", Name: "No cache"}); err != nil {
		t.Fatal(err)
	}
	// A stale commit is refused.
	owner.fails(409, "stale_commit", "POST", "/v1/environments/"+pv.EnvironmentID+"/preview/approve", map[string]any{"commit": "deadbeef"})
	owner.ok("POST", "/v1/environments/"+pv.EnvironmentID+"/preview/approve", map[string]any{"commit": pv.HeadSha}, nil)
	eventually(t, "the approved fork preview to go live", func() bool { return latestState(owner, res["Web"]) == "active" })
	var doc struct {
		Document struct {
			Resources map[string]struct{ Bindings map[string]string }
		}
	}
	owner.ok("GET", "/v1/environments/"+pv.EnvironmentID+"/document", nil, &doc)
	for id, r := range doc.Document.Resources {
		if !strings.HasPrefix(r.Bindings["buildCache"], "cmp_") {
			t.Fatalf("%s builds with cache: %v", id, r.Bindings)
		}
	}

	// A new push to the fork needs a new approval.
	h.webhook("pull_request", pr(8, "synchronize", "f0f0000000000000000000000000000000000002", true))
	eventually(t, "a new approval to be needed", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return list.Previews[0].State == "awaiting_approval" && strings.HasSuffix(list.Previews[0].ApprovedSha, "1")
	})

	// Same-repository PRs have nothing to approve; removing by hand needs the name.
	owner.fails(428, "confirmation_required", "DELETE", "/v1/environments/"+pv.EnvironmentID+"/preview", nil)
	owner.ok("DELETE", "/v1/environments/"+pv.EnvironmentID+"/preview?confirm=pr-8", nil, nil)
	eventually(t, "removal", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 0
	})
	owner.fails(404, "not_preview", "POST", "/v1/environments/"+p.Environment.ID+"/preview/approve", map[string]any{})
}

func TestPreviewsOffAndBots(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := previewProject(t, h, owner)
	bot := pr(9, "opened", "b0b0000000000000000000000000000000000001", false)
	bot["author"] = "dependabot[bot]"
	h.webhook("pull_request", bot)
	owner.ok("PUT", "/v1/config/project/previews.enabled?id="+p.Project.ID, map[string]any{"value": false}, nil)
	h.webhook("pull_request", pr(10, "opened", "a0a0000000000000000000000000000000000001", false))
	time.Sleep(time.Second)
	var list previewList
	owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
	if len(list.Previews) != 0 {
		t.Fatalf("previews made for a bot or with previews off: %+v", list.Previews)
	}
}
