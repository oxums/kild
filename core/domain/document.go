package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	stdmaps "maps" // maps is a helper below
	"reflect"
	"slices"
	"sort"
	"strings"
)

// DocumentSchemaVersion is the version this binary writes. ParseDocument
// upgrades older documents to it.
const DocumentSchemaVersion = 1

type ResourceKind string

const (
	KindService  ResourceKind = "service"
	KindFunction ResourceKind = "function"
	KindDatabase ResourceKind = "database"
	KindBucket   ResourceKind = "bucket"
	KindVolume   ResourceKind = "volume"
	KindSandbox  ResourceKind = "sandbox"
	KindCron     ResourceKind = "cron"
	KindQueue    ResourceKind = "queue" // P3b queues (D207)
)

// KindStatic is a static site (P3b, D208): files served by kild static-serve, no container.
const KindStatic ResourceKind = "static"

// KindKV is a key-value store (P3b, D207, D271): keys kept by a kv/* store, reached through the data API.
const KindKV ResourceKind = "kv"

// KindVM is a virtual machine made from a system image, with a disk of its own (P4, D368).
const KindVM ResourceKind = "vm"

var ResourceKinds = []ResourceKind{KindService, KindFunction, KindDatabase, KindBucket, KindVolume, KindSandbox, KindCron, KindStatic, KindQueue, KindKV, KindVM}

type IconKind string

const (
	IconEmoji  IconKind = "emoji"
	IconLucide IconKind = "lucide"
	IconSvgl   IconKind = "svgl"
	IconUpload IconKind = "upload" // Value is an uploaded asset id
)

type Icon struct {
	Kind  IconKind `json:"kind,omitempty"`
	Value string   `json:"value,omitempty"`
	// Color tints a Lucide glyph and overrides the brand colour of any icon
	// (wires use it): "#rrggbb", or empty for the icon's own colour.
	Color string `json:"color,omitempty" pattern:"^#[0-9a-fA-F]{6}$"`
}

// IsHexColor reports whether s is "#rrggbb".
func IsHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		if hex := c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'; !hex {
			return false
		}
	}
	return true
}

// Valid reports whether the icon is empty or has a known kind and a value,
// with an optional #rrggbb colour.
func (i Icon) Valid() bool { return i.valid() }

func (i Icon) valid() bool {
	if i.Color != "" && !IsHexColor(i.Color) {
		return false
	}
	switch i.Kind {
	case "":
		return i.Value == "" && i.Color == ""
	case IconEmoji, IconLucide, IconSvgl, IconUpload:
		return i.Value != ""
	}
	return false
}

// BindingAspects are the keys a binding map may use (docs/03-architecture.md).
var BindingAspects = []string{"backend", "builder", "buildCache", "ingress", "egress", "runner", "storage", "volumeDriver", "source", "architecture"}

type VariableScope string

const (
	VarBoth  VariableScope = "" // default: build and run time
	VarBuild VariableScope = "build"
	VarRun   VariableScope = "run"
)

// Variable is a value with optional ${{ }} references. Secret values are never
// in the document: SecretRef points into the secret store.
type Variable struct {
	Value     string        `json:"value,omitempty"`
	SecretRef string        `json:"secretRef,omitempty"`
	Sealed    bool          `json:"sealed,omitempty"`
	Scope     VariableScope `json:"scope,omitempty"`
	// Rotation is a sealed value's rotation settings and last rotation (D205, rotation.go).
	Rotation *VariableRotation `json:"rotation,omitempty"`
}

