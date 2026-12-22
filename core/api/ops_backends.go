package api

// Container backend per resource (D136): a service, database or cron job may
// bind the container backend instance it runs on (bindings.backend), or
// inherit the default. GET /v1/resources/{id}/backends lists the choices with
// whether each can run it; staging a binding is checked by the same rules
// (checkBindings), so the API refuses what the picker shows disabled.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
)

// AspectBackend is the binding aspect of the container backend (component kind "c").
const AspectBackend = "backend"

// aspectDriver is the volume driver's. People do not set it here: it follows
// the backend, because a microVM mounts disk images and a container directories
// (pairDriver, D357).
const aspectDriver = "volumeDriver"

// diskVolumes is what a backend that mounts disk images, and a driver that makes them, provide.
const diskVolumes = "volume.block"

// BackendChoices is what a resource can run on.
type BackendChoices struct {
	Bound   string          `json:"bound,omitempty" doc:"The resource's own binding (your draft); empty: it inherits the default."`
	Default BackendDefault  `json:"default" doc:"What it runs on when it binds none."`
	Serving string          `json:"serving,omitempty" doc:"The instance its serving deployment runs on; empty when nothing runs."`
	Options []BackendOption `json:"options" doc:"Every container backend instance: the server's, then the kild agent's."`
}

// BackendDefault is the backend a resource inherits, and where that comes from.
type BackendDefault struct {
	ID   string `json:"id,omitempty" doc:"Empty: no container backend is set up."`
	Name string `json:"name,omitempty"`
	From string `json:"from,omitempty" enum:"environment,setting,default,only" doc:"The environment's binding, deploy.instance.c, the instance marked default, or the only enabled one."`
}

// BackendOption is one container backend instance and whether it can run the resource.
type BackendOption struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Component   string   `json:"component" doc:"e.g. c/container, c/gvisor, c/docker."`
	Title       string   `json:"title,omitempty" doc:"The component's display name, e.g. gVisor sandboxes."`
	Description string   `json:"description,omitempty" doc:"The component's own description."`
	Icon        string   `json:"icon,omitempty" doc:"Lucide icon name the component declares."`
	Provides    []string `json:"provides" doc:"Capabilities the component declares (netns, volume.dir, volume.named, checkpoint, sandbox…)."`
	State       string   `json:"state,omitempty" doc:"Lifecycle state (running, crashed, stopped…)."`
	Enabled     bool     `json:"enabled"`
	IsDefault   bool     `json:"isDefault"`
	Agent       bool     `json:"agent,omitempty" doc:"Run by the kild agent as root on this host."`
	Usable      bool     `json:"usable" doc:"It can run this resource; staging it is refused otherwise."`
	Reason      string   `json:"reason,omitempty" doc:"Why it can't run this resource, and how to fix that."`
	Warnings    []string `json:"warnings" doc:"It can run it, but switching to it has consequences worth knowing first."`
}

// backendInstance is a container backend instance with its component's info.
type backendInstance struct {
	ci    *domain.ComponentInstance
	agent bool
	state string
	why   string                   // what it says of its state
	info  *component.ComponentInfo // nil: the component could not describe itself
	disks []string                 // for a backend that mounts disk images: the enabled volume drivers that make them
}

func (b backendInstance) provides(c string) bool {
	return b.info != nil && slices.Contains(b.info.Provides, c)
}

// wantsDisks: it mounts volumes as disk images only.
func (b backendInstance) wantsDisks() bool {
	return b.provides(diskVolumes) && !b.provides("volume.dir")
}

// containerBackends lists the container backend instances, with the volume
// drivers a backend that mounts disk images can use.
func (s *Server) containerBackends(ctx context.Context) ([]backendInstance, error) {
	list, err := s.instancesOf(ctx, deploy.KindContainer)
	if err != nil || !slices.ContainsFunc(list, backendInstance.wantsDisks) {
		return list, err
	}
	disks, err := s.diskDrivers(ctx)
	for i := range list {
		if list[i].wantsDisks() {
			list[i].disks = disks
		}
	}
	return list, err
}

