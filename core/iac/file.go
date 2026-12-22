// Package iac is Kild's infrastructure-as-code file (D8, docs/24-iac-file.md):
// `.kild/project.yaml`, a one-to-one YAML (or JSON) form of the environment
// document with human keys instead of ids, per-environment overrides as RFC
// 7386 merge patches, and secrets as placeholders. It parses and validates the
// file (with line numbers), builds the environment documents it describes
// against the live ones (Build), exports live documents back to it (Export,
// Render), and computes plans: resource- and field-level changes, the
// destructive flag and a hash that apply uses to refuse a stale plan.
//
// Designs followed (cited in the P2 report):
//   - Terraform plan/apply: + create / ~ update / - destroy, the summary line,
//     -detailed-exitcode (0 none, 1 error, 2 changes), saved plans (-out) that
//     apply refuses once the state moved.
//   - Railway infrastructure as code (`railway config plan/apply/pull`):
//     resources addressed by name, never internal ids; pull keeps existing
//     values as preserve() references; apply re-plans and rejects a stale
//     plan; --confirm-destructive is needed even with --yes.
//   - Railway config as code (railway.json): environments.<name> and pr overrides.
//   - Pulumi preview/up/refresh and Kubernetes server-side apply / kubectl
//     diff: a read-only diff against live state, applied with a precondition
//     on the version it was computed from.
//   - Fly.io fly.toml: one file per app checked into the repository, with a
//     published schema so editors complete it.
package iac

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/domain"
)

// Version is the file format this binary reads and writes.
const Version = 1

// SchemaPath is where the server publishes the file's JSON Schema.
const SchemaPath = "/v1/schemas/project-file.json"

// DefaultPath is where the CLI looks for the file, relative to the project root.
const DefaultPath = ".kild/project.yaml"

// File is the whole project file. Body applies to every environment;
// Environments holds each managed environment's overrides (a merge patch over
// Body, `{}` to inherit), PR the overrides for PR environments.
type File struct {
	Schema    string `json:"$schema,omitempty" doc:"Optional: this file's JSON Schema, for editors (JSON files; YAML files use a yaml-language-server comment)."`
	Version   int    `json:"version" minimum:"1" maximum:"1" doc:"File format version: 1."`
	Project   string `json:"project,omitempty" doc:"The project, by name or id. Default: the linked project."`
	Workspace string `json:"workspace,omitempty" doc:"The project's workspace, by name or id, when project names clash across workspaces."`
	Body
	Environments map[string]any `json:"environments,omitempty" doc:"The environments this file manages, by name. Each value is an RFC 7386 merge patch over the base (resources, sharedVariables, …); {} inherits the base unchanged, null removes a key."`
	PR           any            `json:"pr,omitempty" doc:"Overrides for PR environments: a merge patch over the base, like an environment's. Validated by plan and apply."`
	// Automations is nil when the file leaves them alone, and empty when it says there are none.
	Automations map[string]AutomationSpec `json:"automations,omitempty" doc:"The project's automations, by name. With this section the file manages all of them: one it does not list is deleted on apply. Without it, none is touched."`
}

// Body is the part of an environment document the file describes.
type Body struct {
	Resources       map[string]*Resource   `json:"resources,omitempty" doc:"Resources by key: the resource's private hostname (<key>.internal), a DNS label unique in the environment."`
	SharedVariables map[string]Var         `json:"sharedVariables,omitempty" doc:"The environment's shared variables."`
	Bindings        map[string]string      `json:"bindings,omitempty" doc:"Environment-level component bindings: aspect → component instance id."`
	VolumeGroups    map[string]VolumeGroup `json:"volumeGroups,omitempty" doc:"Volume size groups (D48), by key (a slug of the group's name)."`
	SharedFiles     map[string]SharedFile  `json:"sharedFiles,omitempty" doc:"Files mounted by several services, by name."`
}

