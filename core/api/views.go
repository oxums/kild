package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/helpers"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
)

// View models: the shapes the dashboard renders (web/src/api/types.ts). Each
// joins domain data that is stored apart (document, layout, deployments).

type UserView struct {
	ID                  string              `json:"id"`
	Email               string              `json:"email"`
	Name                string              `json:"name"`
	AvatarURL           string              `json:"avatarUrl,omitempty"`
	Role                domain.InstanceRole `json:"role" enum:"owner,admin,user"`
	PersonalWorkspaceID string              `json:"personalWorkspaceId,omitempty"`
}

func userView(u *domain.User) UserView {
	return UserView{ID: u.ID, Email: u.Email, Name: u.Name, AvatarURL: u.AvatarURL, Role: u.Role, PersonalWorkspaceID: u.PersonalWorkspaceID}
}

type SessionView struct {
	User          UserView  `json:"user"`
	SetupComplete bool      `json:"setupComplete"`
	SessionID     string    `json:"sessionId,omitempty"`
	ExpiresAt     time.Time `json:"expiresAt,omitzero"`
	// RecoveryKeyPending: the owner has not confirmed saving the master key's
	// recovery copy yet; the dashboard shows that step before anything else.
	RecoveryKeyPending bool `json:"recoveryKeyPending,omitempty"`
	HasPassword        bool `json:"hasPassword" doc:"false: you came in with another provider and have no password here yet. POST /v1/me/password sets one."`
	PasswordOff        bool `json:"passwordOff,omitempty" doc:"A password would let you in nowhere: only single sign-on is allowed here, and you are not among those who keep one for emergencies."`
	// FirstPasswordUntil: so that the dashboard asks for another sign-in before somebody has typed a password.
	FirstPasswordUntil time.Time `json:"firstPasswordUntil,omitzero" doc:"Without a password: how long this session can set one (auth.password.first_within). Later, sign in again first."`
	ThroughMain        bool      `json:"throughMain,omitempty" doc:"You came in through the main instance (GET /v1/peers/main)."`
	MustConfirm        bool      `json:"mustConfirm,omitempty" doc:"What still works when this session is over asks for your password on this instance first: 403 confirm_password. Send it to POST /v1/peers/main/confirm."`
}

func sessionView(p *auth.Principal) SessionView {
	v := SessionView{User: userView(p.User), SetupComplete: true, ExpiresAt: p.ExpiresAt(), HasPassword: p.User.PasswordHash != ""}
	if p.Session != nil {
		v.SessionID = p.Session.ID
	}
	return v
}

type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type SourceView struct {
	Image  string `json:"image,omitempty"`
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch,omitempty"`
}

type VolumeView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	UsedBytes   int64  `json:"usedBytes" doc:"Space used, as the volume driver measured it; 0 unless usage is measured."`
	Usage       string `json:"usage" enum:"measured,notDeployed,unknown" doc:"measured: usedBytes is the driver's. notDeployed: no data on disk yet (it is created on its service's first deployment). unknown: being measured. Live: volumes.usage events."`
	SizeBytes   int64  `json:"sizeBytes" doc:"Its own size, or its size group's max (shared with the group's other volumes)."`
	MountPath   string `json:"mountPath"`
	VolumeGroup string `json:"volumeGroup,omitempty" doc:"The size group it shares, if any."`
}

type StatusView struct {
	State        domain.DeploymentState `json:"state"`
	DeploymentID string                 `json:"deploymentId"`
	Message      string                 `json:"message,omitempty" doc:"What it does now. An active one that publishes a TCP port and whose app does not listen yet says \"Starting: …\", and \"Not answering: …\" with what to check once that takes longer than its health check timeout, or when the app stopped listening."`
	Since        time.Time              `json:"since"`
	// LastDeployFailed: the newest deployment failed or crashed while an older
	// one keeps serving; State and DeploymentID are the serving one's.
	LastDeployFailed   bool   `json:"lastDeployFailed"`
	FailedDeploymentID string `json:"failedDeploymentId,omitempty" doc:"The failed deployment, when lastDeployFailed."`
	// Restarting: the serving deployment's process is being restarted (same deployment, fresh process).
	Restarting bool   `json:"restarting"`
	BlockedBy  string `json:"blockedBy,omitempty" doc:"Failed because a service it depends on failed: that service's name (\"A and B\" for several). It redeploys by itself once that one runs again (gates.dependencies.redeploy)."`
}

// resourceStatus is what a node shows: the newest deployment, unless it
// failed while an older one still serves (then the serving one, flagged).
func resourceStatus(latest, serving *domain.Deployment, restarting bool) *StatusView {
	if latest == nil {
		return nil
	}
	d := latest
	out := &StatusView{}
	if (latest.State == domain.DeployFailed || latest.State == domain.DeployCrashed) && serving != nil && serving.ID != latest.ID {
		d = serving
		out.LastDeployFailed, out.FailedDeploymentID = true, latest.ID
	}
	out.State, out.DeploymentID, out.Message, out.Since = deploy.StateOf(d), d.ID, d.Message, d.UpdatedAt
	if out.LastDeployFailed {
		out.Message = "Latest deployment failed (" + or(latest.Message, string(latest.State)) + "); still serving the previous one"
		if domain.ListenWord(d.State, d.Message) != "" { // the one that should serve does not: said first
			out.Message = strings.TrimSuffix(d.Message, ".") + ". " + out.Message
		}
	}
	if restarting && (d.State == domain.DeployActive || d.State == domain.DeploySleeping) {
		out.Restarting, out.Message = true, "Restarting"
	}
	return out
}

