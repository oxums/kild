package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/sdk/go/sim"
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
}

func sessionView(p *auth.Principal) SessionView {
	v := SessionView{User: userView(p.User), SetupComplete: true, ExpiresAt: p.ExpiresAt()}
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
	UsedBytes   int64  `json:"usedBytes"`
	SizeBytes   int64  `json:"sizeBytes" doc:"Its own size, or its size group's max (shared with the group's other volumes)."`
	MountPath   string `json:"mountPath"`
	VolumeGroup string `json:"volumeGroup,omitempty" doc:"The size group it shares, if any."`
}

type StatusView struct {
	State        domain.DeploymentState `json:"state"`
	DeploymentID string                 `json:"deploymentId"`
	Message      string                 `json:"message,omitempty"`
	Since        time.Time              `json:"since"`
	// LastDeployFailed: the newest deployment failed or crashed while an older
	// one keeps serving; State and DeploymentID are the serving one's.
	LastDeployFailed   bool   `json:"lastDeployFailed"`
	FailedDeploymentID string `json:"failedDeploymentId,omitempty" doc:"The failed deployment, when lastDeployFailed."`
	// Restarting: the serving deployment's process is being restarted (same deployment, fresh process).
	Restarting bool `json:"restarting"`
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
	out.State, out.DeploymentID, out.Message, out.Since = d.State, d.ID, d.Message, d.UpdatedAt
	if out.LastDeployFailed {
		out.Message = "Latest deployment failed (" + or(latest.Message, string(latest.State)) + "); still serving the previous one"
	}
	if restarting && (d.State == domain.DeployActive || d.State == domain.DeploySleeping) {
		out.Restarting, out.Message = true, "Restarting"
	}
	return out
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
	InternalHost  string              `json:"internalHost"`
	Position      Position            `json:"position"`
	Volumes       []VolumeView        `json:"volumes" doc:"Attached volumes, in mount order."`
	Files         []FileView          `json:"files" doc:"Mounted single files (D24), in tab order."`
	UsedBytes     int64               `json:"usedBytes,omitempty" doc:"Volumes: space used."`
	SizeBytes     int64               `json:"sizeBytes,omitempty" doc:"Volumes: size, or the size group's max (shared)."`
	VolumeGroup   string              `json:"volumeGroup,omitempty" doc:"Volumes: the size group it shares (environment view volumeGroups)."`
	References    []string            `json:"references" doc:"Resources this one references through its variables (derived, read-only)."`
	Status        *StatusView         `json:"status,omitempty"`
	ConfigSchema  json.RawMessage     `json:"configSchema,omitempty"`
	Config        map[string]any      `json:"config,omitempty"`

	// DependsOn: what it waits for when it starts (core/gates); the canvas draws it as its own arrow.
	DependsOn []domain.Dependency `json:"dependsOn,omitempty"`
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
}

type EnvironmentView struct {
	Environment  *domain.Environment `json:"environment"`
	Resources    []ResourceView      `json:"resources"`
	Wires        []WireRef           `json:"wires"`
	Limits       ViewLimits          `json:"limits"`
	VolumeGroups []VolumeGroupView   `json:"volumeGroups" doc:"Volume size groups (D48) with what their volumes use together."`
	SharedFiles  []SharedFileView    `json:"sharedFiles" doc:"Files mounted by several services (D24), by name."`
	Changeset    *ChangesetView      `json:"changeset"`
	OtherDrafts  []ChangesetView     `json:"otherDrafts" doc:"Other members' staged drafts in this environment (presence: who may soon deploy what)."`
	Seq          uint64              `json:"seq" doc:"Head seq of the event log when the snapshot was taken: subscribe to env.<id> from here."`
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
	Title     string `json:"title"`
	CommitSha string `json:"commitSha,omitempty"`
	RepoURL   string `json:"repoUrl,omitempty"`
	Node      string `json:"node,omitempty" doc:"The server it runs on."`
	// ContainerBackend is the container component instance that runs it ("agent:container" when the agent hosts it).
	ContainerBackend string `json:"containerBackend,omitempty"`
}

