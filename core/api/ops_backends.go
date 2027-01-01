package api

// Container backend per resource (D136): a service, database or cron job may
// bind the container backend instance it runs on (bindings.backend), or
// inherit the default. GET /v1/resources/{id}/backends lists the choices with
// whether each can run it; staging a binding is checked by the same rules
// (checkBindings), so the API refuses what the picker shows disabled.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
)

// AspectBackend is the binding aspect of the container backend (component kind "c").
const AspectBackend = "backend"

// aspectDriver is the volume driver's. It follows the backend, because a
// microVM mounts disk images and a container directories (pairDriver, D357);
// a person may name one of those the backend can mount.
const aspectDriver = "volumeDriver"

// diskVolumes is what a backend that mounts disk images, and a driver that makes them, provide.
const diskVolumes = "volume.block"

// claimVolumes is what a cluster of its own (c/kubernetes) and a driver of its claims (v/csi) provide.
const claimVolumes = "volume.claim"

// claimDriver is the volume driver of clusters.
const claimDriver = "v/csi"

// BackendChoices is what a resource can run on.
type BackendChoices struct {
	Bound         string          `json:"bound,omitempty" doc:"The resource's own binding (your draft); empty: it inherits the default."`
	Default       BackendDefault  `json:"default" doc:"What it runs on when it binds none."`
	Serving       string          `json:"serving,omitempty" doc:"The instance its serving deployment runs on; empty when nothing runs."`
	Kubectl       string          `json:"kubectl,omitempty" doc:"It runs in a Kubernetes cluster: the command that opens a shell in it with your own kubeconfig."`
	BoundDriver   string          `json:"boundDriver,omitempty" doc:"The volume driver it names (bindings.volumeDriver, your draft); empty: Kild picks the one that fits its backend."`
	ServingDriver string          `json:"servingDriver,omitempty" doc:"The volume driver the data of its volumes is with; empty when it has none yet."`
	Options       []BackendOption `json:"options" doc:"Every container backend instance: the server's, then the kild agent's."`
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
	// Drivers: empty for a backend with volumes of its own (Docker's).
	Driver  string         `json:"driver,omitempty" doc:"The volume driver it gets on this backend when it names none."`
	Drivers []DriverOption `json:"drivers" nullable:"false" doc:"The volume drivers this backend can mount from; empty when it keeps volumes itself. Bind one with patch.bindings.volumeDriver (null or \"\": Kild picks)."`
}

// DriverOption is a volume driver a backend can mount from.
type DriverOption struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Component string   `json:"component" doc:"e.g. v/dir, v/zfs, v/image."`
	Title     string   `json:"title,omitempty" doc:"The component's display name."`
	Usable    bool     `json:"usable" doc:"It can keep this resource's volumes; staging it is refused otherwise."`
	Reason    string   `json:"reason,omitempty" doc:"Why it can't, and how to fix that."`
	Warnings  []string `json:"warnings" nullable:"false" doc:"It can, but switching to it has consequences worth knowing first."`
}

// backendInstance is a container backend instance with its component's info.
type backendInstance struct {
	ci    *domain.ComponentInstance
	agent bool
	state string
	why   string                   // what it says of its state
	info  *component.ComponentInfo // nil: the component could not describe itself
	// drivers are the enabled volume drivers that make what it mounts: disk
	// images or directories. keeps are those, the ones turned off, and the ones
	// that did not say what they make.
	drivers, keeps []string
	off            []string          // of keeps, those turned off
	vols           []backendInstance // the instances of keeps
	silent         bool              // the agent did not answer, so its own drivers may be missing in both
}

func (b backendInstance) provides(c string) bool {
	return b.info != nil && slices.Contains(b.info.Provides, c)
}

// wantsDisks: it mounts volumes as disk images only.
func (b backendInstance) wantsDisks() bool {
	return b.provides(diskVolumes) && !b.provides("volume.dir")
}