// blockedBy names the dependencies whose failure stopped d (failed at
// deploy.StepDependency) and that still don't run, for its card (D80).
func blockedBy(d *domain.Deployment, latest, serving map[string]*domain.Deployment) string {
	if d == nil || d.State != domain.DeployFailed || d.Step != deploy.StepDependency {
		return ""
	}
	snap := deploy.ReadSnapshot(d)
	if snap.Resource == nil {
		return ""
	}
	var names []string
	for _, dep := range snap.Resource.DependsOn {
		l := latest[dep.Service]
		if l == nil || l.State == domain.DeployActive || (serving[dep.Service] != nil && serving[dep.Service].State == domain.DeployActive) {
			continue
		}
		if ds := deploy.ReadSnapshot(l); ds.Resource != nil && ds.Resource.Name != "" {
			names = append(names, ds.Resource.Name)
		}
	}
	if len(names) > 1 {
		return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	return strings.Join(names, "")
}

// ResourceView is a resource on the canvas: its spec joined with layout and status.
type ResourceView struct {
	ID            string              `json:"id"`
	EnvironmentID string              `json:"environmentId"`
	Kind          domain.ResourceKind `json:"kind"`
	Name          string              `json:"name" doc:"Display name, e.g. Web app."`
	Hostname      string              `json:"hostname" doc:"DNS label, unique in the environment."`
	HostnameAuto  bool                `json:"hostnameAuto" doc:"The hostname is derived from the name (none was set) and follows renames."`
	Icon          domain.Icon         `json:"icon"`
	Source        *SourceView         `json:"source,omitempty"`
	URL           string              `json:"url,omitempty"`
	Applied       []AppliedDomain     `json:"appliedDomains,omitempty" doc:"Services: the web domains it answers on in the applied configuration (the head revision, not staged edits): generated first, then custom, each in Settings order. TCP and UDP ports are left out. The canvas card links them (D75)."`
	InternalHost  string              `json:"internalHost"`
	HTTPPort      int                 `json:"httpPort,omitempty" doc:"Services: the port it serves HTTP on (its PORT), where web domains without a targetPort go (D73)."`
	Position      Position            `json:"position"`
	Volumes       []VolumeView        `json:"volumes" doc:"Attached volumes, in mount order."`
	Files         []FileView          `json:"files" doc:"Mounted single files (D24), in tab order."`
	UsedBytes     int64               `json:"usedBytes,omitempty" doc:"Volumes: space used, as the volume driver measured it."`
	Usage         string              `json:"usage,omitempty" enum:"measured,notDeployed,unknown" doc:"Volumes: whether usedBytes is measured, the volume has no data on disk yet, or its usage is being measured (VolumeView.usage)."`
	SizeBytes     int64               `json:"sizeBytes,omitempty" doc:"Volumes: size, or the size group's max (shared)."`
	VolumeGroup   string              `json:"volumeGroup,omitempty" doc:"Volumes: the size group it shares (environment view volumeGroups)."`
	References    []string            `json:"references" doc:"Resources this one references through its variables (derived, read-only)."`
	Status        *StatusView         `json:"status,omitempty"`
	Config        map[string]any      `json:"config,omitempty"`

	// DependsOn: what it waits for when it starts (core/gates); the canvas draws it as its own arrow.
	DependsOn []domain.Dependency `json:"dependsOn,omitempty"`
	// Bindings: its own component instance choices (D136); an aspect it leaves out inherits the default.
	Bindings map[string]string `json:"bindings,omitempty" doc:"Its own bindings, aspect → component instance id (backend: the container backend). Absent aspects inherit the environment's or the instance default; GET /v1/resources/{id}/backends says which."`

	// HA: its place in a Postgres high-availability group (core/pgha, D360).
	HA *ResourceHA `json:"ha,omitempty" doc:"Its place in a high-availability group; absent: a resource of its own. A group is one database to people: the canvas shows only that."`

	// RouteErrors: what its router can't serve now (D78); live as routes.status on the environment's topic.
	RouteErrors []deploy.RouteError `json:"routeErrors,omitempty" doc:"Routes of this service its router can't serve now: a TCP/UDP port that can't be opened (in use, no privilege), a route left out as invalid, web routes the router can't load. Each says what to do. Live: routes.status events."`
	// RoutePorts: the states of its public TCP/UDP ports a running deployment serves (D98); live as routes.status.
	RoutePorts []deploy.RoutePort `json:"routePorts,omitempty" doc:"States of the public TCP/UDP ports a running deployment serves: listening, no running replica, asleep, starting (the app does not listen yet), the app not answering, a name that leads to Cloudflare's proxy or a tunnel, or an error, with what the router saw. A port of the settings that is missing is not deployed or not running. Live: routes.status events."`
	// PortSwitch: it is on its way to the server that one of its public ports opens on (D438).
	PortSwitch *PortSwitch `json:"portSwitch,omitempty" doc:"The service is on its way to another server, on which this public port opens next (switch-port-server). Live: port.switch.updated events."`
}

// ResourceHA is a resource's place in a high-availability group.
type ResourceHA struct {
	Of    string `json:"of" doc:"The group's database."`
	Part  string `json:"part" enum:"database,member,voter,proxy,reader,volume"`
	Alias string `json:"alias,omitempty" doc:"The name its own containers answer to, where that is not its hostname."`
}

// AppliedDomain is a web domain of a service's applied configuration.
type AppliedDomain struct {
	Kind string `json:"kind" enum:"generated,custom"`
	Host string `json:"host" doc:"Hostname; a wildcard custom domain keeps its *. prefix."`
}

// appliedDomains is r's web domains, generated first (served at once) then
// custom (they may still wait for DNS), each in config order, without repeats.
func appliedDomains(r *domain.Resource) []AppliedDomain {
	if r == nil {
		return nil
	}
	var doms []AppliedDomain
	_ = remarshal(specOf(r).Config["domains"], &doms)
	var out []AppliedDomain
	seen := map[string]bool{}
	for _, kind := range []string{"generated", "custom"} {
		for _, d := range doms {
			if d.Kind == kind && d.Host != "" && !seen[d.Host] {
				seen[d.Host] = true
				out = append(out, d)
			}
		}
	}
	return out
}

// WireRef is a wire between two resources (a < b) and why it exists (D42:
// wires are derived from variable references and observed traffic, never drawn).
type WireRef struct {
	A        string       `json:"a"`
	B        string       `json:"b"`
	Sources  []string     `json:"sources" enum:"vars,traffic" doc:"Why the wire exists: variable references, observed traffic, or both."`
	Refs     []WireVarRef `json:"refs,omitempty" doc:"The variables that reference the other end."`
	LastSeen *time.Time   `json:"lastSeen,omitempty" doc:"Last traffic between the two; a traffic-only wire goes away net.wires.traffic_ttl after it."`
}

type StagedChange struct {
	ID           string `json:"id"`
	ResourceID   string `json:"resourceId"`
	ResourceName string `json:"resourceName"`
	Op           string `json:"op" enum:"create,update,delete"`
	Path         string `json:"path"`
	Before       any    `json:"before,omitempty"`
	After        any    `json:"after,omitempty"`
	Summary      string `json:"summary"`
	Impact       Impact `json:"impact" enum:"none,restart,deploy" doc:"What applying it needs (D74): none (applies at once), restart (new processes with the running image, no build) or deploy."`
	Partial      bool   `json:"partial,omitempty" doc:"With contents=false: before and after name what is in their files by digest only. get-changeset has them whole."`
}

// AuthorView names who made something, for every project member (no user list needed).
type AuthorView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Initials  string `json:"initials" doc:"One or two letters for an avatar."`
	Color     string `json:"color" doc:"Avatar colour, \"#rrggbb\", stable per user."`
	AvatarURL string `json:"avatarUrl,omitempty"`
}

