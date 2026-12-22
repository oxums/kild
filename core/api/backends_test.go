package api_test

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	vfake "github.com/lu2000luk/kild/plugins/volume/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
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

// TestVolumeKindMismatch: a microVM mounts disk images and a container
// directories (D357). Binding one brings the volume driver that fits, going back
// takes it away, and without one the change is refused with what to do.
func TestVolumeKindMismatch(t *testing.T) {
	h := newHarness(t)
	as := func(id string, f sdk.Factory, provides ...string) {
		h.host.Register(component.Definition{ID: id, Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
			p, err := f(env)
			if err == nil {
				p.Info.ID, p.Info.Provides = id, provides
			}
			return p, err
		}})
	}
	as("c/disks", cfake.New, "netns", "volume.block")
	as("v/disks", vfake.New, "volume.block")
	h.fakes()
	ctx := store.WithActor(context.Background(), "system")
	add := func(id string) string {
		t.Helper()
		sn, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: id, Name: id})
		if err != nil {
			t.Fatal(err)
		}
		return sn.ID
	}
	vms := add("c/disks")
	owner := h.setupOwner()
	env := owner.project("vols").Environment.ID
	base := "/v1/environments/" + env
	svc, _ := owner.stageService(env, "db")
	other, _ := owner.stageService(env, "web")
	var cs changeset
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "data", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}}}, &cs)
	vol := ""
	for _, c := range cs.Changes {
		if c.Op == "create" && c.ResourceID != svc && c.ResourceID != other {
			vol = c.ResourceID
		}
	}
	patch := func(id string, p map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": id, "patch": p}
	}
	bind := func(backend any) map[string]any {
		return map[string]any{"bindings": map[string]any{"backend": backend}}
	}
	mount := map[string]any{"volumes": []map[string]any{{"volume": vol, "mountPath": "/data"}}}
	bindings := func(id string) map[string]string {
		t.Helper()
		var view struct {
			Resources []struct {
				ID       string
				Bindings map[string]string
			}
		}
		owner.ok("GET", base+"/view", nil, &view)
		for _, r := range view.Resources {
			if r.ID == id {
				return r.Bindings
			}
		}
		t.Fatalf("%s is not in the view", id)
		return nil
	}
	owner.ok("POST", base+"/changeset/changes", patch(svc, mount), nil)

	// No driver makes disk images: refused, both ways round, and the picker says it first.
	owner.fails(422, "", "POST", base+"/changeset/changes", patch(svc, bind(vms)))
	owner.ok("POST", base+"/changeset/changes", patch(other, bind(vms)), nil) // no volumes: nothing to pair
	if b := bindings(other); b["backend"] != vms || b["volumeDriver"] != "" {
		t.Fatalf("%v", b)
	}
	owner.fails(422, "volume_kind", "POST", base+"/changeset/changes", patch(other, map[string]any{"volumes": []map[string]any{{"volume": vol, "mountPath": "/x"}}}))

	disks := add("v/disks")
	owner.ok("POST", base+"/changeset/changes", patch(svc, bind(vms)), nil)
	if b := bindings(svc); b["backend"] != vms || b["volumeDriver"] != disks {
		t.Fatalf("the driver did not follow the microVM: %v", b)
	}
	owner.ok("POST", base+"/changeset/changes", patch(svc, bind(nil)), nil)
	if b := bindings(svc); b["backend"] != "" || b["volumeDriver"] != "" {
		t.Fatalf("back on containers with a driver of disk images: %v", b)
	}
	owner.fails(422, "binding_unsupported", "POST", base+"/changeset/changes", patch(svc, map[string]any{"bindings": map[string]any{"volumeDriver": disks}})) // it is not set by hand
}