// ownCluster: it is a cluster with a network and volumes of its own (D365).
func (b backendInstance) ownCluster() bool {
	return b.provides(claimVolumes) && b.provides("network.foreign")
}

// mountsDrivers: it mounts what a volume driver makes. Else it has volumes of its own (Docker's named ones), or none.
func (b backendInstance) mountsDrivers() bool {
	return b.volumeKind() != "volume.dir" || b.provides("volume.dir")
}

// volumeKind is the kind of volume a backend mounts, or a driver makes.
func (b backendInstance) volumeKind() string {
	switch {
	case b.provides(claimVolumes):
		return claimVolumes
	case b.wantsDisks():
		return diskVolumes
	}
	return "volume.dir"
}

// driverFor is the volume driver a resource gets on this backend: its own
// (bound) where that fits. Else, for a backend it names itself (named), the one
// its data is with (serving), so that naming the backend it runs on keeps its
// data. Else the one it inherits, or the first that makes what the backend mounts.
func (b backendInstance) driverFor(bound, inherited, serving string, named bool) string {
	keeps := func(id string) bool { return id != "" && slices.Contains(b.keeps, id) }
	switch {
	case keeps(bound) || bound != "" && len(b.drivers) == 0:
		return bound
	case named && keeps(serving):
		return serving
	case !keeps(inherited) && len(b.drivers) > 0:
		return b.drivers[0]
	}
	return inherited
}

// place is where it keeps the volumes of a resource that has this driver.
func (b backendInstance) place(driver string) deploy.VolumePlace {
	var kinds []string
	if b.info != nil {
		for _, p := range b.info.Provides {
			if k, ok := strings.CutPrefix(p, "volume."); ok {
				kinds = append(kinds, k)
			}
		}
	}
	return deploy.PlaceOf(b.ci.ID, driver, kinds)
}

