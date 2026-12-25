package api_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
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

// as registers a fake component under another id, with what it provides.
func (h *harness) as(id string, f sdk.Factory, provides ...string) {
	h.host.Register(component.Definition{ID: id, Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := f(env)
		if err == nil {
			p.Info.ID, p.Info.Provides = id, provides
		}
		return p, err
	}})
}

// TestVolumeKindMismatch: a microVM mounts disk images and a container
// directories (D357). Binding one brings the volume driver that fits, going back
// takes it away, and without one the change is refused with what to do.
func TestVolumeKindMismatch(t *testing.T) {
	h := newHarness(t)
	h.as("c/disks", cfake.New, "netns", "volume.block")
	h.as("v/disks", vfake.New, "volume.block")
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

	// By hand: only a driver its backend can mount from, and null goes back to the one that fits.
	drive := func(p map[string]any) map[string]any { return map[string]any{"bindings": p} }
	owner.fails(422, "driver_unusable", "POST", base+"/changeset/changes", patch(svc, drive(map[string]any{"volumeDriver": disks})))
	owner.fails(422, "driver_unusable", "POST", base+"/changeset/changes", patch(svc, drive(map[string]any{"volumeDriver": "nope"})))
	more := add("v/disks")
	owner.ok("POST", base+"/changeset/changes", patch(svc, drive(map[string]any{"backend": vms, "volumeDriver": more})), nil)
	if b := bindings(svc); b["backend"] != vms || b["volumeDriver"] != more {
		t.Fatalf("both at once: %v", b)
	}
	var ch struct {
		BoundDriver string
		Options     []struct {
			ID, Driver string
			Drivers    []struct {
				ID, Reason string
				Usable     bool
			}
		}
	}
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.ok("POST", "/v1/components/"+more+"/disable", nil, nil)
	owner.ok("GET", "/v1/resources/"+svc+"/backends", nil, &ch)
	for _, o := range ch.Options {
		if o.ID != vms {
			continue
		}
		if ch.BoundDriver != more || o.Driver != disks || len(o.Drivers) != 2 {
			t.Fatalf("choices of drivers: %+v", ch)
		}
		for _, d := range o.Drivers {
			if d.Usable != (d.ID == disks) || (d.ID == more) != strings.Contains(d.Reason, "turned off") {
				t.Fatalf("driver %+v", d)
			}
		}
	}
	owner.ok("POST", base+"/changeset/changes", patch(svc, drive(map[string]any{"volumeDriver": nil})), nil)
	if b := bindings(svc); b["backend"] != vms || b["volumeDriver"] != disks {
		t.Fatalf("back to the driver that fits: %v", b)
	}
	owner.fails(422, "driver_unusable", "POST", base+"/changeset/changes", patch(svc, drive(map[string]any{"volumeDriver": more})))
	owner.ok("POST", base+"/changeset/changes", patch(svc, bind(nil)), nil)

	// Everybody's driver makes disk images now: naming the backend of directories brings a driver of those.
	defaults := map[string]string{}
	for _, kind := range []string{"c", "v"} {
		list, err := h.st.ListComponentInstances(ctx, kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, ci := range list {
			if ci.IsDefault {
				defaults[kind] = ci.ID
			}
		}
	}
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.instance.v", disks, ""); err != nil {
		t.Fatal(err)
	}
	owner.ok("POST", base+"/changeset/changes", patch(svc, bind(defaults["c"])), nil)
	if b := bindings(svc); b["backend"] != defaults["c"] || b["volumeDriver"] != defaults["v"] {
		t.Fatalf("on containers with a driver of disk images: %v, want %v", b, defaults)
	}
	owner.ok("POST", base+"/changeset/changes", patch(svc, mount), nil)
	if b := bindings(svc); b["volumeDriver"] != defaults["v"] {
		t.Fatalf("attaching a volume took its driver away: %v", b)
	}
}

// silentAgent does not answer.
type silentAgent struct{ fakeAgent }

func (*silentAgent) Components(context.Context) ([]*agentv1.ComponentInstance, error) {
	return nil, errors.New("connection refused")
}