// avatarColors are the avatar tints, picked by a hash of the user id.
var avatarColors = []string{"#0a84ff", "#30d158", "#ff9f0a", "#bf5af2", "#ff375f", "#64d2ff", "#ffd60a", "#5e5ce6"}

func authorView(id string, u *domain.User) *AuthorView {
	if id == "" {
		return nil
	}
	h := uint32(2166136261)
	for i := 0; i < len(id); i++ {
		h = (h ^ uint32(id[i])) * 16777619 // FNV-1a
	}
	a := &AuthorView{ID: id, Name: "Someone", Color: avatarColors[h%uint32(len(avatarColors))]}
	if u != nil {
		a.Name, a.AvatarURL = u.Name, u.AvatarURL
		if a.Name == "" {
			a.Name, _, _ = strings.Cut(u.Email, "@")
		}
	}
	for _, w := range strings.Fields(a.Name) {
		if r := []rune(w); len(r) > 0 && len([]rune(a.Initials)) < 2 {
			a.Initials += strings.ToUpper(string(r[0]))
		}
	}
	return a
}

type ChangesetView struct {
	ID            string                `json:"id"`
	EnvironmentID string                `json:"environmentId"`
	BaseRevision  int64                 `json:"baseRevision"`
	State         domain.ChangesetState `json:"state"`
	Message       string                `json:"message,omitempty"`
	AuthorID      string                `json:"authorId,omitempty"`
	Author        *AuthorView           `json:"author,omitempty"`
	UpdatedAt     time.Time             `json:"updatedAt"`
	Changes       []StagedChange        `json:"changes"`
	Diff          domain.DocumentDiff   `json:"diff" doc:"The raw document diff (what kild plan shows)."`
	Impact        Impact                `json:"impact" enum:"none,restart,deploy" doc:"The most any change needs (D74): the dashboard's Deploy turns into Restart for restart, Apply for none."`
}

type EnvironmentView struct {
	Environment  *domain.Environment `json:"environment"`
	Resources    []ResourceView      `json:"resources"`
	Wires        []WireRef           `json:"wires"`
	Limits       ViewLimits          `json:"limits"`
	VolumeGroups []VolumeGroupView   `json:"volumeGroups" doc:"Volume size groups (D48) with what their volumes use together."`
	SharedFiles  []SharedFileView    `json:"sharedFiles" doc:"Files mounted by several services (D24), by name."`
	Changeset    *ChangesetView      `json:"changeset"`
	InstantApply bool                `json:"instantApply" doc:"Changes you stage that need nothing (impact none) are applied at once (envs.changes.instant_apply; not on environments that need approval unless envs.changes.instant_skips_approval)."`
	OtherDrafts  []ChangesetView     `json:"otherDrafts" doc:"Other members' staged drafts in this environment (presence: who may soon deploy what)."`
	Seq          uint64              `json:"seq" doc:"Head seq of the event log when the snapshot was taken: subscribe to env.<id> from here."`

	// ConfigSchemas: once per kind, not per resource (D87): a schema is ~29 KB, and per resource it overflowed live frames.
	ConfigSchemas map[domain.ResourceKind]json.RawMessage `json:"configSchemas" doc:"The config JSON Schema (the Settings form) of each resource kind in the view, by kind. Resources and their live events don't carry it: look it up here by the resource's kind. A live resource.created of a kind missing here means: refetch the view."`
}

// ViewLimits are the limits the canvas enforces before the server would refuse.
type ViewLimits struct {
	ServiceVolumes int    `json:"serviceVolumes" doc:"Volumes one service can have attached (limits.service.volumes)."`
	ServiceFiles   int    `json:"serviceFiles" doc:"Files one service can have mounted (limits.service.files)."`
	FileMaxBytes   int    `json:"fileMaxBytes" doc:"Largest file mount, after rendering (limits.file.max_bytes)."`
	FileDefaultDir string `json:"fileDefaultDir" doc:"Folder new file mounts start in (ui.files.default_dir)."`
}