// deploymentMeta is kept in the deployment snapshot next to the resource.
type deploymentMeta struct {
	Resource  *domain.Resource  `json:"resource,omitempty"`
	Title     string            `json:"title,omitempty"`
	CommitSha string            `json:"commitSha,omitempty"`
	RepoURL   string            `json:"repoUrl,omitempty"`
	Node      string            `json:"node,omitempty"`
	Bindings  map[string]string `json:"bindings,omitempty"`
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
	v := DeploymentView{Deployment: *d, Title: m.Title, CommitSha: m.CommitSha, RepoURL: m.RepoURL, Node: m.Node, ContainerBackend: m.Bindings["container"]}
	if v.Node == "" {
		v.Node = thisHost // shortcut: one node, so it ran here; record the node in the snapshot once placement exists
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
	envID   string
	head    int64 // revision number of doc
	doc     *domain.Document
	layout  map[string]domain.Position
	latest  map[string]*domain.Deployment
	serving map[string]*domain.Deployment
	restart func(resID string) bool // restarting now (fake backend)
	inline  int64                   // file content up to this size comes with the view (ui.files.inline_max_bytes)

	hostDoc *domain.Document // doc that hosts was computed for
	hosts   map[string]string
	vres    *vars.Resolver // for v.doc, built on first need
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
		ConfigSchema: configSchemaFor(r.Kind),
	}
	if out.Icon.Kind == "" {
		out.Icon = defaultIcon
	}
	if out.Hostname == "" {
		out.Hostname, out.HostnameAuto = v.hostname(id), true
	}
	out.InternalHost = out.Hostname + ".internal"
	if out.References == nil {
		out.References = []string{}
	}
	if p, ok := v.layout[id]; ok {
		out.Position = Position{X: p.X, Y: p.Y}
	}
	now := time.Now()
	out.Volumes = make([]VolumeView, 0, len(r.Volumes))
	for _, va := range r.Volumes {
		if vr := v.doc.Resources[va.Volume]; vr != nil {
			out.Volumes = append(out.Volumes, VolumeView{ID: va.Volume, Name: vr.Name, SizeBytes: volumeCapacity(v.doc, vr), MountPath: va.MountPath,
				UsedBytes: volumeUsage(v.doc, va.Volume, vr, now), VolumeGroup: vr.VolumeGroup})
		}
	}
	if r.Kind == domain.KindVolume {
		out.SizeBytes, out.UsedBytes, out.VolumeGroup = volumeCapacity(v.doc, r), volumeUsage(v.doc, id, r, now), r.VolumeGroup
	}
	out.Files = fileViews(v.doc, r, v.inline)
	out.DependsOn = r.DependsOn
	out.Status = resourceStatus(v.latest[id], v.serving[id], v.restart != nil && v.restart(id))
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

func volumeUsed(id string, size int64, t time.Time) int64 {
	if size <= 0 {
		return 0
	}
	return int64(float64(size) * (0.05 + 0.3*sim.Smooth(sim.Seed(id+"/disk"), t, 6*time.Hour)))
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
				After: after, Summary: fmt.Sprintf("Add %s “%s”", rd.Kind, rd.Name)})
		case domain.ResourceRemoved:
			baseCtx := *vc
			baseCtx.doc = base
			out.Changes = append(out.Changes, StagedChange{ID: rd.ID, ResourceID: rd.ID, ResourceName: rd.Name, Op: "delete",
				Before: withVars(baseCtx.resource(rd.ID, base.Resources[rd.ID]), base.Resources[rd.ID]), Summary: fmt.Sprintf("Delete “%s”", rd.Name)})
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
					Op: "update", Path: uiPath, Before: before, After: after, Summary: summarize(uiPath, before, after)})
			}
		}
	}
	out.Changes = append(out.Changes, groupChanges(base, draft)...)
	return out
}

// varFields splits a change of the whole variables map (the first variable
// added, the last removed) into one field per variable, so each gets its own
// review row and the variables table can show it.
func varFields(fields []domain.FieldChange, base, draft any) []domain.FieldChange {
	out := make([]domain.FieldChange, 0, len(fields))
	for _, f := range fields {
		if f.Path != "/variables" {
			out = append(out, f)
			continue
		}
		b, _ := atPointer(base, "/variables")
		d, _ := atPointer(draft, "/variables")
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
				out = append(out, domain.FieldChange{Path: "/variables/" + esc.Replace(k), Before: bm[k], After: dm[k]})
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
		row := StagedChange{ID: ":/volumeGroups/" + id, Path: "volumeGroups." + id}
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
	case parts[0] == "variables" && len(parts) >= 2:
		return "variables." + parts[1], join(2)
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

// loadView reads everything the canvas needs in one read snapshot:
// head document, layout, latest deployments and the caller's draft.
func (s *Server) loadView(ctx context.Context, p *auth.Principal, env *domain.Environment) (*EnvironmentView, *viewCtx, error) {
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
		vc = &viewCtx{envID: env.ID, head: head.Number, doc: head.Document, layout: layout, latest: latest, serving: serving, restart: s.deploy.Restarting, inline: s.inlineMax()}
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
		out.Limits = s.viewLimits(env)
		out.VolumeGroups = volumeGroupViews(shown, time.Now())
		out.SharedFiles = sharedFileViews(shown, vc.inline)
		return nil
	})
	if err == nil {
		s.measureGroups(ctx, env, vc.doc, out.VolumeGroups) // after the read: never call a component inside a store read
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
	var ids []string
	for _, cs := range drafts {
		if len(cs.Patches) > 0 && cs.AuthorID != "" {
			ids = append(ids, cs.AuthorID)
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
		v.Author = authorView(cs.AuthorID, users[cs.AuthorID])
		if cs.AuthorID == p.User.ID {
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
		u, uerr := ops.GetUsers(ctx, []string{cs.AuthorID})
		if uerr != nil {
			return nil, nil, uerr
		}
		v.Author = authorView(cs.AuthorID, u[cs.AuthorID])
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