type VolumeAttachment struct {
	Volume    string `json:"volume"` // resource id of a volume resource
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

// VolumeGroup is a size group (D48): a shared quota for the volumes that join it.
// Member volumes have no size of their own; together they use up to MaxBytes.
type VolumeGroup struct {
	Name     string `json:"name"`
	MaxBytes int64  `json:"maxBytes"`
}

// Resource is one entry of an environment document, keyed by its stable id.
// Canvas positions are not here: they live in the project layout.
type Resource struct {
	Kind            ResourceKind        `json:"kind"`
	Name            string              `json:"name"`               // display name, e.g. "Web app"
	Hostname        string              `json:"hostname,omitempty"` // DNS label, unique per environment: <hostname>.internal (see HostnameFor)
	Icon            Icon                `json:"icon,omitzero"`
	Group           string              `json:"group,omitempty"`    // canvas label; no behaviour
	Bindings        map[string]string   `json:"bindings,omitempty"` // aspect → component instance id; unset = inherited
	Variables       map[string]Variable `json:"variables,omitempty"`
	SharedVariables []string            `json:"sharedVariables,omitempty"` // keys of attached shared variables
	Volumes         []VolumeAttachment  `json:"volumes,omitempty"`
	VolumeGroup     string              `json:"volumeGroup,omitempty"` // volumes: the size group it shares (D48); its own size is then ignored
	Spec            json.RawMessage     `json:"spec,omitempty"`        // kind-specific (source, start command, limits…)
	Files           []FileMount         `json:"files,omitempty"`       // single files mounted into the service (D24), in tab order
	DependsOn       []Dependency        `json:"dependsOn,omitempty"`   // start order (Compose depends_on); core/gates waits on it
	HA              *HAPart             `json:"ha,omitempty"`          // its part in a Postgres high-availability group (ha.go, D360); only core/pgha writes it
}

// Dependency conditions (Compose's depends_on: service_started, service_healthy,
// service_completed_successfully).
const (
	DependStarted   = "started"   // the dependency has a running deployment
	DependHealthy   = "healthy"   // the dependency passed its health check (Active)
	DependCompleted = "completed" // a one-shot dependency (task, cron) finished successfully
)

// Dependency is one entry of Resource.DependsOn.
type Dependency struct {
	Service   string `json:"service" doc:"Resource id of the dependency."`
	Condition string `json:"condition,omitempty" enum:"started,healthy,completed," doc:"What it must reach first. Empty: healthy."`
}

// FileMount is one single file mounted into a service at Path (D24). Its
// content comes from Kild, never from a host path: typed or uploaded
// (Content), a variable of the service (Variable), or a shared file of the
// environment (Shared). Exactly one source is set.
type FileMount struct {
	ID       string `json:"id"`                 // stable within the resource ("file_…")
	Path     string `json:"path"`               // absolute path inside the workload
	Content  string `json:"content,omitempty"`  // text, or base64 when Encoding is "base64"; sealed ciphertext when Sealed
	Encoding string `json:"encoding,omitempty"` // "" (UTF-8 text) or "base64" (uploaded binary; never templated)
	Sealed   bool   `json:"sealed,omitempty"`   // Content is encrypted at rest (a secret file)
	Variable string `json:"variable,omitempty"` // content is this variable's resolved value
	Shared   string `json:"shared,omitempty"`   // content is this shared file (Document.SharedFiles key)
	Template *bool  `json:"template,omitempty"` // fill ${{ … }} references; nil = on for text
	Mode     uint32 `json:"mode,omitempty"`     // permission bits; 0 = 0444
	// P2b live reload (docs/17 "File mounts"): what a content change does.
	// "" or "redeploy": a new deployment. "signal": rewrite the file in place
	// and send ReloadSignal to the main process. "command": rewrite it and
	// run ReloadCommand in the workload. Falls back to redeploy where the
	// container backend cannot rewrite files (capabilities.live_file_reload).
	OnChange      string `json:"onChange,omitempty"`
	ReloadSignal  string `json:"reloadSignal,omitempty"`  // e.g. SIGHUP (default)
	ReloadCommand string `json:"reloadCommand,omitempty"` // e.g. nginx -s reload (run with /bin/sh -c)
}

// SharedFile is a file kept at environment level and mounted into several
// services, each at its own path (FileMount.Shared). Editing it stages a
// change for every service that mounts it.
type SharedFile struct {
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	Sealed   bool   `json:"sealed,omitempty"`
	Template *bool  `json:"template,omitempty"`
}

// Document is an environment's desired state.
type Document struct {
	SchemaVersion   int                    `json:"schemaVersion"`
	Resources       map[string]*Resource   `json:"resources"`
	SharedVariables map[string]Variable    `json:"sharedVariables,omitempty"`
	Bindings        map[string]string      `json:"bindings,omitempty"`     // environment-level bindings
	VolumeGroups    map[string]VolumeGroup `json:"volumeGroups,omitempty"` // size groups by id (D48)
	SharedFiles     map[string]SharedFile  `json:"sharedFiles,omitempty"`  // files mounted by several services, by name (D24)
}

func NewDocument() *Document {
	return &Document{SchemaVersion: DocumentSchemaVersion, Resources: map[string]*Resource{}}
}

// ParseDocument decodes a stored document and upgrades it to DocumentSchemaVersion.
func ParseDocument(raw []byte) (*Document, error) {
	var probe struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("document: %w", err)
	}
	if probe.SchemaVersion > DocumentSchemaVersion {
		return nil, fmt.Errorf("document: schema version %d is newer than this binary (%d)", probe.SchemaVersion, DocumentSchemaVersion)
	}
	// Upgrades go here, one step per version: if v == 1 { raw = upgrade1to2(raw) } …
	d := NewDocument()
	if err := json.Unmarshal(raw, d); err != nil {
		return nil, fmt.Errorf("document: %w", err)
	}
	d.SchemaVersion = DocumentSchemaVersion
	if d.Resources == nil {
		d.Resources = map[string]*Resource{}
	}
	return d, nil
}

