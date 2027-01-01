package api_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

type dupResult struct {
	Environment struct{ ID, Name string }
	Changeset   *changeset
	Revision    int64
	Deployments []struct{ ID, ResourceID string }
	Notes       []struct{ Kind, Key, Resource, Detail string }
}

func TestDuplicateAndSync(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	prod := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Web", "kind": "service", "source": map[string]string{"image": "nginx:1"},
		"config": map[string]any{"domains": []any{
			map[string]any{"kind": "generated", "host": "web-x7k2.kild.localhost", "port": 8080},
			map[string]any{"kind": "custom", "host": "shop.example.com", "port": 8080}}}}}, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/changes", map[string]any{"op": "update", "resourceId": resourcesOrDraft(owner, prod)["Web"],
		"patch": map[string]any{"variables": map[string]any{"GREETING": "hi"}, "sealedVariables": map[string]any{"STRIPE_KEY": "sk_live_1"}}}, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/apply", map[string]any{"message": "web", "deploy": false}, nil)

	// Taken name.
	owner.fails(409, "name_taken", "POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "Production"})

	// Staged (default): the copy arrives as the caller's draft in the new environment.
	var dup dupResult
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "staging"}, &dup)
	if dup.Environment.Name != "staging" || dup.Changeset == nil || len(dup.Changeset.Changes) == 0 || dup.Revision != 0 {
		t.Fatalf("duplicate: %+v", dup)
	}
	kinds := map[string]string{}
	for _, n := range dup.Notes {
		kinds[n.Kind] = n.Key
	}
	if kinds["sealed_variable"] != "STRIPE_KEY" || kinds["custom_domain"] != "shop.example.com" || kinds["domain_renamed"] != "web-x7k2-staging.kild.localhost" {
		t.Fatalf("notes %+v", dup.Notes)
	}
	staging := dup.Environment.ID
	owner.ok("POST", "/v1/environments/"+staging+"/changeset/apply", map[string]any{"deploy": false}, nil)
	sres, pres := resourcesOrDraft(owner, staging), resourcesOrDraft(owner, prod)
	if sres["Web"] == "" || sres["Web"] == pres["Web"] {
		t.Fatalf("staging resources %v vs production %v", sres, pres)
	}

	// Deploy mode: applied and deployed at once.
	var dep dupResult
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "qa", "mode": "deploy"}, &dep)
	if dep.Revision != 2 || len(dep.Deployments) != 1 || dep.Changeset != nil {
		t.Fatalf("deploy mode: %+v", dep)
	}

	// Production changes; staging sees the difference and stages it.
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/changes", map[string]any{"op": "update", "resourceId": pres["Web"],
		"patch": map[string]any{"variables": map[string]any{"GREETING": "hello"}}}, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var cmp struct {
		Diff struct {
			Resources []struct {
				ID, Name, Change string
				Fields           []struct{ Path string }
			}
		}
		Removes []string
	}
	owner.ok("GET", "/v1/environments/"+staging+"/sync?from="+prod, nil, &cmp)
	if len(cmp.Diff.Resources) != 1 || cmp.Diff.Resources[0].ID != sres["Web"] || cmp.Diff.Resources[0].Change != "changed" || len(cmp.Removes) != 0 {
		t.Fatalf("compare: %+v", cmp)
	}
	for _, f := range cmp.Diff.Resources[0].Fields {
		if strings.Contains(f.Path, "domains") || strings.Contains(f.Path, "STRIPE_KEY") {
			t.Fatalf("sync touches staging's own values: %s", f.Path)
		}
	}
	var cs changeset
	owner.ok("POST", "/v1/environments/"+staging+"/sync", map[string]any{"from": prod}, &cs)
	if len(cs.Changes) == 0 {
		t.Fatalf("sync staged nothing: %+v", cs)
	}
	owner.ok("POST", "/v1/environments/"+staging+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.ok("GET", "/v1/environments/"+staging+"/sync?from="+prod, nil, &cmp)
	if len(cmp.Diff.Resources) != 0 {
		t.Fatalf("still different after sync: %+v", cmp.Diff)
	}

	// A resource only staging has would be removed: typed confirmation.
	owner.ok("POST", "/v1/environments/"+staging+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Scratch", "kind": "service", "source": map[string]string{"image": "busybox"}}}, nil)
	owner.ok("POST", "/v1/environments/"+staging+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.fails(428, "confirmation_required", "POST", "/v1/environments/"+staging+"/sync", map[string]any{"from": prod})
	owner.ok("POST", "/v1/environments/"+staging+"/sync", map[string]any{"from": prod, "confirm": "staging"}, &cs)

	// Guards.
	owner.fails(422, "same_environment", "GET", "/v1/environments/"+prod+"/sync?from="+prod, nil)
	other := owner.project("other")
	owner.fails(422, "other_project", "GET", "/v1/environments/"+prod+"/sync?from="+other.Environment.ID, nil)
}

// resourcesOrDraft maps names to ids as the caller sees the environment (draft included).
func resourcesOrDraft(c *client, envID string) map[string]string { return resourcesOf(c, envID) }

// A copy ignores what its original ignores, and from then on each goes its own way.
func TestCopyIgnoresTheSameCache(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	prod := owner.project("shop").Environment.ID
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Web", "kind": "service", "source": map[string]string{"repo": "github.com/acme/web"}}}, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/apply", map[string]any{"deploy": false}, nil)
	web := resourcesOrDraft(owner, prod)["Web"]
	ignore := func() (key string) {
		t.Helper()
		if err := h.st.Tx(t.Context(), func(tx store.Tx) (err error) {
			key, err = new(deploy.Engine).IgnoreCache(t.Context(), tx, prod, web, "", true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return key
	}
	key := ignore()
	var dup dupResult
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "staging", "mode": "apply"}, &dup)
	copied := resourcesOrDraft(owner, dup.Environment.ID)["Web"]
	check := func(what, want string) {
		t.Helper()
		if m, err := deploy.OwnCaches(t.Context(), h.st, dup.Environment.ID); err != nil || copied == web || m[copied].Key != want {
			t.Errorf("%s: %+v %v, want %q for %s", what, m, err, want, copied)
		}
	}
	check("copied", key)
	ignore()
	check("the original was cleared again", key)
}

func TestProtectedEnvironmentApproval(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("bank")
	env := p.Environment.ID
	dev := h.user(owner, "dev@example.com", "user")
	var devUser struct{ User struct{ ID string } }
	dev.ok("GET", "/v1/session", nil, &devUser)
	if err := h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID,
		UserID: devUser.User.ID, Role: string(domain.ProjectEditor)}); err != nil {
		t.Fatal(err)
	}
	owner.ok("PATCH", "/v1/environments/"+env, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"editor"}, "requireApproval": true}}, nil)

	// The editor may stage but not apply.
	dev.stageService(env, "Ledger")
	pb := dev.fails(409, "approval_required", "POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false})
	if !strings.Contains(pb.Detail, "change-requests") {
		t.Fatalf("detail %q", pb.Detail)
	}
	dev.fails(409, "approval_required", "PUT", "/v1/environments/"+env+"/document", map[string]any{"document": map[string]any{"schemaVersion": 1, "resources": map[string]any{}}}, `If-Match: "r1"`)

	type cr struct {
		ID, State, Message string
		Changes            int
		CanDecide          bool
		Author             *struct{ ID string }
		Diff               *struct{ Resources []struct{ Name string } }
	}
	var req cr
	dev.ok("POST", "/v1/environments/"+env+"/change-requests", map[string]any{"message": "Add the ledger"}, &req)
	if req.State != "open" || req.Changes != 1 || req.CanDecide {
		t.Fatalf("request %+v", req)
	}
	dev.fails(403, "forbidden", "POST", "/v1/change-requests/"+req.ID+"/approve", map[string]any{})

	var list []cr
	owner.ok("GET", "/v1/environments/"+env+"/change-requests?state=open", nil, &list)
	if len(list) != 1 || !list[0].CanDecide || list[0].Author == nil {
		t.Fatalf("owner's list %+v", list)
	}
	var one cr
	owner.ok("GET", "/v1/change-requests/"+req.ID, nil, &one)
	if one.Diff == nil || len(one.Diff.Resources) != 1 || one.Diff.Resources[0].Name != "Ledger" {
		t.Fatalf("detail %+v", one)
	}
	var approved struct {
		Request  cr
		Revision int64
	}
	owner.ok("POST", "/v1/change-requests/"+req.ID+"/approve", map[string]any{}, &approved)
	if approved.Request.State != "approved" || approved.Revision != 2 {
		t.Fatalf("approved %+v", approved)
	}
	if resourcesOf(owner, env)["Ledger"] == "" {
		t.Fatal("approved change not applied")
	}
	owner.fails(409, "already_decided", "POST", "/v1/change-requests/"+req.ID+"/reject", map[string]any{})

	// Reject keeps the draft; the author can withdraw.
	dev.stageService(env, "Audit")
	dev.ok("POST", "/v1/environments/"+env+"/change-requests", map[string]any{}, &req)
	owner.ok("POST", "/v1/change-requests/"+req.ID+"/reject", map[string]any{"reason": "Not this week"}, &one)
	if one.State != "rejected" {
		t.Fatalf("rejected %+v", one)
	}
	dev.ok("POST", "/v1/environments/"+env+"/change-requests", map[string]any{"message": "again"}, &req)
	dev.ok("DELETE", "/v1/change-requests/"+req.ID, nil, nil)
	dev.ok("GET", "/v1/change-requests/"+req.ID, nil, &one)
	if one.State != "withdrawn" {
		t.Fatalf("withdrawn %+v", one)
	}

	// Owners apply directly, but cannot approve their own request.
	owner.stageService(env, "Owner's")
	var own cr
	owner.ok("POST", "/v1/environments/"+env+"/change-requests", map[string]any{}, &own)
	owner.fails(403, "own_request", "POST", "/v1/change-requests/"+own.ID+"/approve", map[string]any{})
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	// Without Require approval, asking is refused with the way forward.
	owner.ok("PATCH", "/v1/environments/"+env, map[string]any{"protection": map[string]any{"roles": []string{"editor"}}}, nil)
	dev.fails(409, "approval_not_required", "POST", "/v1/environments/"+env+"/change-requests", map[string]any{})
	dev.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
}