// DeploymentView is a deployment without its (large) snapshot, plus display fields.
type DeploymentView struct {
	domain.Deployment
	Title     string   `json:"title"`
	Deleted   []string `json:"deleted,omitempty" nullable:"false" doc:"What the same change deleted, by name. That stopped when the change was applied, before this deployment began to start."`
	CommitSha string   `json:"commitSha,omitempty"`
	RepoURL   string   `json:"repoUrl,omitempty"`
	Node      string   `json:"node,omitempty" doc:"The name of the machine it failed on (nodeId). While nodeId is empty this is the server's own name, and GET /v1/deployments/{id}/placement says where each replica is."`
	NodeID    string   `json:"nodeId,omitempty" doc:"The machine a failed or crashed one failed on: server for this server's own, else a node's id. Empty while it runs, and when it failed on several, in a cluster, or before Kild wrote that down."`
	// ContainerBackend is the container component instance that runs it ("agent:container" when the agent hosts it).
	ContainerBackend string `json:"containerBackend,omitempty"`
	TriggeredByName  string `json:"triggeredByName,omitempty" doc:"The name of the user who started it, as it was then (triggeredBy is their id)."`
	Architecture     string `json:"architecture,omitempty" doc:"The CPU architecture it was built for and runs on (amd64, arm64, riscv64); empty on deployments made before architectures could be chosen (they ran on the host's)."`
	Emulated         bool   `json:"emulated,omitempty" doc:"It runs under emulation (QEMU): its architecture is not the server's, so it runs several times slower (D91)."`
	// BuiltOn is missing for an image that was not built, and while only the server builds.
	BuiltOn *deploy.BuiltOn `json:"builtOn,omitempty" doc:"The machine that builds or built its image. Missing while only this server builds."`
}

// deploymentMeta is kept in the deployment snapshot next to the resource.
type deploymentMeta struct {
	Resource  *domain.Resource  `json:"resource,omitempty"`
	Title     string            `json:"title,omitempty"`
	Deleted   []string          `json:"deleted,omitempty"`
	CommitSha string            `json:"commitSha,omitempty"`
	RepoURL   string            `json:"repoUrl,omitempty"`
	Node      string            `json:"node,omitempty"`
	NodeName  string            `json:"nodeName,omitempty"`
	Bindings  map[string]string `json:"bindings,omitempty"`
	ByName    string            `json:"triggeredByName,omitempty"`
	Arch      string            `json:"architecture,omitempty"`
	Emulated  bool              `json:"emulated,omitempty"`
	BuiltOn   *deploy.BuiltOn   `json:"builtOn,omitempty"`
}

// thisHost names this server in deployment views.
var thisHost = func() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "this server"
	}
	return h
}()

func deploymentView(d *domain.Deployment) DeploymentView {
	var m deploymentMeta
	_ = json.Unmarshal(d.Snapshot, &m)
	v := DeploymentView{Deployment: *d, Title: m.Title, Deleted: m.Deleted, CommitSha: m.CommitSha, RepoURL: m.RepoURL, Node: m.NodeName, NodeID: m.Node, ContainerBackend: m.Bindings[deploy.KindContainer], TriggeredByName: m.ByName,
		Architecture: m.Arch, Emulated: m.Emulated}
	if v.Node == "" {
		v.Node = thisHost
	}
	if b := m.BuiltOn; b != nil {
		if d.State != domain.DeployBuilding { // it ended while it waited
			b.Wait = ""
		}
		if b.Node+b.Wait != "" {
			v.BuiltOn = b
		}
	}
	v.Snapshot, v.LeaseOwner, v.LeaseUntil = nil, "", nil
	if v.Title == "" {
		v.Title = fmt.Sprintf("Revision %d", d.Revision)
	}
	return v
}

// ---- resource spec (domain.Resource.Spec) ----

// resourceSpec is the P0 shape of Resource.Spec.
type resourceSpec struct {
	Source    *SourceView    `json:"source,omitempty"`
	Config    map[string]any `json:"config,omitempty"`
	URL       string         `json:"url,omitempty"`
	SizeBytes int64          `json:"sizeBytes,omitempty"` // volumes
}

func specOf(r *domain.Resource) resourceSpec {
	var s resourceSpec
	if len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s)
	}
	return s
}

var defaultIcon = domain.Icon{Kind: domain.IconLucide, Value: "box"}

// viewCtx is what resource views are built from, read once per request.
type viewCtx struct {
	envID    string
	head     int64 // revision number of doc
	doc      *domain.Document
	applied  *domain.Document // the head revision's document, also when doc is a draft (ResourceView.Applied)
	layout   map[string]domain.Position
	latest   map[string]*domain.Deployment
	serving  map[string]*domain.Deployment
	restart  func(resID string) bool                // restarting now (fake backend)
	routes   func(resID string) []deploy.RouteError // what its router can't serve (D78)
	ports    func(resID string) []deploy.RoutePort  // its public TCP/UDP ports' states (D98)
	switched func(resID string) *PortSwitch         // it goes to another server (D438)
	inline   int64                                  // file content up to this size comes with the view (ui.files.inline_max_bytes)
	defPort  int                                    // deploy.service.default_port: a service's PORT when it sets none

	hostDoc *domain.Document // doc that hosts was computed for
	hosts   map[string]string
	vres    *vars.Resolver      // for v.doc, built on first need
	vols    map[string]volUsage // measured volume usage (volume_usage.go)
}

// usage is a volume's usage as the view shows it.
func (v *viewCtx) usage(id string) volUsage {
	return volumeUsageIn(v.vols, v.applied, v.latest, v.doc, id)
}

// hostname is a resource's effective hostname in v.doc (computed once per doc).
func (v *viewCtx) hostname(id string) string {
	if v.hostDoc != v.doc || v.hosts == nil {
		v.hostDoc, v.hosts = v.doc, domain.EffectiveHostnames(v.doc)
	}
	return v.hosts[id]
}