// Clone returns a deep copy.
func (d *Document) Clone() *Document {
	raw, _ := json.Marshal(d)
	c, err := ParseDocument(raw)
	if err != nil {
		panic(err) // a document that marshals always parses
	}
	return c
}

// TokenGeneration is the one of a resource's tokens: of a key-value store, a
// queue, or a service or function with workflows. "Rotate tokens" raises it, and
// tokens of any other one are refused.
func (r *Resource) TokenGeneration() int64 {
	var s struct {
		Config struct {
			TokenGeneration int64 `json:"tokenGeneration"`
		} `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &s)
	return s.Config.TokenGeneration
}

// KeepTokens raises each token generation of d that is lower than the one the
// same resource has in was: with that one, tokens that somebody revoked would be
// valid again. Unsigned, so that rotating goes on after the highest number.
func (d *Document) KeepTokens(was *Document) {
	for id, old := range was.Resources {
		r := d.Resources[id]
		if r == nil || old == nil || bytes.Equal(r.Spec, old.Spec) {
			continue
		}
		if g := old.TokenGeneration(); uint64(g) > uint64(r.TokenGeneration()) { //nolint:gosec // on purpose, see above
			next := *r // another document may have this one too
			next.setConfig(map[string]any{"tokenGeneration": g})
			d.Resources[id] = &next
		}
	}
}

// Validate checks what every revision must satisfy.
func (d *Document) Validate() error {
	var errs []error
	names := map[string]string{}
	hostnames := map[string]string{}
	attachedTo := map[string]string{} // volume → the resource it is attached to (single writer)
	// Ids are in order of time: of two that clash the newer one is wrong.
	for _, id := range slices.Sorted(stdmaps.Keys(d.Resources)) {
		r := d.Resources[id]
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("resource %s: "+format, append([]any{id}, a...)...))
		}
		if r == nil {
			bad("is null")
			continue
		}
		if !strings.HasPrefix(id, PrefixResource+"_") {
			bad("id must start with %s_", PrefixResource)
		}
		if !slices.Contains(ResourceKinds, r.Kind) {
			bad("unknown kind %q", r.Kind)
		}
		if strings.TrimSpace(r.Name) == "" {
			bad("name is empty")
		} else if other, dup := names[strings.ToLower(r.Name)]; dup {
			bad("name %q is also used by %s", r.Name, other)
		} else {
			names[strings.ToLower(r.Name)] = id
		}
		if !r.Icon.valid() {
			bad("invalid icon (kind emoji, lucide, svgl or upload with a value; color \"#rrggbb\")")
		}
		if r.Hostname != "" {
			if !IsDNSLabel(r.Hostname) {
				bad("hostname %q must be a DNS label: 1-63 lowercase letters, digits or '-', not starting or ending with '-'", r.Hostname)
			} else if other, dup := hostnames[r.Hostname]; dup {
				bad("hostname %q is also used by %s", r.Hostname, other)
			} else {
				hostnames[r.Hostname] = id
			}
		}
		if h := r.HA; h != nil && h.Alias != "" {
			if other, dup := hostnames[h.Alias]; dup && other != id {
				bad("hostname %q is also used by %s", h.Alias, other)
			}
			hostnames[h.Alias] = id
		}
		for aspect := range r.Bindings {
			if !slices.Contains(BindingAspects, aspect) {
				bad("unknown binding aspect %q", aspect)
			}
		}
		for k, v := range r.Variables {
			if strings.HasPrefix(k, "KILD_") {
				bad("variable %s: the KILD_ prefix is reserved", k)
			}
			if v.Scope != VarBoth && v.Scope != VarBuild && v.Scope != VarRun {
				bad("variable %s: unknown scope %q", k, v.Scope)
			}
		}
		for _, key := range r.SharedVariables {
			if _, ok := d.SharedVariables[key]; !ok {
				bad("shared variable %s does not exist", key)
			}
		}
		mounts := map[string]bool{}
		for _, va := range r.Volumes {
			if v, ok := d.Resources[va.Volume]; !ok || v == nil || v.Kind != KindVolume {
				bad("volume %s is not a volume resource", va.Volume)
			}
			if !strings.HasPrefix(va.MountPath, "/") {
				bad("volume %s: mount path must be absolute", va.Volume)
			}
			if mounts[va.MountPath] {
				bad("mount path %s is used twice", va.MountPath)
			}
			mounts[va.MountPath] = true
			if other, dup := attachedTo[va.Volume]; dup && other != id {
				bad("volume %s is also attached to %s", va.Volume, other)
			} else if dup {
				bad("volume %s is attached twice", va.Volume)
			}
			attachedTo[va.Volume] = id
		}
		if r.Kind == KindVM { // a whole system, not a process Kild starts
			if len(r.Variables) > 0 || len(r.SharedVariables) > 0 {
				bad("a virtual machine takes no variables: nothing inside it would read them. Remove them, and write what it needs in its cloud-init or on its console")
			}
			if len(r.Volumes) > 0 {
				bad("a virtual machine has a disk of its own and mounts no volumes. Detach them, and make its disk larger instead (Settings → Resources)")
			}
		}
		if r.VolumeGroup != "" {
			if r.Kind != KindVolume {
				bad("only volumes can join a size group")
			} else if _, ok := d.VolumeGroups[r.VolumeGroup]; !ok {
				bad("size group %s does not exist (discard the change that adds this volume to it, or create the group)", r.VolumeGroup)
			}
		}
	}
	groupNames := map[string]string{}
	for id, g := range d.VolumeGroups {
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("size group %s: "+format, append([]any{id}, a...)...))
		}
		if !strings.HasPrefix(id, PrefixVolumeGroup+"_") {
			bad("id must start with %s_", PrefixVolumeGroup)
		}
		if strings.TrimSpace(g.Name) == "" {
			bad("name is empty")
		} else if other, dup := groupNames[strings.ToLower(g.Name)]; dup {
			bad("name %q is also used by %s", g.Name, other)
		} else {
			groupNames[strings.ToLower(g.Name)] = id
		}
		if g.MaxBytes <= 0 {
			bad("max size must be positive")
		}
	}
	for aspect := range d.Bindings {
		if !slices.Contains(BindingAspects, aspect) {
			errs = append(errs, fmt.Errorf("unknown binding aspect %q", aspect))
		}
	}
	errs = append(errs, d.validateDependsOn()...)
	return errors.Join(errs...)
}

// validateDependsOn checks dependsOn targets and rejects cycles (Compose
// refuses them too), naming the cycle so it can be broken.
func (d *Document) validateDependsOn() []error {
	var errs []error
	for id, r := range d.Resources {
		if r == nil {
			continue
		}
		seen := map[string]bool{}
		for _, dep := range r.DependsOn {
			switch t := d.Resources[dep.Service]; {
			case dep.Service == id:
				errs = append(errs, fmt.Errorf("resource %s: depends on itself; remove that dependency", id))
			case t == nil:
				errs = append(errs, fmt.Errorf("resource %s: depends on %s, which is not in this environment; remove the dependency or add the service", id, dep.Service))
			case t.Kind == KindVolume || t.Kind == KindBucket:
				errs = append(errs, fmt.Errorf("resource %s: depends on %s, a %s; only services, databases, functions and crons can be waited for", id, t.Name, t.Kind))
			case seen[dep.Service]:
				errs = append(errs, fmt.Errorf("resource %s: depends on %s twice", id, t.Name))
			}
			seen[dep.Service] = true
			if !slices.Contains([]string{"", DependStarted, DependHealthy, DependCompleted}, dep.Condition) {
				errs = append(errs, fmt.Errorf("resource %s: dependency condition %q is not started, healthy or completed", id, dep.Condition))
			}
		}
	}
	if cycle := DependencyCycle(d); len(cycle) > 0 {
		names := make([]string, len(cycle))
		for i, id := range cycle {
			names[i] = d.Resources[id].Name
		}
		errs = append(errs, fmt.Errorf("service dependencies form a cycle (%s), so none of them could start first; remove one of these dependencies", strings.Join(names, " → ")))
	}
	return errs
}

// DependencyCycle returns one dependsOn cycle as resource ids (first id
// repeated at the end), or nil. Deterministic: resources in id order.
func DependencyCycle(d *Document) []string {
	ids := make([]string, 0, len(d.Resources))
	for id := range d.Resources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	state := map[string]int{} // 0 new, 1 on the stack, 2 done
	var stack []string
	var visit func(id string) []string
	visit = func(id string) []string {
		state[id] = 1
		stack = append(stack, id)
		if r := d.Resources[id]; r != nil {
			for _, dep := range r.DependsOn {
				if d.Resources[dep.Service] == nil {
					continue
				}
				switch state[dep.Service] {
				case 1:
					i := slices.Index(stack, dep.Service)
					return append(slices.Clone(stack[i:]), dep.Service)
				case 0:
					if c := visit(dep.Service); c != nil {
						return c
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = 2
		return nil
	}
	for _, id := range ids {
		if state[id] == 0 {
			if c := visit(id); c != nil {
				return c
			}
		}
	}
	return nil
}

// ---- patches ----

type PatchOp string

const (
	PatchPut    PatchOp = "put"    // Value is the whole resource; creates or replaces
	PatchUpdate PatchOp = "update" // Value is an RFC 7386 merge patch
	PatchDelete PatchOp = "delete"
)

// Patch changes one resource, or the document-level fields when ResourceID is
// empty (only PatchUpdate is valid there).
type Patch struct {
	ResourceID string          `json:"resourceId,omitempty"`
	Op         PatchOp         `json:"op"`
	Value      json.RawMessage `json:"value,omitempty"`
}

// Conflict is one place where a patch and a newer revision disagree.
type Conflict struct {
	ResourceID string `json:"resourceId,omitempty"`
	Path       string `json:"path"` // JSON Pointer inside the resource; "" = the whole resource
	Base       any    `json:"base"` // value at the changeset's base revision
	Head       any    `json:"head"` // value at the current head
	Mine       any    `json:"mine"` // value the changeset wants
}

// ConflictError is returned when a changeset cannot be replayed onto a newer head.
type ConflictError struct {
	Head      int64      `json:"head"`
	Conflicts []Conflict `json:"conflicts"`
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("changeset conflicts with revision %d in %d place(s)", e.Head, len(e.Conflicts))
}

// ApplyPatches returns a copy of doc with patches applied in order.
func ApplyPatches(doc *Document, patches []Patch) (*Document, error) {
	out := doc.Clone()
	for _, p := range patches {
		if err := applyOne(out, p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func applyOne(doc *Document, p Patch) error {
	if p.ResourceID == "" {
		if p.Op != PatchUpdate {
			return fmt.Errorf("patch: document-level patches must be updates")
		}
		m := docFields(doc)
		var patch any
		if err := json.Unmarshal(p.Value, &patch); err != nil {
			return fmt.Errorf("patch: %w", err)
		}
		nd, err := fromJSONValue[Document](MergePatch(m, patch))
		if err != nil {
			return fmt.Errorf("patch: document fields: %w", err)
		}
		doc.SharedVariables, doc.Bindings, doc.VolumeGroups = nd.SharedVariables, nd.Bindings, nd.VolumeGroups
		return nil
	}
	cur := doc.Resources[p.ResourceID]
	switch p.Op {
	case PatchPut:
		r, err := decodeStrict[Resource](p.Value)
		if err != nil {
			return fmt.Errorf("patch %s: %w", p.ResourceID, err)
		}
		doc.Resources[p.ResourceID] = r
	case PatchUpdate:
		if cur == nil {
			return fmt.Errorf("patch %s: resource does not exist", p.ResourceID)
		}
		var patch any
		if err := json.Unmarshal(p.Value, &patch); err != nil {
			return fmt.Errorf("patch %s: %w", p.ResourceID, err)
		}
		r, err := fromJSONValue[Resource](MergePatch(toJSONValue(cur), patch))
		if err != nil {
			return fmt.Errorf("patch %s: %w", p.ResourceID, err)
		}
		doc.Resources[p.ResourceID] = r
	case PatchDelete:
		if cur == nil {
			return fmt.Errorf("patch %s: resource does not exist", p.ResourceID)
		}
		delete(doc.Resources, p.ResourceID)
	default:
		return fmt.Errorf("patch %s: unknown op %q", p.ResourceID, p.Op)
	}
	return nil
}

// Rebase replays patches written against base onto head. A patch conflicts
// when it touches a value that changed between base and head to something
// other than what the patch wants; otherwise the newer head wins for every
// value the patch does not touch. head is the revision number for the error.
func Rebase(base, head *Document, headNumber int64, patches []Patch) (*Document, error) {
	var conflicts []Conflict
	for _, p := range patches {
		conflicts = append(conflicts, patchConflicts(base, head, p)...)
	}
	if len(conflicts) > 0 {
		return nil, &ConflictError{Head: headNumber, Conflicts: conflicts}
	}
	out := head.Clone()
	for _, p := range patches {
		if p.Op == PatchDelete && out.Resources[p.ResourceID] == nil {
			continue // someone else deleted it too
		}
		if err := applyOne(out, p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// RebasePatches moves patches written against base onto head: it replays
// them (Rebase) and returns them as canonical patches against head, so a
// draft can take head as its new base. A clash returns *ConflictError.
func RebasePatches(base, head *Document, headNumber int64, patches []Patch) ([]Patch, error) {
	doc, err := Rebase(base, head, headNumber, patches)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id := range head.Resources {
		ids = append(ids, id)
	}
	for id := range doc.Resources {
		if head.Resources[id] == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := []Patch{}
	if p, ok := canonicalPatch(head, doc, ""); ok {
		out = append(out, p)
	}
	for _, id := range ids {
		if p, ok := canonicalPatch(head, doc, id); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func patchConflicts(base, head *Document, p Patch) []Conflict {
	var b, h any
	if p.ResourceID == "" {
		b, h = docFields(base), docFields(head)
	} else {
		if r := base.Resources[p.ResourceID]; r != nil {
			b = toJSONValue(r)
		}
		if r := head.Resources[p.ResourceID]; r != nil {
			h = toJSONValue(r)
		}
	}
	whole := func(mine any) []Conflict {
		return []Conflict{{ResourceID: p.ResourceID, Base: b, Head: h, Mine: mine}}
	}
	var mine any
	_ = json.Unmarshal(p.Value, &mine)
	switch p.Op {
	case PatchPut:
		if !reflect.DeepEqual(b, h) && !reflect.DeepEqual(h, mine) {
			return whole(mine)
		}
	case PatchDelete:
		if h != nil && !reflect.DeepEqual(b, h) {
			return whole(nil)
		}
	case PatchUpdate:
		if h == nil {
			return whole(mine) // deleted since the base
		}
		var out []Conflict
		walkLeaves(mine, nil, func(path []string, want any) {
			bv, _ := getPath(b, path)
			hv, _ := getPath(h, path)
			if !reflect.DeepEqual(bv, hv) && !reflect.DeepEqual(hv, want) {
				out = append(out, Conflict{ResourceID: p.ResourceID, Path: pointer(path), Base: bv, Head: hv, Mine: want})
			}
		})
		return out
	}
	return nil
}

// ComposePatch adds p to a changeset's patches and returns the new list, with
// at most one canonical patch per resource relative to base: a resource that
// is new becomes a put, a change becomes a minimal merge patch, a change that
// was undone disappears. This keeps review lists and conflict checks precise.
func ComposePatch(base *Document, patches []Patch, p Patch) ([]Patch, error) {
	draft, err := ApplyPatches(base, patches)
	if err != nil {
		return nil, err
	}
	if err := applyOne(draft, p); err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(slices.Clone(patches), func(q Patch) bool { return q.ResourceID == p.ResourceID })
	if c, ok := canonicalPatch(base, draft, p.ResourceID); ok {
		out = append(out, c)
	}
	return out, nil
}

// DiscardPatch removes the patch for resourceID ("" = document fields).
func DiscardPatch(patches []Patch, resourceID string) []Patch {
	return slices.DeleteFunc(slices.Clone(patches), func(q Patch) bool { return q.ResourceID == resourceID })
}

// PatchesBetween returns the canonical patches that turn a into b: what
// "sync two environments" and "stage this import" need.
func PatchesBetween(a, b *Document) []Patch {
	ids := map[string]bool{}
	for id := range a.Resources {
		ids[id] = true
	}
	for id := range b.Resources {
		ids[id] = true
	}
	keys := make([]string, 0, len(ids)+1)
	keys = append(keys, "")
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	var out []Patch
	for _, id := range keys {
		if p, ok := canonicalPatch(a, b, id); ok {
			out = append(out, p)
		}
	}
	return out
}

func canonicalPatch(base, draft *Document, id string) (Patch, bool) {
	if id == "" {
		mp := CreateMergePatch(docFields(base), docFields(draft))
		if m, ok := mp.(map[string]any); ok && len(m) == 0 {
			return Patch{}, false
		}
		raw, _ := json.Marshal(mp)
		return Patch{Op: PatchUpdate, Value: raw}, true
	}
	b, d := base.Resources[id], draft.Resources[id]
	switch {
	case b == nil && d == nil:
		return Patch{}, false
	case b == nil:
		raw, _ := json.Marshal(d)
		return Patch{ResourceID: id, Op: PatchPut, Value: raw}, true
	case d == nil:
		return Patch{ResourceID: id, Op: PatchDelete}, true
	}
	mp := CreateMergePatch(toJSONValue(b), toJSONValue(d))
	if m, ok := mp.(map[string]any); ok && len(m) == 0 {
		return Patch{}, false
	}
	raw, _ := json.Marshal(mp)
	return Patch{ResourceID: id, Op: PatchUpdate, Value: raw}, true
}

// ---- diff ----

type FieldChange struct {
	Path   string `json:"path"` // JSON Pointer
	Before any    `json:"before"`
	After  any    `json:"after"`
}

type ResourceChange string

const (
	ResourceAdded   ResourceChange = "added"
	ResourceRemoved ResourceChange = "removed"
	ResourceChanged ResourceChange = "changed"
)

type ResourceDiff struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Kind   ResourceKind   `json:"kind"`
	Change ResourceChange `json:"change"`
	Fields []FieldChange  `json:"fields,omitempty"` // for changed resources
}

// DocumentDiff is what review screens, history and `kild plan` show.
type DocumentDiff struct {
	Resources []ResourceDiff `json:"resources"`
	Fields    []FieldChange  `json:"fields,omitempty"` // document-level (shared variables, bindings)
}

func (d DocumentDiff) Empty() bool { return len(d.Resources) == 0 && len(d.Fields) == 0 }

// Diff compares two documents resource by resource, then field by field.
func Diff(a, b *Document) DocumentDiff {
	out := DocumentDiff{Resources: []ResourceDiff{}}
	diffValues(nil, docFields(a), docFields(b), &out.Fields)
	for _, p := range PatchesBetween(a, b) {
		if p.ResourceID == "" {
			continue
		}
		ra, rb := a.Resources[p.ResourceID], b.Resources[p.ResourceID]
		rd := ResourceDiff{ID: p.ResourceID}
		switch {
		case ra == nil:
			rd.Change, rd.Name, rd.Kind = ResourceAdded, rb.Name, rb.Kind
		case rb == nil:
			rd.Change, rd.Name, rd.Kind = ResourceRemoved, ra.Name, ra.Kind
		default:
			rd.Change, rd.Name, rd.Kind = ResourceChanged, rb.Name, rb.Kind
			diffValues(nil, toJSONValue(ra), toJSONValue(rb), &rd.Fields)
		}
		out.Resources = append(out.Resources, rd)
	}
	return out
}

// MadeWith lists what a new resource is made with, one entry for each value,
// without what a diff says anyway (its name and kind) and its icon.
func MadeWith(r *Resource) []FieldChange {
	var out []FieldChange
	var walk func(path []string, v any)
	walk = func(path []string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			if v != nil {
				out = append(out, FieldChange{Path: pointer(path), After: v})
			}
			return
		}
		for _, k := range slices.Sorted(stdmaps.Keys(m)) {
			if len(path) > 0 || k != "name" && k != "kind" && k != "icon" {
				walk(append(slices.Clone(path), k), m[k])
			}
		}
	}
	walk(nil, toJSONValue(r))
	return out
}

func diffValues(path []string, a, b any, out *[]FieldChange) {
	ma, okA := a.(map[string]any)
	mb, okB := b.(map[string]any)
	if okA && okB {
		keys := map[string]bool{}
		for k := range ma {
			keys[k] = true
		}
		for k := range mb {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			diffValues(append(slices.Clone(path), k), ma[k], mb[k], out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, FieldChange{Path: pointer(path), Before: a, After: b})
	}
}

// ---- RFC 7386 JSON merge patch on decoded JSON values ----

// MergePatch applies patch to target (both decoded with encoding/json into any).
func MergePatch(target, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	tm, ok := target.(map[string]any)
	if !ok {
		tm = map[string]any{}
	} else {
		tm = maps(tm)
	}
	for k, v := range pm {
		if v == nil {
			delete(tm, k)
		} else {
			tm[k] = MergePatch(tm[k], v)
		}
	}
	return tm
}

// CreateMergePatch returns the minimal merge patch turning a into b. An empty
// map means no change.
func CreateMergePatch(a, b any) any {
	ma, okA := a.(map[string]any)
	mb, okB := b.(map[string]any)
	if !okA || !okB {
		return b
	}
	out := map[string]any{}
	for k := range ma {
		if _, ok := mb[k]; !ok {
			out[k] = nil
		}
	}
	for k, vb := range mb {
		va, ok := ma[k]
		if !ok {
			out[k] = vb
			continue
		}
		_, aObj := va.(map[string]any)
		_, bObj := vb.(map[string]any)
		if aObj && bObj {
			if sub := CreateMergePatch(va, vb).(map[string]any); len(sub) > 0 {
				out[k] = sub
			}
		} else if !reflect.DeepEqual(va, vb) {
			out[k] = vb
		}
	}
	return out
}

// ---- helpers ----

func maps(m map[string]any) map[string]any {
	c := make(map[string]any, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

// docFields is the document without resources and schemaVersion: what a
// document-level patch may change.
func docFields(d *Document) any {
	m, _ := toJSONValue(d).(map[string]any)
	delete(m, "resources")
	delete(m, "schemaVersion")
	return m
}

func toJSONValue(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

func fromJSONValue[T any](v any) (*T, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return decodeStrict[T](raw)
}

// decodeStrict rejects unknown fields, so a typo in a patch fails loudly.
func decodeStrict[T any](raw []byte) (*T, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var out T
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func walkLeaves(v any, path []string, f func([]string, any)) {
	if m, ok := v.(map[string]any); ok && len(m) > 0 {
		for k, c := range m {
			walkLeaves(c, append(slices.Clone(path), k), f)
		}
		return
	}
	f(path, v)
}

func getPath(v any, path []string) (any, bool) {
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

func pointer(path []string) string {
	if len(path) == 0 {
		return ""
	}
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	var b strings.Builder
	for _, p := range path {
		b.WriteString("/" + esc.Replace(p))
	}
	return b.String()
}

// ---- hostnames ----

// IsDNSLabel reports whether s is an RFC 1123 label: 1-63 of [a-z0-9-], not
// starting or ending with '-'.
func IsDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'; !ok {
			return false
		}
	}
	return true
}

// EffectiveHostnames returns every resource's hostname: its own when set, else
// one derived from its name (an empty hostname means "auto": it follows the
// name). Set hostnames are reserved first; derived ones take -2, -3… on a
// clash, in id order (ids sort by creation, so an older resource keeps its name).
func EffectiveHostnames(doc *Document) map[string]string {
	out := map[string]string{}
	if doc == nil {
		return out
	}
	used := map[string]bool{}
	var auto []string
	for id, r := range doc.Resources {
		if r == nil {
			continue
		}
		if r.HA != nil && r.HA.Alias != "" {
			used[r.HA.Alias] = true
		}
		if r.Hostname != "" {
			out[id], used[r.Hostname] = r.Hostname, true
		} else {
			auto = append(auto, id)
		}
	}
	sort.Strings(auto)
	for _, id := range auto {
		base := hostnameBase(doc.Resources[id].Name)
		h := base
		for i := 2; used[h]; i++ {
			h = fmt.Sprintf("%s-%d", base, i)
		}
		out[id], used[h] = h, true
	}
	return out
}

// hostnameBase is the DNS label derived from a display name ("Web app" → "web-app").
func hostnameBase(name string) string {
	base := Slugify(name)
	if len(base) > 59 {
		base = strings.TrimRight(base[:59], "-")
	}
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "svc" + strings.TrimPrefix("-"+base, "-")
		base = strings.TrimSuffix(base, "-")
	}
	return base
}

// HostnameFor derives a hostname from a display name ("Web app" → "web-app"),
// unique within doc (adding -2, -3… on a clash). selfID is the resource being
// named, so its own current hostname does not count as a clash.
func HostnameFor(doc *Document, name, selfID string) string {
	base := hostnameBase(name)
	used := map[string]bool{}
	if doc != nil {
		for id, r := range doc.Resources {
			if r != nil && id != selfID {
				used[r.Hostname] = true
			}
		}
	}
	h := base
	for i := 2; used[h]; i++ {
		h = fmt.Sprintf("%s-%d", base, i)
	}
	return h
}