// diskDrivers are the enabled volume drivers that make disk images (v/image).
func (s *Server) diskDrivers(ctx context.Context) ([]string, error) {
	list, err := s.instancesOf(ctx, deploy.KindVolume)
	var out []string
	for _, v := range list {
		if v.ci.Enabled && v.provides(diskVolumes) {
			out = append(out, v.ci.ID)
		}
	}
	return out, err
}

// instancesOf lists the instances of a kind: the server's (one query), then
// the agent's (one call to the agent). Component info is cached by the host
// after the first ask.
func (s *Server) instancesOf(ctx context.Context, kind string) ([]backendInstance, error) {
	recs, err := s.st.ListComponentInstances(ctx, kind)
	if err != nil {
		return nil, err
	}
	var out []backendInstance
	describe := func(id string) *component.ComponentInfo {
		if s.host == nil {
			return nil
		}
		info, err := s.host.Describe(ctx, id)
		if err != nil {
			return nil
		}
		return info
	}
	for _, ci := range recs {
		b := backendInstance{ci: ci, info: describe(ci.Component)}
		if s.host != nil {
			if sn, err := s.host.Get(ci.ID); err == nil {
				b.state, b.why = string(sn.State), sn.Reason
			}
		}
		out = append(out, b)
	}
	for _, v := range s.agentViews(ctx, recs) {
		if v.Kind != kind {
			continue
		}
		ci := &domain.ComponentInstance{ID: v.ID, Kind: v.Kind, Component: v.Component, Name: v.Name, IsDefault: v.IsDefault, Enabled: v.Enabled}
		out = append(out, backendInstance{ci: ci, agent: true, state: string(v.State), why: v.StateMessage, info: describe(v.Component)})
	}
	return out, nil
}

// runsOnBackend: the resource kinds a container backend runs. Functions pick
// a runner instead (aspect "runner"); buckets, volumes and sandboxes have none.
func runsOnBackend(k domain.ResourceKind) bool {
	return k == domain.KindService || k == domain.KindDatabase || k == domain.KindCron
}

// backendFit says why b can't run r ("" when it can) and what switching to
// it from the instance its data lives on now (from; nil: nothing deployed)
// means. network is the environment's network instance ("" for none).
func backendFit(b backendInstance, r *domain.Resource, network string, allowed bool, from *backendInstance) (string, []string) {
	name := fmt.Sprintf("%s (%s)", b.ci.Name, b.ci.Component)
	switch {
	case b.ci.Kind != deploy.KindContainer:
		return fmt.Sprintf("%s is a %q component, not a container backend. Pick an instance of kind \"c\" (GET /v1/resources/{id}/backends lists them).", name, b.ci.Kind), nil
	case !b.ci.Enabled:
		return fmt.Sprintf("%s is turned off, so nothing can start on it. Turn it on in Settings → Components → %s, or pick another backend.", name, b.ci.Name), nil
	case !allowed:
		return fmt.Sprintf("An admin restricted %s to other workspaces, projects or people. Ask an admin to grant this project access in Settings → Components → %s → Access, or pick another backend.", name, b.ci.Name), nil
	case b.info == nil:
		return fmt.Sprintf("%s did not describe itself, so it isn't known whether it can run this. Check it in Settings → Components → %s (it may be crashed or missing from this build).", name, b.ci.Name), nil
	case b.wantsDisks() && b.why != "" && (component.State(b.state) == component.StateBackoff || component.State(b.state) == component.StateDegraded):
		return fmt.Sprintf("%s cannot start VMs on this machine: %s", name, b.why), nil // no KVM, mostly: a deployment would only fail
	case network != "" && !b.provides("netns"):
		return fmt.Sprintf("%s runs workloads on its own networks and can't join this environment's private network (%s), so its deploys would fail. Pick a backend that joins network namespaces, such as c/container or c/gvisor.", name, network), nil
	case len(r.Volumes) > 0 && b.wantsDisks():
		if len(b.disks) == 0 {
			return noDiskDriver(name, r.Name), nil
		}
	case len(r.Volumes) > 0 && !b.provides("volume.dir") && !b.provides("volume.named"):
		return fmt.Sprintf("%s can't mount volumes, and %s has %d attached. Detach them, or pick a backend with volume support (c/container, c/gvisor, c/docker).", name, r.Name, len(r.Volumes)), nil
	}
	warnings := []string{}
	if len(r.Volumes) > 0 && from != nil && from.ci.ID != b.ci.ID && volumeStore(*from) != volumeStore(b) {
		warnings = append(warnings, fmt.Sprintf("Its volumes' data stays where %s keeps it: %s stores volumes as %s, so %s starts on empty volumes there. Back the volumes up first (Backups), then restore them after the switch.",
			from.ci.Component, b.ci.Component, volumeStore(b), r.Name))
	}
	switch component.State(b.state) {
	case component.StateStopped, component.StateBackoff, component.StateDegraded:
		warnings = append(warnings, fmt.Sprintf("%s is %s right now: deploys on it fail until it runs again. Check it in Settings → Components → %s.", b.ci.Name, b.state, b.ci.Name))
	}
	return "", warnings
}