// containerBackends lists the container backend instances, each with the
// volume drivers it can use.
func (s *Server) containerBackends(ctx context.Context) ([]backendInstance, error) {
	list, err := s.instancesOf(ctx, deploy.KindContainer)
	if err != nil {
		return nil, err
	}
	vols, err := s.instancesOf(ctx, deploy.KindVolume)
	for i := range list {
		for _, v := range vols {
			list[i].silent = list[i].silent || strings.HasPrefix(v.why, agentSilent)
			fits := v.volumeKind() == list[i].volumeKind()
			if fits || v.info == nil {
				list[i].keeps, list[i].vols = append(list[i].keeps, v.ci.ID), append(list[i].vols, v)
			}
			switch {
			case !v.ci.Enabled:
				list[i].off = append(list[i].off, v.ci.ID)
			case fits && v.info != nil:
				list[i].drivers = append(list[i].drivers, v.ci.ID)
			}
		}
	}
	return list, err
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

// backendFit says why b can't run r ("" when it can) and what switching to it
// means. network is the environment's network instance ("" for none). was is
// where the data of r's volumes is (nil: nothing deployed), will where b keeps them.
func backendFit(b backendInstance, r *domain.Resource, network string, allowed bool, was *deploy.VolumePlace, will deploy.VolumePlace) (string, []string) {
	name := fmt.Sprintf("%s (%s)", b.ci.Name, b.ci.Component)
	switch {
	case b.ci.Kind != deploy.KindContainer:
		return fmt.Sprintf("%s is a %q component, not a container backend. Pick an instance of kind \"c\" (GET /v1/resources/{id}/backends lists them).", name, b.ci.Kind), nil
	case b.ci.Component == deploy.ComponentVM && r.Kind != domain.KindVM:
		return fmt.Sprintf("%s runs whole virtual machines from system images (Add → Virtual machine), not containers. For a service with a kernel of its own, pick c/microvm.", name), nil
	case !b.ci.Enabled:
		return fmt.Sprintf("%s is turned off, so nothing can start on it. Turn it on in Settings → Components → %s, or pick another backend.", name, b.ci.Name), nil
	case !allowed:
		return fmt.Sprintf("An admin restricted %s to other workspaces, projects or people. Ask an admin to grant this project access in Settings → Components → %s → Access, or pick another backend.", name, b.ci.Name), nil
	case b.info == nil:
		return fmt.Sprintf("%s did not describe itself, so it isn't known whether it can run this. Check it in Settings → Components → %s (it may be crashed or missing from this build).", name, b.ci.Name), nil
	case b.wantsDisks() && b.why != "" && (component.State(b.state) == component.StateBackoff || component.State(b.state) == component.StateDegraded):
		return fmt.Sprintf("%s cannot start VMs on this machine: %s", name, b.why), nil // no KVM, mostly: a deployment would only fail
	case network != "" && !b.provides("netns") && !b.ownCluster():
		return fmt.Sprintf("%s runs workloads on its own networks and can't join this environment's private network (%s), so its deploys would fail. Pick a backend that joins network namespaces, such as c/container or c/gvisor.", name, network), nil
	case len(r.Volumes) > 0 && b.volumeKind() != "volume.dir":
		if len(b.drivers) == 0 {
			return b.noDriver(r.Name), nil
		}
	case len(r.Volumes) > 0 && !b.provides("volume.dir") && !b.provides("volume.named"):
		return fmt.Sprintf("%s can't mount volumes, and %s has %d attached. Detach them, or pick a backend with volume support (c/container, c/gvisor, c/docker).", name, r.Name, len(r.Volumes)), nil
	}
	warnings := []string{}
	if b.ownCluster() {
		var set struct { // what its form says
			RegistryAddress, PodSecurity string
		}
		var svc struct {
			Source struct{ Repo string }
			Config struct{ RunAsUser string }
		}
		_, _ = json.Unmarshal(b.ci.Config, &set), json.Unmarshal(r.Spec, &svc) // what cannot be read counts as not set, as in core/deploy
		if svc.Source.Repo != "" && set.RegistryAddress == "" {
			return fmt.Sprintf("%s is built from a repository, and the machines of %s cannot reach Kild's registry to fetch the result. Give the registry an address and set it as Address of Kild's registry in Settings → Components → %s, or pick another backend.", r.Name, b.ci.Name, b.ci.Name), nil
		}
		if set.PodSecurity != "baseline" && strings.TrimSpace(svc.Config.RunAsUser) == "" {
			warnings = append(warnings, fmt.Sprintf("No process runs as root on %s. If the image of %s does, set Run as user (Settings → Deploy) to a number that is not 0 first.", b.ci.Name, r.Name))
		}
		warnings = append(warnings, fmt.Sprintf("Services on %s and services on Kild's own machines cannot reach each other by their private names. Put the ones that talk to each other in the same place, or use a public domain.", b.ci.Name))
		warnings = append(warnings, deploy.ClusterLimits(r)...)
	} else if deploy.PauseWhenSleeping(r) && !b.provides("pause") { // in a cluster it does not even sleep by itself
		warnings = append(warnings, fmt.Sprintf("Pause when sleeping does nothing on %s: Kild cannot pause a container there, so the service stops when it sleeps.", b.ci.Name))
	}
	if len(r.Volumes) > 0 && was != nil && !was.Same(will) {
		warnings = append(warnings, startsEmpty(r.Name, b.ci.Component, will, *was))
	}
	switch component.State(b.state) {
	case component.StateStopped, component.StateBackoff, component.StateDegraded:
		warnings = append(warnings, fmt.Sprintf("%s is %s right now: deploys on it fail until it runs again. Check it in Settings → Components → %s.", b.ci.Name, b.state, b.ci.Name))
	}
	return "", warnings
}

func startsEmpty(name, component string, will, was deploy.VolumePlace) string {
	return fmt.Sprintf("%s starts on empty volumes there: %s keeps them in %s, and today's data stays in %s. Back the volumes up first (Backups), then restore them after the switch.",
		name, component, will, was)
}

// driverOptions are the volume drivers r can have on b.
func (b backendInstance) driverOptions(r *domain.Resource, allowed map[string]bool, was *deploy.VolumePlace) []DriverOption {
	out := []DriverOption{}
	if !b.mountsDrivers() {
		return out
	}
	for _, v := range b.vols {
		o := DriverOption{ID: v.ci.ID, Name: v.ci.Name, Component: v.ci.Component, Warnings: []string{}}
		if v.info != nil {
			o.Title = v.info.DisplayName
		}
		o.Reason = b.driverFit(v.ci.ID, allowed[v.ci.ID])
		if o.Usable = o.Reason == ""; o.Usable && was != nil && len(r.Volumes) > 0 && !was.Same(b.place(v.ci.ID)) {
			o.Warnings = append(o.Warnings, startsEmpty(r.Name, v.ci.Component, b.place(v.ci.ID), *was))
		}
		out = append(out, o)
	}
	return out
}

// driverFit says why volumes on b can't be with the driver id ("" when they can).
func (b backendInstance) driverFit(id string, allowed bool) string {
	i := slices.IndexFunc(b.vols, func(v backendInstance) bool { return v.ci.ID == id })
	switch {
	case !b.mountsDrivers():
		return fmt.Sprintf("%s (%s) keeps volumes itself, so no volume driver has a part in them. Pick another container backend first, or go back to Default.", b.ci.Name, b.ci.Component)
	case i < 0:
		return fmt.Sprintf("%s (%s) has no volume driver %q it can mount from: the id is mistyped, it was deleted, or it makes another kind of volume (directories for containers, disk images for microVMs, claims for a cluster). "+
			"GET /v1/resources/{id}/backends lists the ones that fit, under drivers.", b.ci.Name, b.ci.Component, id)
	}
	v := b.vols[i]
	name := fmt.Sprintf("%s (%s)", v.ci.Name, v.ci.Component)
	switch {
	case !v.ci.Enabled:
		return fmt.Sprintf("%s is turned off, so a deployment could not start. Turn it on in Settings → Components → %s, or pick another.", name, v.ci.Name)
	case !allowed:
		return fmt.Sprintf("An admin restricted %s to other workspaces, projects or people. Ask an admin to grant this project access in Settings → Components → %s → Access, or pick another.", name, v.ci.Name)
	case v.info == nil:
		return fmt.Sprintf("%s did not describe itself, so it isn't known whether its volumes fit %s. Check it in Settings → Components → %s.", name, b.ci.Name, v.ci.Name)
	}
	return ""
}

// noDriver says why r can't have volumes on b, and how to fix it.
func (b backendInstance) noDriver(r string) string {
	backend := fmt.Sprintf("%s (%s)", b.ci.Name, b.ci.Component)
	if b.volumeKind() == claimVolumes {
		return fmt.Sprintf("%s mounts volumes the cluster makes, and no volume driver here asks it for them: %s has volumes. "+
			"Add v/csi in Settings → Components (Add → Kubernetes volumes) with the same kubeconfig, or detach the volumes, then try again.", backend, r)
	}
	return fmt.Sprintf("%s mounts volumes as disk images, and no volume driver here makes those: %s has volumes, and v/dir keeps them as directories. "+
		"Add v/image in Settings → Components (Add → Disk image volumes), or detach the volumes, then try again.", backend, r)
}

// inheritedDriver is the volume driver r gets when it names none itself.
func (s *Server) inheritedDriver(ctx context.Context, e *domain.Environment, doc *domain.Document, r *domain.Resource) (string, error) {
	c := *r
	c.Bindings = maps.Clone(r.Bindings)
	delete(c.Bindings, aspectDriver)
	id, _, err := s.deploy.Binding(ctx, e, doc, &c, deploy.KindVolume)
	return id, err
}

// pairDriver keeps a resource's volume driver with its backend (driverFor):
// disk images for a microVM, claims for a cluster, directories for everything else. What it finds is
// staged with the patch (rp.driver). named: the patch names the backend. list
// are the container backends.
func (s *Server) pairDriver(ctx context.Context, e *domain.Environment, doc *domain.Document, id string, cur *domain.Resource, backend string, named bool, rp *ResourcePatch, list []backendInstance) error {
	i := slices.IndexFunc(list, func(b backendInstance) bool { return b.ci.ID == backend })
	pick, picks := rp.Bindings[aspectDriver]
	if i < 0 {
		if picks && pick != nil && strings.TrimSpace(*pick) != "" && !named {
			return problem(http.StatusUnprocessableEntity, "driver_unusable", "No container backend to pair it with", "Which volume drivers fit depends on the container backend, and this resource has none that exists. Pick its container backend first.")
		}
		return nil // checkBindings says so
	}
	b, bound := list[i], cur.Bindings[aspectDriver]
	if picks {
		if pick != nil && strings.TrimSpace(*pick) != "" {
			want := strings.TrimSpace(*pick)
			if b.silent && deploy.OnAgent(want) && !slices.Contains(b.keeps, want) {
				return problem(http.StatusServiceUnavailable, "agent_unavailable", "The kild agent isn't answering",
					"Kild cannot ask it about its volume drivers right now, so nothing was changed. Check the agent: sudo systemctl status kild-agent. Start it: sudo systemctl start kild-agent. Then try again.")
			}
			if why := b.driverFit(want, true); why != "" { // checkBindings asks for the grant
				return problem(http.StatusUnprocessableEntity, "driver_unusable", "That volume driver can't be used", why)
			}
			rp.driver = &want
			return nil
		}
		bound, rp.driver = "", new(string) // back to what it gets by itself, found below
	}
	if b.volumeKind() != "volume.dir" && len(b.drivers) == 0 {
		if len(rp.Volumes) > 0 || rp.Volumes == nil && len(cur.Volumes) > 0 {
			title := "A microVM needs disk image volumes"
			if b.volumeKind() == claimVolumes {
				title = "A cluster needs volumes of its own"
			}
			return problem(http.StatusUnprocessableEntity, "volume_kind", title, b.noDriver(cur.Name))
		}
		return nil
	}
	inherited, err := s.inheritedDriver(ctx, e, doc, cur)
	if err != nil {
		return err
	}
	_, last, err := s.deploy.LastUse(ctx, e.ID, id, cur.Volumes)
	if err != nil {
		return err
	}
	mounts := b.mountsDrivers()
	if mounts && b.silent && (len(cur.Volumes) > 0 || len(rp.Volumes) > 0) {
		for _, id := range []string{bound, last, inherited} {
			if deploy.OnAgent(id) && !slices.Contains(b.keeps, id) {
				if _, picks := rp.Bindings[AspectBackend]; !picks {
					return nil // only a volume is attached: its driver stays what it is
				}
				return problem(http.StatusServiceUnavailable, "agent_unavailable", "The kild agent isn't answering",
					fmt.Sprintf("%s has volumes, and Kild cannot ask the agent about their driver %s right now. Another driver would start them empty, so nothing was changed. "+
						"Check the agent: sudo systemctl status kild-agent. Start it: sudo systemctl start kild-agent. Then try again.", cur.Name, id))
			}
		}
	}
	want := b.driverFor(bound, inherited, last, named)
	if mounts && named && last != "" && want == last && slices.Contains(b.off, want) {
		return problem(http.StatusUnprocessableEntity, "volume_driver_off", "The volume driver is turned off",
			fmt.Sprintf("The data of %s's volumes is with %s, which is turned off, so a deployment could not start. Turn it on in Settings → Components, then try again.", cur.Name, want))
	}
	if want == bound {
		return nil
	}
	if want == inherited && (!named || last == "" || last == want) {
		want = "" // it needs none of its own. Naming a backend that leaves the old driver is a choice, and the picker warns of it
	}
	if want != bound {
		rp.driver = &want
	}
	return nil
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
	if len(rp.Bindings) == 0 && len(rp.Volumes) == 0 {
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
	return s.backendsFor(ctx, e, doc, id, cur, rp)
}

// backendsFor is prepareBackends for a resource as cur describes it, which doc
// does not have when it is new.
func (s *Server) backendsFor(ctx context.Context, e *domain.Environment, doc *domain.Document, id string, cur *domain.Resource, rp *ResourcePatch) (*backendCheck, error) {
	raw, binds := rp.Bindings[AspectBackend]
	_, picks := rp.Bindings[aspectDriver]
	if !binds && !picks && len(rp.Volumes) == 0 {
		return nil, nil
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
		var err error
		if backend, _, err = s.deploy.Binding(ctx, e, doc, own, deploy.KindContainer); err != nil {
			return nil, err
		}
		if usual, _ := deploy.AgentInstance(deploy.KindContainer); !picks && (backend == "" || backend == usual) && cur.Bindings[aspectDriver] == "" {
			return nil, nil // plain containers and the usual driver: nothing to ask anyone
		}
	}
	list, err := s.containerBackends(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.pairDriver(ctx, e, doc, id, cur, backend, names, rp, list); err != nil || !names {
		return nil, err
	}
	network, _, err := s.deploy.Binding(ctx, e, nil, nil, deploy.KindNetwork)
	if err != nil {
		return nil, err
	}
	return &backendCheck{list: list, network: network}, nil
}

// checkBindings validates a patch's bindings at the trust boundary: known
// aspects only (the backend, and the volume driver pairDriver checked), on a resource that runs on a container
// backend, naming an instance that can run it. Clearing always passes.
func (s *Server) checkBindings(ctx context.Context, ops store.Ops, p *auth.Principal, e *domain.Environment, id string, cur *domain.Resource, rp *ResourcePatch, bc *backendCheck) error {
	for aspect, raw := range rp.Bindings {
		if aspect != AspectBackend && aspect != aspectDriver {
			if slices.Contains(domain.BindingAspects, aspect) {
				return problem(http.StatusUnprocessableEntity, "binding_unsupported", "Can't bind that here yet",
					fmt.Sprintf("bindings.%s can't be set on a resource yet; only bindings.backend (the container backend) and bindings.volumeDriver can. Set the others for everyone with deploy.instance.<kind> in Settings → Configuration, or the environment's bindings.", aspect))
			}
			return problem(http.StatusUnprocessableEntity, "binding_unknown", "Unknown binding",
				fmt.Sprintf("%q is not a binding aspect. Use bindings.backend to choose the container backend, bindings.volumeDriver for the volume driver.", aspect))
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
		if cur.Kind == domain.KindVM {
			return problem(http.StatusUnprocessableEntity, "binding_not_applicable", "Machines run on c/kvm",
				fmt.Sprintf("“%s” is a virtual machine: c/kvm runs it, and a machine never moves from where it was made. Remove bindings.backend from the patch.", cur.Name))
		}
		if !runsOnBackend(cur.Kind) {
			return problem(http.StatusUnprocessableEntity, "binding_not_applicable", "Nothing to run",
				fmt.Sprintf("“%s” is a %s: nothing of it runs on a container backend, so there is nothing to bind. Remove bindings.%s from the patch.", cur.Name, cur.Kind, aspect))
		}
		if aspect == aspectDriver {
			pr, err := ops.GetProject(ctx, e.ProjectID)
			if err != nil {
				return err
			}
			allowed, err := s.grantsFor(ctx, ops, pr, p.User.ID, []string{v})
			if err != nil {
				return err
			}
			if !allowed[v] {
				return problem(http.StatusUnprocessableEntity, "driver_unusable", "That volume driver can't be used",
					fmt.Sprintf("An admin restricted %s to other workspaces, projects or people. Ask an admin to grant this project access in Settings → Components, or pick another.", v))
			}
			continue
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
		reason, _ := backendFit(*b, cur, bc.network, allowed[b.ci.ID], nil, deploy.VolumePlace{})
		if reason == "" && b.ownCluster() {
			if reason, err = deploy.ClusterRefuses(ctx, e.ProjectID, e.ID, cur); err != nil {
				return err
			}
		}
		if reason != "" {
			return problem(http.StatusUnprocessableEntity, "backend_unusable", "Can't run on "+b.ci.Name, reason)
		}
	}
	return nil
}

// backendChoices builds GET /v1/resources/{id}/backends.
func (s *Server) backendChoices(ctx context.Context, p *auth.Principal, e *domain.Environment, pr *domain.Project, doc *domain.Document, r *domain.Resource, id string) (*BackendChoices, error) {
	out := &BackendChoices{Bound: r.Bindings[AspectBackend], BoundDriver: r.Bindings[aspectDriver], Options: []BackendOption{}}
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
		snap := deploy.ReadSnapshot(d)
		out.Serving, out.Kubectl = snap.Bindings[deploy.KindContainer], s.deploy.Kubectl(ctx, d, &snap)
	}
	had, last, err := s.deploy.LastUse(ctx, e.ID, id, r.Volumes) // also of one that is paused or crashed
	if err != nil {
		return nil, err
	}
	driver, err := s.inheritedDriver(ctx, e, doc, r)
	if err != nil {
		return nil, err
	}
	if len(r.Volumes) > 0 {
		out.ServingDriver = last
	}
	ids := make([]string, len(list))
	var was *deploy.VolumePlace
	for i := range list {
		ids[i] = list[i].ci.ID
		if list[i].ci.ID == had {
			p := list[i].place(last)
			was = &p
		}
		if list[i].ci.ID == def {
			out.Default = BackendDefault{ID: def, Name: list[i].ci.Name, From: from}
		}
		ids = append(ids, list[i].keeps...)
	}
	if out.Default.ID == "" && def != "" {
		out.Default = BackendDefault{ID: def, Name: def, From: from} // set to an id no instance has: deploys say so
	}
	allowed, err := s.grantsFor(ctx, s.st, pr, p.User.ID, ids)
	if err != nil {
		return nil, err
	}
	for _, b := range list {
		o := BackendOption{ID: b.ci.ID, Name: b.ci.Name, Component: b.ci.Component, State: b.state, Enabled: b.ci.Enabled, IsDefault: b.ci.IsDefault, Agent: b.agent, Provides: []string{},
			Drivers: b.driverOptions(r, allowed, was)}
		if len(o.Drivers) > 0 {
			o.Driver = b.driverFor("", driver, last, b.ci.ID != cmp.Or(out.Bound, def)) // the one it has already is not named anew
		}
		if b.info != nil {
			o.Title, o.Description, o.Icon, o.Provides = b.info.DisplayName, b.info.Description, b.info.Icon, append(o.Provides, b.info.Provides...)
		}
		o.Reason, o.Warnings = backendFit(b, r, network, allowed[b.ci.ID], was, b.place(b.driverFor(r.Bindings[aspectDriver], driver, last, true)))
		if o.Reason == "" && b.ownCluster() {
			if o.Reason, err = deploy.ClusterRefuses(ctx, e.ProjectID, e.ID, r); err != nil {
				return nil, err
			}
		}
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
			"Bind one by staging an update with patch.bindings.backend (null or \"\" returns to the default); it takes effect with the next deploy. " +
			"Each backend lists the volume drivers it can mount from (drivers); bind one with patch.bindings.volumeDriver."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body *BackendChoices }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, _, err := s.resourceOrStaged(ctx, p, in.ID)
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
