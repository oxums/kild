package api_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// A service's container backend (D136): the choices, staging one, the review
// row, the view, refusals, and back to the default.
func TestResourceBackend(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	ctx := store.WithActor(context.Background(), "system")
	spare, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "c/fake", Name: "spare"})
	if err != nil {
		t.Fatal(err)
	}
	off, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "c/fake", Name: "off"})
	if err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	owner.ok("POST", "/v1/components/"+off.ID+"/disable", nil, nil)
	env := owner.project("be").Environment.ID
	base := "/v1/environments/" + env
	svc, _ := owner.stageService(env, "web")
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)

	type option struct {
		ID, Name, Component, Reason string
		Usable, IsDefault           bool
		Provides                    []string
	}
	var ch struct {
		Bound   string
		Default struct{ ID, Name, From string }
		Options []option
	}
	owner.ok("GET", "/v1/resources/"+svc+"/backends", nil, &ch)
	if ch.Bound != "" || ch.Default.From != "default" || ch.Default.ID == "" || ch.Default.ID == spare.ID {
		t.Fatalf("choices %+v", ch)
	}
	by := map[string]option{}
	for _, o := range ch.Options {
		by[o.ID] = o
	}
	if o := by[spare.ID]; !o.Usable || o.Component != "c/fake" || len(o.Provides) == 0 {
		t.Fatalf("spare %+v", o)
	}
	if o := by[off.ID]; o.Usable || o.Reason == "" {
		t.Fatalf("disabled %+v", o)
	}

	// Refused: a disabled instance, an unknown id, another aspect.
	owner.fails(422, "backend_unusable", "POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"backend": off.ID}}})
	owner.fails(422, "backend_unknown", "POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"backend": "c/container"}}})
	owner.fails(422, "binding_unsupported", "POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"builder": spare.ID}}})
	owner.fails(422, "binding_unknown", "POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"nope": spare.ID}}})

	// Staged: one review row, and the view carries it.
	var cs changeset
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"backend": spare.ID}}}, &cs)
	if len(cs.Changes) != 1 || cs.Changes[0].Path != "bindings.backend" || cs.Changes[0].Summary != "Run on container backend "+spare.ID {
		t.Fatalf("changes %+v", cs.Changes)
	}
	var view struct {
		Resources []struct {
			ID       string
			Bindings map[string]string
		}
	}
	owner.ok("GET", base+"/view", nil, &view)
	found := false
	for _, r := range view.Resources {
		if r.ID == svc {
			found = r.Bindings["backend"] == spare.ID
		}
	}
	if !found {
		t.Fatalf("view %+v", view.Resources)
	}
	owner.ok("GET", "/v1/resources/"+svc+"/backends", nil, &ch)
	if ch.Bound != spare.ID {
		t.Fatalf("bound %q", ch.Bound)
	}

	// null returns to the default: nothing left to review.
	cs = changeset{}
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"bindings": map[string]any{"backend": nil}}}, &cs)
	for _, c := range cs.Changes {
		if c.Path == "bindings.backend" {
			t.Fatalf("still staged %+v", cs.Changes)
		}
	}
}