// noDiskDriver says why a microVM can't have r's volumes, and how to fix it.
func noDiskDriver(backend, r string) string {
	return fmt.Sprintf("%s mounts volumes as disk images, and no volume driver here makes those: %s has volumes, and v/dir keeps them as directories. "+
		"Add v/image in Settings → Components (Add → Disk image volumes), or detach the volumes, then try again.", backend, r)
}

// pairDriver keeps a resource's volume driver with its backend: disk images
// for a microVM, the default driver's directories for everything else. What it
// finds is staged with the patch (rp.driver). list are the container backends.
func (s *Server) pairDriver(ctx context.Context, e *domain.Environment, doc *domain.Document, cur *domain.Resource, backend string, rp *ResourcePatch, list []backendInstance) error {
	i := slices.IndexFunc(list, func(b backendInstance) bool { return b.ci.ID == backend })
	if i < 0 {
		return nil // checkBindings says so
	}
	b, bound := list[i], cur.Bindings[aspectDriver]
	if !b.wantsDisks() {
		if bound == "" {
			return nil
		}
		disks, err := s.diskDrivers(ctx)
		if slices.Contains(disks, bound) {
			rp.driver = new(string)
		}
		return err
	}
	if len(b.disks) == 0 {
		if len(rp.Volumes) > 0 || rp.Volumes == nil && len(cur.Volumes) > 0 {
			return problem(http.StatusUnprocessableEntity, "volume_kind", "A microVM needs disk image volumes", noDiskDriver(fmt.Sprintf("%s (%s)", b.ci.Name, b.ci.Component), cur.Name))
		}
		return nil
	}
	driver, _, err := s.deploy.Binding(ctx, e, doc, cur, deploy.KindVolume)
	if err == nil && !slices.Contains(b.disks, driver) {
		rp.driver = &b.disks[0]
	}
	return err
}

// volumeStore is where a backend keeps volume data.
func volumeStore(b backendInstance) string {
	if b.wantsDisks() {
		return "disk images of the volume driver (v/image)"
	}
	if b.provides("volume.dir") {
		return "directories of the volume driver"
	}
	return "its own named volumes"
}

// grantsFor reports, per instance id, whether the project and user may use it (one query).
func (s *Server) grantsFor(ctx context.Context, ops store.Ops, pr *domain.Project, userID string, ids []string) (map[string]bool, error) {
	grants, err := ops.ListComponentGrants(ctx, ids...)
	if err != nil {
		return nil, err
	}
	by := map[string][]*domain.ComponentGrant{}
	for _, g := range grants {
		by[g.InstanceID] = append(by[g.InstanceID], g)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = teams.Allowed(by[id], pr.WorkspaceID, pr.ID, userID)
	}
	return out, nil
}

// backendCheck is what checkBindings needs from outside the staging
// transaction: the instances and the environment's network (no agent call
// or component lookup runs inside the transaction).
type backendCheck struct {
	list    []backendInstance
	network string
}