// TestDriverWhileAgentSilent: naming a backend binds no other volume driver
// because the agent, which has the right one, does not answer.
func TestDriverWhileAgentSilent(t *testing.T) {
	h := newHarness(t, func(o *api.Options) { o.Agent = &silentAgent{} })
	h.as("c/container", cfake.New, "netns", "volume.dir")
	h.as("v/dir", vfake.New, "volume.dir")
	h.fakes()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.instance.v", "agent:zfs", ""); err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	env := owner.project("silent").Environment.ID
	base := "/v1/environments/" + env
	svc, _ := owner.stageService(env, "db")
	var cs changeset
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "data", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}}}, &cs)
	vol := ""
	for _, c := range cs.Changes {
		if c.Op == "create" && c.ResourceID != svc {
			vol = c.ResourceID
		}
	}
	patch := func(p map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": svc, "patch": p}
	}
	owner.ok("POST", base+"/changeset/changes", patch(map[string]any{"volumes": []map[string]any{{"volume": vol, "mountPath": "/data"}}}), nil)
	owner.fails(503, "agent_unavailable", "POST", base+"/changeset/changes", patch(map[string]any{"bindings": map[string]any{"backend": "agent:container"}}))
}

// TestDeleteBackendInUse: a container backend the server runs is not deleted
// while something runs on it, nor turned off, when nobody can tell. Another
// one, and one that does not answer, are.
func TestDeleteBackendInUse(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	var down atomic.Bool
	h.as("c/broken", func(env *sdk.Env) (*sdk.Plugin, error) {
		if down.Load() {
			return nil, errors.New("no daemon")
		}
		return cfake.New(env)
	}, "netns")
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "agent.component.delete_wait", 5000, ""); err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	add := func(comp, name string) string {
		t.Helper()
		sn, err := h.host.Create(store.WithActor(t.Context(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: comp, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return sn.ID
	}
	used, idle, broken := add("c/fake", "used"), add("c/fake", "idle"), add("c/broken", "broken")
	conn, err := h.host.Conn(used)
	if err != nil {
		t.Fatal(err)
	}
	c := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, err := c.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{WorkloadId: "w1", Image: &containerv1.Image{Ref: "nginx"}}}))
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	del := func(id, name string) string { return "/v1/components/" + id + "?confirm=" + name }
	if p := owner.fails(409, "component_in_use", "DELETE", del(used, "used"), nil); !strings.Contains(p.Detail, "one service") || !strings.Contains(p.Detail, "choose another Container backend") {
		t.Fatalf("%+v", p)
	}
	owner.ok("DELETE", del(idle, "idle"), nil, nil)
	owner.ok("POST", "/v1/components/"+used+"/disable", nil, nil)
	if p := owner.fails(409, "component_in_use", "DELETE", del(used, "used"), nil); !strings.Contains(p.Detail, "turned off") {
		t.Fatalf("%+v", p)
	}
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "agent.component.delete_wait", 50, ""); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	if err := h.host.Kill(t.Context(), broken); err != nil { // it does not come back
		t.Fatal(err)
	}
	owner.ok("DELETE", del(broken, "broken"), nil, nil)
}

// A new default container backend says which running services it moves, in the
// settings and in the component's own menu, and says nothing when it moves none.
func TestNewDefaultSaysWhatMoves(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	ctx := store.WithActor(context.Background(), "system")
	add := func(id, name string) string {
		s, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: id, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	spare, bus := add("c/fake", "spare"), add("bc/fake", "bus")
	owner := h.setupOwner()
	env := owner.project("moves").Environment.ID
	base := "/v1/environments/" + env
	web, _ := owner.stageService(env, "web")
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(env, web, func(s statusOut) bool { return s.State == "active" })

	const setting = "/v1/config/instance/deploy.instance.c"
	var out struct{ Warning string }
	owner.ok("PUT", setting, map[string]any{"value": spare}, &out)
	if !strings.Contains(out.Warning, "web") || !strings.Contains(out.Warning, spare) {
		t.Fatalf("the setting does not say what moves: %q", out.Warning)
	}
	out.Warning = ""
	owner.ok("DELETE", setting, nil, &out)
	if out.Warning != "" {
		t.Fatalf("back to what runs still warns: %q", out.Warning)
	}
	var ch struct{ Default struct{ ID string } }
	owner.ok("GET", "/v1/resources/"+web+"/backends", nil, &ch)
	var other, menu struct{ Instance struct{ Warning string } }
	owner.ok("POST", "/v1/components/"+bus+"/default", nil, &other)
	if other.Instance.Warning != "" {
		t.Fatalf("another kind warns: %q", other.Instance.Warning)
	}
	owner.ok("POST", "/v1/components/"+spare+"/default", nil, &menu)
	if !strings.Contains(menu.Instance.Warning, "web") {
		t.Fatalf("the menu does not say what moves: %q", menu.Instance.Warning)
	}

	// A service that names its backend stays: nothing to say.
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"bindings": map[string]any{"backend": ch.Default.ID}}}, nil)
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.ok("PUT", setting, map[string]any{"value": spare}, &out)
	if out.Warning != "" {
		t.Fatalf("a service that names its backend does not move: %q", out.Warning)
	}
}