// varRefs is the resources id references through its variables (D42: wires come from variable references).
func (v *viewCtx) varRefs(id string) []string {
	if v.vres == nil || v.vres.Doc() != v.doc {
		v.vres = vars.NewResolver(v.doc)
	}
	return v.vres.References(id)
}

func (v *viewCtx) resource(id string, r *domain.Resource) ResourceView {
	sp := specOf(r)
	out := ResourceView{
		ID: id, EnvironmentID: v.envID, Kind: r.Kind, Name: r.Name, Hostname: r.Hostname, Icon: r.Icon,
		Source: sp.Source, URL: sp.URL, References: v.varRefs(id), Config: sp.Config,
	}
	if out.Icon.Kind == "" {
		out.Icon = defaultIcon
	}
	if out.Hostname == "" {
		out.Hostname, out.HostnameAuto = v.hostname(id), true
	}
	out.InternalHost = out.Hostname + ".internal"
	if r.HA != nil {
		out.HA = &ResourceHA{Of: r.HA.Of, Part: r.HA.Part, Alias: r.HA.Alias}
	}
	if v.applied != nil {
		out.Applied = appliedDomains(v.applied.Resources[id])
	}
	if r.Kind == domain.KindService {
		out.HTTPPort = vars.HTTPPort(r, v.defPort)
	}
	if out.References == nil {
		out.References = []string{}
	}
	if p, ok := v.layout[id]; ok {
		out.Position = Position{X: p.X, Y: p.Y}
	}
	out.Volumes = make([]VolumeView, 0, len(r.Volumes))
	for _, va := range r.Volumes {
		if vr := v.doc.Resources[va.Volume]; vr != nil {
			u := v.usage(va.Volume)
			out.Volumes = append(out.Volumes, VolumeView{ID: va.Volume, Name: vr.Name, SizeBytes: volumeCapacity(v.doc, vr), MountPath: va.MountPath,
				UsedBytes: u.used, Usage: u.state, VolumeGroup: vr.VolumeGroup})
		}
	}
	if r.Kind == domain.KindVolume {
		u := v.usage(id)
		out.SizeBytes, out.UsedBytes, out.Usage, out.VolumeGroup = volumeCapacity(v.doc, r), u.used, u.state, r.VolumeGroup
	}
	if r.Kind == domain.KindVM { // its own disk; what of it is used is in GET /v1/vms/{id}
		out.HTTPPort, out.SizeBytes = vars.HTTPPort(r, v.defPort), int64(vmDisk(r))
	}
	out.Files = fileViews(v.doc, r, v.inline)
	out.DependsOn = r.DependsOn
	out.Bindings = r.Bindings
	out.Status = resourceStatus(v.latest[id], v.serving[id], v.restart != nil && v.restart(id))
	if out.Status != nil {
		out.Status.BlockedBy = blockedBy(v.latest[id], v.latest, v.serving)
	}
	if v.routes != nil {
		out.RouteErrors = v.routes(id)
	}
	if v.ports != nil {
		out.RoutePorts = v.ports(id)
	}
	if v.switched != nil {
		out.PortSwitch = v.switched(id)
	}
	return out
}

