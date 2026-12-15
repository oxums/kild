package api_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

type impactDraft struct {
	Impact  string
	Changes []struct{ Path, Impact string }
}

type impactView struct {
	Environment  struct{ HeadRevision int64 }
	InstantApply bool
	Changeset    *impactDraft
	Resources    []struct {
		ID   string
		Icon struct{ Value string }
	}
}

// D74: changes that need nothing apply when staged, restart-level ones run the serving image again, approval holds instant ones.
func TestChangeImpact(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("impact")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "web")
	var applied struct {
		Deployments []struct{ ID, ImageDigest string }
	}
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, &applied)
	first := applied.Deployments[0].ID
	owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return s.State == "active" && s.DeploymentID == first })
	var v impactView
	owner.ok("GET", env+"/view", nil, &v)
	if !v.InstantApply {
		t.Fatal("instantApply is off by default")
	}
	head := v.Environment.HeadRevision

	// An icon (none) staged with a CPU limit (restart): the icon is applied at once, the limit stays staged.
	var cs impactDraft
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{
		"icon": map[string]any{"kind": "lucide", "value": "rocket"}, "config": map[string]any{"cpuLimit": 1}}}, &cs)
	if cs.Impact != "restart" || len(cs.Changes) != 1 || cs.Changes[0].Path != "config.cpuLimit" || cs.Changes[0].Impact != "restart" {
		t.Fatalf("draft %+v", cs)
	}
	owner.ok("GET", env+"/view", nil, &v)
	if v.Environment.HeadRevision != head+1 || v.Resources[0].Icon.Value != "rocket" {
		t.Fatalf("icon not applied at once: head %d → %d, %+v", head, v.Environment.HeadRevision, v.Resources)
	}

	// Applying the restart: a new deployment of the running image, never built or pulled anew.
	var before struct{ Deployment struct{ ImageDigest string } }
	owner.ok("GET", "/v1/deployments/"+first, nil, &before)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, &applied)
	if len(applied.Deployments) != 1 || applied.Deployments[0].ImageDigest != before.Deployment.ImageDigest {
		t.Fatalf("restart deployments %+v, want the image %q", applied.Deployments, before.Deployment.ImageDigest)
	}
	second := applied.Deployments[0].ID
	owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return s.State == "active" && s.DeploymentID == second })
	var detail struct{ Transitions []struct{ To string } }
	owner.ok("GET", "/v1/deployments/"+second, nil, &detail)
	if slices.ContainsFunc(detail.Transitions, func(tr struct{ To string }) bool { return tr.To == "building" }) {
		t.Fatalf("a restart built: %+v", detail.Transitions)
	}

	// Instant apply off: a none change waits in the draft, and applying it deploys nothing.
	owner.ok("PUT", "/v1/config/project/envs.changes.instant_apply?id="+p.Project.ID, map[string]any{"value": false}, nil)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"config": map[string]any{"autoDeploy": false}}}, &cs)
	if cs.Impact != "none" {
		t.Fatalf("draft %+v", cs)
	}
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, &applied)
	if len(applied.Deployments) != 0 {
		t.Fatalf("a none change deployed %+v", applied.Deployments)
	}
	owner.ok("PUT", "/v1/config/project/envs.changes.instant_apply?id="+p.Project.ID, map[string]any{"value": true}, nil)

	// Approval required: an editor's instant change waits for it; a member who manages the environment applies at once.
	dev := h.user(owner, "dev@example.com", "user")
	var devUser struct{ User struct{ ID string } }
	dev.ok("GET", "/v1/session", nil, &devUser)
	if err := h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID,
		UserID: devUser.User.ID, Role: string(domain.ProjectEditor)}); err != nil {
		t.Fatal(err)
	}
	owner.ok("PATCH", env, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"editor"}, "requireApproval": true}}, nil)
	dev.ok("GET", env+"/view", nil, &v)
	if v.InstantApply {
		t.Fatal("instantApply for an editor of an environment that needs approval")
	}
	dev.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"icon": map[string]any{"kind": "lucide", "value": "box"}}}, &cs)
	if len(cs.Changes) != 1 || cs.Changes[0].Impact != "none" {
		t.Fatalf("editor's instant change was not held: %+v", cs)
	}
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{"icon": map[string]any{"kind": "lucide", "value": "globe"}}}, nil)
	owner.ok("GET", env+"/view", nil, &v)
	if v.Resources[0].Icon.Value != "globe" || v.Changeset != nil {
		t.Fatalf("owner's icon: %+v, draft %+v", v.Resources, v.Changeset)
	}
}

// An instant apply moves the draft onto its revision: staging a delete of the
// same resource afterwards applies cleanly instead of clashing with our own change.
func TestInstantApplyThenDelete(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("instant-delete")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)

	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": map[string]any{
		"icon": map[string]any{"kind": "lucide", "value": "rocket"}, "config": map[string]any{"cpuLimit": 1}}}, nil)
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": resID}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	var v impactView
	owner.ok("GET", env+"/view", nil, &v)
	if len(v.Resources) != 0 {
		t.Fatalf("delete not applied: %+v", v.Resources)
	}
}