// Resource is one resource. Field names are the environment document's,
// except that references to other resources and groups use their keys.
type Resource struct {
	Kind            domain.ResourceKind `json:"kind" enum:"service,function,database,bucket,volume,sandbox,cron,static,queue,kv"`
	Name            string              `json:"name,omitempty" doc:"Display name. Default: the key."`
	Icon            *domain.Icon        `json:"icon,omitempty"`
	Group           string              `json:"group,omitempty" doc:"Canvas label; no behaviour."`
	Bindings        map[string]string   `json:"bindings,omitempty" doc:"Aspect → component instance id; unset aspects are inherited."`
	Variables       map[string]Var      `json:"variables,omitempty"`
	SharedVariables []string            `json:"sharedVariables,omitempty" doc:"Keys of the environment's shared variables attached to this resource."`
	Volumes         []Attachment        `json:"volumes,omitempty"`
	VolumeGroup     string              `json:"volumeGroup,omitempty" doc:"Volumes: the key of the size group it joins."`
	Spec            map[string]any      `json:"spec,omitempty" doc:"Kind-specific settings: source {image | repo, branch} and config (docs/20-service-settings.md)."`
	Files           []FileMount         `json:"files,omitempty" doc:"Single files mounted into the service (D24), matched to the live ones by path."`
}

// Attachment mounts a volume resource.
type Attachment struct {
	Volume    string `json:"volume" doc:"The key of a volume resource in this file."`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

// VolumeGroup is a size group.
type VolumeGroup struct {
	Name     string `json:"name,omitempty" doc:"Display name. Default: the key."`
	MaxBytes int64  `json:"maxBytes" minimum:"1"`
}

// FileMount is one mounted file. A sealed file's content is never in the
// file: `sealed: true` keeps the stored content, fromEnv supplies new content.
type FileMount struct {
	Path     string `json:"path"`
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty" enum:"base64"`
	Sealed   bool   `json:"sealed,omitempty"`
	FromEnv  string `json:"fromEnv,omitempty" doc:"Sealed files: read the content from this local environment variable at plan and apply time."`
	Variable string `json:"variable,omitempty"`
	Shared   string `json:"shared,omitempty"`
	Template *bool  `json:"template,omitempty"`
	Mode     uint32 `json:"mode,omitempty"`
}

// SharedFile is a file kept at environment level.
type SharedFile struct {
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty" enum:"base64"`
	Sealed   bool   `json:"sealed,omitempty"`
	FromEnv  string `json:"fromEnv,omitempty"`
	Template *bool  `json:"template,omitempty"`
}

// Var is a variable: a plain string, or an object. A secret's value is never
// in the file: `secret: true` keeps the stored value, fromEnv supplies a new
// one from the machine running kild, and a value with a function
// (`${{ secret(32) }}`) generates one when none is stored.
type Var struct {
	Value   string               `json:"value,omitempty"`
	Scope   domain.VariableScope `json:"scope,omitempty" enum:"build,run"`
	Secret  bool                 `json:"secret,omitempty"`
	FromEnv string               `json:"fromEnv,omitempty"`
}

// MarshalJSON writes the short form (a string) when nothing but the value is set.
func (v Var) MarshalJSON() ([]byte, error) {
	if !v.Secret && v.Scope == "" && v.FromEnv == "" {
		return json.Marshal(v.Value)
	}
	return json.Marshal(varObject(v))
}

// UnmarshalJSON accepts a string or an object (unknown keys refused).
func (v *Var) UnmarshalJSON(b []byte) error {
	if s := strings.TrimSpace(string(b)); strings.HasPrefix(s, `"`) {
		*v = Var{}
		return json.Unmarshal(b, &v.Value)
	}
	var p varObject
	if err := decodeStrict(b, &p); err != nil {
		return err
	}
	*v = Var(p)
	return nil
}

// Schema makes the published schema say "a string, or the object".
func (Var) Schema(r huma.Registry) *huma.Schema {
	obj := huma.SchemaFromType(r, reflect.TypeFor[varObject]())
	obj.Title = "Variable"
	return &huma.Schema{OneOf: []*huma.Schema{
		{Type: huma.TypeString, Description: "The value; may hold ${{ service.VAR }} references."},
		obj,
	}}
}

func (v Var) String() string {
	if v.Secret {
		return "«secret»"
	}
	return fmt.Sprintf("%q", v.Value)
}

// varObject is Var's object form (no custom JSON methods).
type varObject Var