// resources lists the canvas nodes: volumes attached to a service are shown
// on that service (ResourceView.Volumes), not as nodes of their own.
func (v *viewCtx) resources() []ResourceView {
	attached := map[string]bool{}
	for _, r := range v.doc.Resources {
		for _, va := range r.Volumes {
			attached[va.Volume] = true
		}
	}
	out := make([]ResourceView, 0, len(v.doc.Resources))
	for id, r := range v.doc.Resources {
		if r.Kind == domain.KindVolume && attached[id] {
			continue
		}
		out = append(out, v.resource(id, r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// volumeSize is a volume's size: its config (the Settings form), or the older spec field.
func volumeSize(r *domain.Resource) int64 {
	sp := specOf(r)
	switch n := sp.Config["sizeBytes"].(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return sp.SizeBytes
}

// ---- changeset view ----

// changesetView turns a draft into review rows: one per resource for adds and
// removals, one per changed field (in UI paths) for edits.
func changesetView(cs *domain.Changeset, base, draft *domain.Document, diff domain.DocumentDiff, vc *viewCtx) *ChangesetView {
	out := &ChangesetView{ID: cs.ID, EnvironmentID: cs.EnvironmentID, BaseRevision: cs.BaseRevision, State: cs.State,
		Message: cs.Message, AuthorID: cs.AuthorID, UpdatedAt: cs.UpdatedAt, Changes: []StagedChange{}, Diff: diff}
	draftCtx := *vc
	draftCtx.doc = draft
	for _, rd := range diff.Resources {
		switch rd.Change {
		case domain.ResourceAdded:
			after := withVars(draftCtx.resource(rd.ID, draft.Resources[rd.ID]), draft.Resources[rd.ID])
			out.Changes = append(out.Changes, StagedChange{ID: rd.ID, ResourceID: rd.ID, ResourceName: rd.Name, Op: "create",
				After: after, Summary: fmt.Sprintf("Add %s “%s”", rd.Kind, rd.Name), Impact: ImpactDeploy})
		case domain.ResourceRemoved:
			baseCtx := *vc
			baseCtx.doc = base
			out.Changes = append(out.Changes, StagedChange{ID: rd.ID, ResourceID: rd.ID, ResourceName: rd.Name, Op: "delete",
				Before: withVars(baseCtx.resource(rd.ID, base.Resources[rd.ID]), base.Resources[rd.ID]), Summary: fmt.Sprintf("Delete “%s”", rd.Name), Impact: ImpactDeploy})
		case domain.ResourceChanged:
			bj, dj := jsonValue(base.Resources[rd.ID]), jsonValue(draft.Resources[rd.ID])
			seen := map[string]bool{}
			for _, f := range varFields(rd.Fields, bj, dj) {
				uiPath, prefix := uiPathOf(f.Path)
				if seen[prefix] {
					continue
				}
				seen[prefix] = true
				before, _ := atPointer(bj, prefix)
				after, _ := atPointer(dj, prefix)
				if strings.HasPrefix(uiPath, "variables.") {
					before, after = varValue(before), varValue(after)
				}
				out.Changes = append(out.Changes, StagedChange{ID: rd.ID + ":" + prefix, ResourceID: rd.ID, ResourceName: rd.Name,
					Op: "update", Path: uiPath, Before: before, After: after, Summary: summarize(uiPath, before, after), Impact: fieldImpact(base, draft, rd.ID, uiPath)})
			}
		}
	}
	out.Changes = append(out.Changes, groupChanges(base, draft)...)
	for _, c := range out.Changes {
		out.Impact = maxImpact(out.Impact, c.Impact)
	}
	return out
}

// varFields splits a change of the whole variables (or bindings) map (the
// first one added, the last removed) into one field per key, so each gets its
// own review row and the variables table can show it.
func varFields(fields []domain.FieldChange, base, draft any) []domain.FieldChange {
	out := make([]domain.FieldChange, 0, len(fields))
	for _, f := range fields {
		if f.Path != "/variables" && f.Path != "/bindings" {
			out = append(out, f)
			continue
		}
		b, _ := atPointer(base, f.Path)
		d, _ := atPointer(draft, f.Path)
		bm, _ := b.(map[string]any)
		dm, _ := d.(map[string]any)
		keys := map[string]bool{}
		for k := range bm {
			keys[k] = true
		}
		for k := range dm {
			keys[k] = true
		}
		esc := strings.NewReplacer("~", "~0", "/", "~1")
		for _, k := range sortedKeys(keys) {
			if !reflect.DeepEqual(bm[k], dm[k]) {
				out = append(out, domain.FieldChange{Path: f.Path + "/" + esc.Replace(k), Before: bm[k], After: dm[k]})
			}
		}
	}
	return out
}

// groupChanges are review rows for size groups, one per group; discard id ":/volumeGroups/<id>".
func groupChanges(base, draft *domain.Document) []StagedChange {
	var out []StagedChange
	ids := map[string]bool{}
	for id := range base.VolumeGroups {
		ids[id] = true
	}
	for id := range draft.VolumeGroups {
		ids[id] = true
	}
	for _, id := range sortedKeys(ids) {
		b, inBase := base.VolumeGroups[id]
		d, inDraft := draft.VolumeGroups[id]
		row := StagedChange{ID: ":/volumeGroups/" + id, Path: "volumeGroups." + id, Impact: ImpactDeploy} // sizes reach the driver when a mounting service deploys
		switch {
		case inBase && inDraft && b == d:
			continue
		case !inBase:
			row.Op, row.After, row.ResourceName = "create", d, d.Name
			row.Summary = fmt.Sprintf("Add size group “%s” (%s)", d.Name, helpers.HumanBytes(d.MaxBytes))
		case !inDraft:
			row.Op, row.Before, row.ResourceName = "delete", b, b.Name
			row.Summary = fmt.Sprintf("Delete size group “%s”", b.Name)
		default:
			row.Op, row.Before, row.After, row.ResourceName = "update", b, d, d.Name
			row.Summary = fmt.Sprintf("Change size group “%s”", d.Name)
			if b.Name != d.Name {
				row.Summary = fmt.Sprintf("Rename size group “%s” to “%s”", b.Name, d.Name)
			}
			if b.MaxBytes != d.MaxBytes {
				row.Summary += fmt.Sprintf(" · max %s → %s", helpers.HumanBytes(b.MaxBytes), helpers.HumanBytes(d.MaxBytes))
			}
		}
		out = append(out, row)
	}
	return out
}

// uiPathOf maps a JSON Pointer inside a resource to the dashboard's dotted
// path and the pointer prefix a change row covers.
func uiPathOf(ptr string) (uiPath, prefix string) {
	parts := strings.Split(strings.TrimPrefix(ptr, "/"), "/")
	for i, p := range parts {
		parts[i] = strings.NewReplacer("~1", "/", "~0", "~").Replace(p)
	}
	join := func(n int) string {
		esc := strings.NewReplacer("~", "~0", "/", "~1")
		var b strings.Builder
		for _, p := range parts[:n] {
			b.WriteString("/" + esc.Replace(p))
		}
		return b.String()
	}
	switch {
	case (parts[0] == "variables" || parts[0] == "bindings") && len(parts) >= 2:
		return parts[0] + "." + parts[1], join(2)
	case parts[0] == "spec" && len(parts) >= 3 && parts[1] == "config":
		return "config." + parts[2], join(3)
	case parts[0] == "spec" && len(parts) >= 2:
		return parts[1], join(2)
	default:
		return parts[0], join(1)
	}
}

func summarize(path string, before, after any) string {
	switch {
	case path == "name":
		return fmt.Sprintf("Rename to “%v”", after)
	case path == "hostname" && after == nil:
		return "Hostname back to auto (from the name)"
	case path == "hostname":
		return fmt.Sprintf("Change hostname to %v", after)
	case path == "icon":
		return "Change icon"
	case path == "source":
		return "Change source"
	case path == "volumes":
		return "Change attached volumes"
	case path == "volumeGroup" && after == nil:
		return "Leave its size group"
	case path == "volumeGroup":
		return "Join a size group"
	case path == "bindings.backend" && after == nil:
		return "Container backend back to the default"
	case path == "bindings.backend":
		return fmt.Sprintf("Run on container backend %v", after)
	case path == "bindings."+aspectDriver && after == nil:
		return "Volume driver back to the default"
	case path == "bindings."+aspectDriver:
		return fmt.Sprintf("Keep its volumes with volume driver %v", after)
	case path == "config.gpu":
		return gpuChange(after)
	case strings.HasPrefix(path, "variables."):
		k := strings.TrimPrefix(path, "variables.")
		switch {
		case after == nil:
			return "Remove variable " + k
		case before == nil:
			return "Add variable " + k
		}
		return "Change variable " + k
	case strings.HasPrefix(path, "config."):
		if after == nil {
			return "Reset " + strings.TrimPrefix(path, "config.")
		}
		return fmt.Sprintf("Set %s to %v", strings.TrimPrefix(path, "config."), after)
	}
	return "Change " + path
}

// resourceWithVars is a whole resource in a create or delete row: the review
// lists its variables too (sealed values masked, as in update rows).
type resourceWithVars struct {
	ResourceView
	Variables map[string]any `json:"variables,omitempty"`
}

func withVars(view ResourceView, r *domain.Resource) resourceWithVars {
	out := resourceWithVars{ResourceView: view}
	if r != nil && len(r.Variables) > 0 {
		out.Variables = make(map[string]any, len(r.Variables))
		for k, v := range r.Variables {
			out.Variables[k] = varValue(jsonValue(v))
		}
	}
	return out
}

func varValue(v any) any {
	if m, ok := v.(map[string]any); ok {
		if m["sealed"] == true {
			return "••••••"
		}
		return m["value"]
	}
	return v
}

func jsonValue(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

func atPointer(v any, ptr string) (any, bool) {
	if ptr == "" {
		return v, true
	}
	for _, p := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		p = strings.NewReplacer("~1", "/", "~0", "~").Replace(p)
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[p]; !ok {
			return nil, false
		}
	}
	return v, true
}

// restorePatch is a merge patch that sets the value at ptr back to base (null when absent).
func restorePatch(base any, ptr string) map[string]any {
	val, ok := atPointer(base, ptr)
	if !ok {
		val = nil
	}
	parts := strings.Split(strings.TrimPrefix(ptr, "/"), "/")
	out := val
	for i := len(parts) - 1; i >= 0; i-- {
		out = map[string]any{strings.NewReplacer("~1", "/", "~0", "~").Replace(parts[i]): out}
	}
	return out.(map[string]any)
}

// ---- reading an environment for the canvas ----

// withoutTexts is v with a digest in place of every file's content; partial turns true when there was one.
// A resource view has none already (viewCtx.inline).
func withoutTexts(v any, partial bool) (any, bool) {
	switch x := v.(type) {
	case resourceWithVars:
		return x, partial || slices.ContainsFunc(x.Files, func(f FileView) bool { return f.Digest != "" })
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i], partial = withoutTexts(x[i], partial)
		}
		return out, partial
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, y := range x {
			if t, ok := y.(string); ok && k == "content" && t != "" {
				out["digest"], partial = digestOf([]byte(t)), true
				continue
			}
			out[k], partial = withoutTexts(y, partial)
		}
		return out, partial
	}
	return v, partial
}

// withoutContents is what the canvas does without (D455): the text of files, and what exactly others have staged.
func (v *EnvironmentView) withoutContents() {
	if v.Changeset != nil {
		v.Changeset.Diff = domain.DocumentDiff{Resources: []domain.ResourceDiff{}} // the rows have the same values
		for i := range v.Changeset.Changes {
			c := &v.Changeset.Changes[i]
			c.Before, c.Partial = withoutTexts(c.Before, c.Partial)
			c.After, c.Partial = withoutTexts(c.After, c.Partial)
		}
	}
	for i := range v.OtherDrafts {
		d := &v.OtherDrafts[i]
		d.Diff = domain.DocumentDiff{Resources: []domain.ResourceDiff{}}
		for j := range d.Changes {
			d.Changes[j].Before, d.Changes[j].After = nil, nil
		}
	}
}

// loadView reads everything the canvas needs in one read snapshot:
// head document, layout, latest deployments and the caller's draft.
// Without contents, files come with their size only.
func (s *Server) loadView(ctx context.Context, p *auth.Principal, env *domain.Environment, contents bool) (*EnvironmentView, *viewCtx, error) {
	seq := s.bus.HeadSeq() // before the reads: events after it are newer than the snapshot
	var out *EnvironmentView
	var vc *viewCtx
	err := s.st.Read(ctx, func(ops store.Ops) error {
		head, err := ops.GetRevision(ctx, env.ID, 0)
		if err != nil {
			return err
		}
		layout, err := ops.Layout(ctx, env.ProjectID)
		if err != nil {
			return err
		}
		latest, err := ops.LatestDeployments(ctx, env.ID)
		if err != nil {
			return err
		}
		serving, err := ops.ServingDeployments(ctx, env.ID)
		if err != nil {
			return err
		}
		e := *env
		e.HeadRevision = head.Number
		vc = &viewCtx{envID: env.ID, head: head.Number, doc: head.Document, applied: head.Document, layout: layout, latest: latest, serving: serving, restart: s.deploy.Restarting, routes: s.deploy.RouteErrors, ports: s.deploy.RoutePorts, switched: s.switches.of, inline: s.inlineMax(), defPort: deploy.DefaultPort(s.cfg, env.ProjectID, env.ID),
			vols: s.volumeUsages(env.ID)}
		if !contents {
			vc.inline = -1
		}
		out = &EnvironmentView{Environment: &e, Seq: seq}
		var draft *domain.Document
		if out.Changeset, out.OtherDrafts, draft, err = s.draftViews(ctx, ops, p, env.ID, vc); err != nil {
			return err
		}
		// The canvas shows the caller's draft in place: staged adds and edits as they will be,
		// staged deletes still there (the changeset marks them). Other users' drafts stay theirs.
		shown := head.Document
		if draft != nil {
			shown = overlayDraft(head.Document, draft)
		}
		sc := *vc
		sc.doc = shown
		traffic, err := s.trafficRows(ctx, ops, env.ID, time.Now())
		if err != nil {
			return err
		}
		out.Resources, out.Wires = sc.resources(), wireViews(shown, traffic)
		out.ConfigSchemas = map[domain.ResourceKind]json.RawMessage{}
		for _, r := range shown.Resources { // shown keeps staged deletes, so every review row's kind is here too
			out.ConfigSchemas[r.Kind] = configSchemaFor(r.Kind)
		}
		out.Limits = s.viewLimits(env)
		out.VolumeGroups = volumeGroupViews(shown, func(id string) int64 { return vc.vols[id].used })
		out.SharedFiles = sharedFileViews(shown, vc.inline)
		return nil
	})
	if err == nil {
		s.measureGroups(ctx, env, vc.doc, out.VolumeGroups) // after the read: never call a component inside a store read
		out.InstantApply = s.instantApply(ctx, p, env)
		if !contents {
			out.withoutContents()
		}
	}
	return out, vc, err
}

// draftViews returns the caller's open changeset as review rows with its draft
// document (nils when nothing is staged), and every other member's non-empty
// draft. Queries: the drafts, their authors (one batch), and a base revision
// only for drafts not based on the head.
func (s *Server) draftViews(ctx context.Context, ops store.Ops, p *auth.Principal, envID string, vc *viewCtx) (mine *ChangesetView, others []ChangesetView, mineDoc *domain.Document, err error) {
	others = []ChangesetView{}
	drafts, err := ops.ListChangesets(ctx, envID, domain.ChangesetDraft)
	if err != nil {
		return nil, nil, nil, err
	}
	if drafts, err = iacWaiting(ctx, ops, envID, drafts); err != nil {
		return nil, nil, nil, err
	}
	var ids []string
	for _, cs := range drafts {
		if len(cs.Patches) > 0 && cs.AuthorID != "" {
			ids = append(ids, cs.Person())
		}
	}
	users := map[string]*domain.User{}
	if len(ids) > 0 {
		if users, err = ops.GetUsers(ctx, ids); err != nil {
			return nil, nil, nil, err
		}
	}
	bases := map[int64]*domain.Document{}
	for _, cs := range drafts {
		if len(cs.Patches) == 0 {
			continue
		}
		v, draft, err := s.changesetViewFrom(ctx, ops, cs, vc, bases)
		if err != nil || v == nil {
			if errors.Is(err, store.ErrInvalid) && cs.AuthorID != p.User.ID {
				continue // someone else's broken draft must not hide the canvas
			}
			if err != nil {
				return nil, nil, nil, err
			}
			continue
		}
		v.Author = authorView(cs.Person(), users[cs.Person()])
		if cs.AuthorID == p.User.ID {
			// Based on an older revision (someone applied, or an instant change of yours did, D74): show it
			// on top of the head, as applying it would; the review rows stay relative to its base.
			if b := bases[cs.BaseRevision]; b != nil && cs.BaseRevision != vc.head && vc.doc != nil {
				if rd, rerr := domain.Rebase(b, vc.doc, vc.head, cs.Patches); rerr == nil {
					draft = rd
				}
			}
			mine, mineDoc = v, draft
		} else {
			others = append(others, *v)
		}
	}
	return mine, others, mineDoc, nil
}

// overlayDraft is the draft with the head's resources it deletes put back.
func overlayDraft(head, draft *domain.Document) *domain.Document {
	out := *draft
	out.Resources = make(map[string]*domain.Resource, len(draft.Resources))
	for id, r := range head.Resources {
		out.Resources[id] = r
	}
	for id, r := range draft.Resources {
		out.Resources[id] = r
	}
	return &out
}

func (s *Server) changesetViewOf(ctx context.Context, ops store.Ops, cs *domain.Changeset, vc *viewCtx) (*ChangesetView, error) {
	v, _, err := s.changesetViewAndDraft(ctx, ops, cs, vc)
	return v, err
}

func (s *Server) changesetViewAndDraft(ctx context.Context, ops store.Ops, cs *domain.Changeset, vc *viewCtx) (*ChangesetView, *domain.Document, error) {
	v, draft, err := s.changesetViewFrom(ctx, ops, cs, vc, nil)
	if v != nil && err == nil {
		u, uerr := ops.GetUsers(ctx, []string{cs.Person()})
		if uerr != nil {
			return nil, nil, uerr
		}
		v.Author = authorView(cs.Person(), u[cs.Person()])
	}
	return v, draft, err
}

// changesetViewFrom builds a draft's view from the changeset in hand: the base
// is the head in vc when the draft is based on it, else read (once per base
// revision with a bases cache). Nil when the draft changes nothing.
func (s *Server) changesetViewFrom(ctx context.Context, ops store.Ops, cs *domain.Changeset, vc *viewCtx, bases map[int64]*domain.Document) (*ChangesetView, *domain.Document, error) {
	base := vc.doc
	if vc.doc == nil || cs.BaseRevision != vc.head {
		base = bases[cs.BaseRevision]
		if base == nil {
			rev, err := ops.GetRevision(ctx, cs.EnvironmentID, cs.BaseRevision)
			if err != nil {
				return nil, nil, err
			}
			base = rev.Document
			if bases != nil {
				bases[cs.BaseRevision] = base
			}
		}
	}
	draft, err := domain.ApplyPatches(base, cs.Patches)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: draft %s: %v", store.ErrInvalid, cs.ID, err)
	}
	diff := domain.Diff(base, draft)
	if len(diff.Resources) == 0 && len(diff.Fields) == 0 {
		return nil, nil, nil
	}
	return changesetView(cs, base, draft, diff, vc), draft, nil
}