// prepareBackends reads what checkBindings needs when the patch binds a
// backend, and pairs the volume driver when it does or attaches volumes.
func (s *Server) prepareBackends(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, rp *ResourcePatch) (*backendCheck, error) {
	if rp == nil {
		return nil, nil
	}
	raw, binds := rp.Bindings[AspectBackend]
	if !binds && len(rp.Volumes) == 0 {
		return nil, nil
	}
	doc, err := s.draftOrHead(ctx, p, e)
	if err != nil {
		return nil, err
	}
	cur := doc.Resources[id]
	if cur == nil {
		return nil, nil // stage says so
	}
	backend, own := "", cur
	if raw != nil {
		backend = strings.TrimSpace(*raw)
	}
	names := backend != ""
	if !names {
		if binds {
			own = nil // back to what it inherits
		}
		if backend, _, err = s.deploy.Binding(ctx, e, doc, own, deploy.KindContainer); err != nil {
			return nil, err
		}
		if usual, _ := deploy.AgentInstance(deploy.KindContainer); (backend == "" || backend == usual) && cur.Bindings[aspectDriver] == "" {
			return nil, nil // plain containers and the usual driver: nothing to ask anyone
		}
	}
	list, err := s.containerBackends(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.pairDriver(ctx, e, doc, cur, backend, rp, list); err != nil || !names {
		return nil, err
	}
	network, _, err := s.deploy.Binding(ctx, e, nil, nil, deploy.KindNetwork)
	if err != nil {
		return nil, err
	}
	return &backendCheck{list: list, network: network}, nil
}

// checkBindings validates a patch's bindings at the trust boundary: known
// aspects only (backend, for now), on a resource that runs on a container
// backend, naming an instance that can run it. Clearing always passes.
func (s *Server) checkBindings(ctx context.Context, ops store.Ops, p *auth.Principal, e *domain.Environment, id string, cur *domain.Resource, rp *ResourcePatch, bc *backendCheck) error {
	for aspect, raw := range rp.Bindings {
		if aspect != AspectBackend {
			if slices.Contains(domain.BindingAspects, aspect) {
				return problem(http.StatusUnprocessableEntity, "binding_unsupported", "Can't bind that here yet",
					fmt.Sprintf("bindings.%s can't be set on a resource yet; only bindings.backend (the container backend) can. Set the others for everyone with deploy.instance.<kind> in Settings → Configuration, or the environment's bindings.", aspect))
			}
			return problem(http.StatusUnprocessableEntity, "binding_unknown", "Unknown binding",
				fmt.Sprintf("%q is not a binding aspect. Use bindings.backend to choose the container backend.", aspect))
		}
		v := ""
		if raw != nil {
			v = strings.TrimSpace(*raw)
		}
		if v == "" || v == cur.Bindings[aspect] {
			continue // back to the default, or unchanged
		}
		if cur.Kind == domain.KindFunction {
			return problem(http.StatusUnprocessableEntity, "binding_not_applicable", "Functions pick a runner",
				fmt.Sprintf("“%s” is a function: it runs on a function runner, not a container backend. Choose its runner in the function's Settings › Runner instead.", cur.Name))
		}
		if !runsOnBackend(cur.Kind) {
			return problem(http.StatusUnprocessableEntity, "binding_not_applicable", "Nothing to run",
				fmt.Sprintf("“%s” is a %s: nothing of it runs on a container backend, so there is nothing to bind. Remove bindings.backend from the patch.", cur.Name, cur.Kind))
		}
		var b *backendInstance
		if bc != nil {
			for i := range bc.list {
				if bc.list[i].ci.ID == v {
					b = &bc.list[i]
				}
			}
		}
		if b == nil {
			return problem(http.StatusUnprocessableEntity, "backend_unknown", "No such container backend",
				fmt.Sprintf("No container backend instance has the id %q: it was deleted, or the id is mistyped (an instance id such as agent:container, not a component id such as c/container). "+
					"GET /v1/resources/%s/backends lists the ones you can pick.", v, id))
		}
		pr, err := ops.GetProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		allowed, err := s.grantsFor(ctx, ops, pr, p.User.ID, []string{b.ci.ID})
		if err != nil {
			return err
		}
		if reason, _ := backendFit(*b, cur, bc.network, allowed[b.ci.ID], nil); reason != "" {
			return problem(http.StatusUnprocessableEntity, "backend_unusable", "Can't run on "+b.ci.Name, reason)
		}
	}
	return nil
}

// backendChoices builds GET /v1/resources/{id}/backends.
func (s *Server) backendChoices(ctx context.Context, p *auth.Principal, e *domain.Environment, pr *domain.Project, doc *domain.Document, r *domain.Resource, id string) (*BackendChoices, error) {
	out := &BackendChoices{Bound: r.Bindings[AspectBackend], Options: []BackendOption{}}
	list, err := s.containerBackends(ctx)
	if err != nil {
		return nil, err
	}
	def, from, err := s.deploy.Binding(ctx, e, doc, nil, deploy.KindContainer)
	if err != nil {
		return nil, err
	}
	network, _, err := s.deploy.Binding(ctx, e, doc, nil, deploy.KindNetwork)
	if err != nil {
		return nil, err
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	if d := serving[id]; d != nil {
		out.Serving = deploy.ReadSnapshot(d).Bindings[deploy.KindContainer]
	}
	ids := make([]string, len(list))
	var cur *backendInstance
	for i := range list {
		ids[i] = list[i].ci.ID
		if list[i].ci.ID == out.Serving {
			cur = &list[i]
		}
		if list[i].ci.ID == def {
			out.Default = BackendDefault{ID: def, Name: list[i].ci.Name, From: from}
		}
	}
	if out.Default.ID == "" && def != "" {
		out.Default = BackendDefault{ID: def, Name: def, From: from} // set to an id no instance has: deploys say so
	}
	allowed, err := s.grantsFor(ctx, s.st, pr, p.User.ID, ids)
	if err != nil {
		return nil, err
	}
	for _, b := range list {
		o := BackendOption{ID: b.ci.ID, Name: b.ci.Name, Component: b.ci.Component, State: b.state, Enabled: b.ci.Enabled, IsDefault: b.ci.IsDefault, Agent: b.agent, Provides: []string{}}
		if b.info != nil {
			o.Title, o.Description, o.Icon, o.Provides = b.info.DisplayName, b.info.Description, b.info.Icon, append(o.Provides, b.info.Provides...)
		}
		o.Reason, o.Warnings = backendFit(b, r, network, allowed[b.ci.ID], cur)
		o.Usable = o.Reason == ""
		if !runsOnBackend(r.Kind) {
			o.Usable, o.Reason = false, fmt.Sprintf("“%s” is a %s, which doesn't run on a container backend.", r.Name, r.Kind)
		}
		out.Options = append(out.Options, o)
	}
	return out, nil
}

func (s *Server) registerBackends() {
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-backends", Method: http.MethodGet, Path: "/v1/resources/{id}/backends", Tags: []string{"Resources"},
		Summary: "Container backends a resource can run on",
		Description: "Its own binding (bindings.backend, your draft when you have one), the default it inherits and where that comes from, the backend its serving deployment runs on, " +
			"and every container backend instance with whether it can run this resource (usable, or reason with the fix) and what switching to it means (warnings). " +
			"Bind one by staging an update with patch.bindings.backend (null or \"\" returns to the default); it takes effect with the next deploy."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body *BackendChoices }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			r := doc.Resources[in.ID]
			if r == nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w (deleted in your draft)", in.ID, store.ErrNotFound))
			}
			out, err := s.backendChoices(ctx, p, e, pr, doc, r, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *BackendChoices }{out}, nil
		})
}

// bindingsPatch is the merge patch of a ResourcePatch's bindings: null clears an aspect.
func bindingsPatch(b map[string]*string) map[string]any {
	out := make(map[string]any, len(b))
	for k, v := range b {
		if v == nil || strings.TrimSpace(*v) == "" {
			out[k] = nil
		} else {
			out[k] = strings.TrimSpace(*v)
		}
	}
	return out
}
