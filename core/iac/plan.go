package iac

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// ResourceChange is one resource that a plan adds, changes or removes, by key.
type ResourceChange struct {
	Key    string                `json:"key"`
	Kind   domain.ResourceKind   `json:"kind"`
	Name   string                `json:"name"`
	Change domain.ResourceChange `json:"change" enum:"added,removed,changed"`
	Fields []domain.FieldChange  `json:"fields,omitempty" doc:"Changed resources: each changed value by JSON Pointer inside the resource (file form; secrets shown as «secret»)."`
}

// EnvPlan is one environment's part of a plan.
type EnvPlan struct {
	Name          string               `json:"name"`
	EnvironmentID string               `json:"environmentId,omitempty" doc:"Empty when the environment does not exist yet."`
	Create        bool                 `json:"create,omitempty" doc:"The environment is created on apply (needs createEnvironments)."`
	BaseRevision  int64                `json:"baseRevision" doc:"The head revision this plan was computed against; apply refuses the plan once it moved."`
	Resources     []ResourceChange     `json:"resources"`
	Fields        []domain.FieldChange `json:"fields,omitempty" doc:"Environment-level changes (shared variables, bindings, volume groups, shared files)."`
	Add           int                  `json:"add"`
	Change        int                  `json:"change"`
	Destroy       int                  `json:"destroy"`
	Destructive   bool                 `json:"destructive" doc:"Removes resources: apply needs confirmDestructive."`
	Warnings      []string             `json:"warnings,omitempty"`
	// Document is the document apply writes (not sent).
	Document *domain.Document `json:"-"`
	secrets  []SecretChange
}

// Changed reports whether applying writes anything for this environment.
func (e *EnvPlan) Changed() bool { return e.Create || len(e.Resources) > 0 || len(e.Fields) > 0 }

// Plan is a whole plan.
type Plan struct {
	ProjectID    string           `json:"projectId"`
	Hash         string           `json:"hash" doc:"Identifies this exact plan; send it to apply, which re-plans and refuses (409) when the result differs."`
	Environments []EnvPlan        `json:"environments"`
	Automations  []ResourceChange `json:"automations,omitempty" doc:"The project's automations that change (kind automation), when the file has them."`
	Add          int              `json:"add"`
	Change       int              `json:"change"`
	Destroy      int              `json:"destroy"`
	Changes      bool             `json:"changes" doc:"Something would change (kild plan exits 2)."`
	Destructive  bool             `json:"destructive"`
	Create       []string         `json:"create,omitempty" doc:"Environments apply would create."`
	Warnings     []string         `json:"warnings,omitempty"`
}

// PlanEnv builds one environment's document and compares it with the live one.
func PlanEnv(name, envID string, base int64, live *domain.Document, body *Body, o Options) (EnvPlan, []Problem) {
	doc, secrets, warnings, problems := Build(body, live, o)
	ep := EnvPlan{Name: name, EnvironmentID: envID, Create: envID == "", BaseRevision: base, Resources: []ResourceChange{}, Warnings: warnings, Document: doc}
	if len(problems) > 0 {
		for i := range problems {
			problems[i].Environment = name
		}
		return ep, problems
	}
	ep.secrets = secrets
	ep.Refresh(live)
	return ep, nil
}

// Refresh fills in what ep.Document changes about live, again when the document was edited since.
func (ep *EnvPlan) Refresh(live *domain.Document) {
	ep.Resources, ep.Fields, ep.Add, ep.Change, ep.Destroy = []ResourceChange{}, nil, 0, 0, 0
	secrets := ep.secrets
	before, after := asMap(jsonValue(Export(live))), asMap(jsonValue(Export(ep.Document)))
	br, ar := asMap(before["resources"]), asMap(after["resources"])
	delete(before, "resources")
	delete(after, "resources")
	byKey := map[string]int{}
	add := func(rc ResourceChange) {
		byKey[rc.Key] = len(ep.Resources)
		ep.Resources = append(ep.Resources, rc)
	}
	for _, key := range unionKeys(br, ar) {
		b, a := asMap(br[key]), asMap(ar[key])
		kindB, _ := b["kind"].(string)
		kindA, _ := a["kind"].(string)
		nameB, _ := b["name"].(string)
		nameA, _ := a["name"].(string)
		switch {
		case b == nil:
			add(ResourceChange{Key: key, Kind: domain.ResourceKind(kindA), Name: nameA, Change: domain.ResourceAdded})
		case a == nil:
			add(ResourceChange{Key: key, Kind: domain.ResourceKind(kindB), Name: nameB, Change: domain.ResourceRemoved})
		case kindA != kindB: // a new kind is a new resource
			ep.Resources = append(ep.Resources, ResourceChange{Key: key, Kind: domain.ResourceKind(kindB), Name: nameB, Change: domain.ResourceRemoved})
			add(ResourceChange{Key: key, Kind: domain.ResourceKind(kindA), Name: nameA, Change: domain.ResourceAdded})
		default:
			var fields []domain.FieldChange
			diffValues(nil, b, a, &fields)
			if len(fields) > 0 {
				add(ResourceChange{Key: key, Kind: domain.ResourceKind(kindA), Name: nameA, Change: domain.ResourceChanged, Fields: fields})
			}
		}
	}
	diffValues(nil, before, after, &ep.Fields)
	for _, s := range secrets {
		parts := splitPointer(s.Path)
		if len(parts) >= 2 && parts[0] == "resources" {
			key, rest := parts[1], pointer(parts[2:]...)
			fc := domain.FieldChange{Path: rest, Before: "«secret»", After: s.Why}
			if i, ok := byKey[key]; ok {
				if ep.Resources[i].Change == domain.ResourceChanged {
					ep.Resources[i].Fields = replaceField(ep.Resources[i].Fields, fc)
				}
				continue
			}
			r := asMap(ar[key])
			kind, _ := r["kind"].(string)
			nm, _ := r["name"].(string)
			add(ResourceChange{Key: key, Kind: domain.ResourceKind(kind), Name: nm, Change: domain.ResourceChanged, Fields: []domain.FieldChange{fc}})
			continue
		}
		ep.Fields = replaceField(ep.Fields, domain.FieldChange{Path: s.Path, Before: "«secret»", After: s.Why})
	}
	sort.SliceStable(ep.Resources, func(i, j int) bool { return ep.Resources[i].Key < ep.Resources[j].Key })
	for _, r := range ep.Resources {
		switch r.Change {
		case domain.ResourceAdded:
			ep.Add++
		case domain.ResourceRemoved:
			ep.Destroy++
		default:
			ep.Change++
		}
	}
	ep.Destructive = ep.Destroy > 0
}

// replaceField sets fc in fields, replacing a change of the same value or of
// a value inside it (a secret's placeholder fields).
func replaceField(fields []domain.FieldChange, fc domain.FieldChange) []domain.FieldChange {
	if fc.Before == "«secret»" {
		for _, f := range fields {
			switch f.Path {
			case fc.Path + "/secret":
				fc.Before = nil // it was not a secret before
			case fc.Path:
				if m, ok := f.Before.(map[string]any); !ok || m["secret"] != true {
					fc.Before = f.Before
				}
			}
		}
	}
	fields = slices.DeleteFunc(fields, func(f domain.FieldChange) bool { return f.Path == fc.Path || strings.HasPrefix(f.Path, fc.Path+"/") })
	fields = append(fields, fc)
	sort.SliceStable(fields, func(i, j int) bool { return fields[i].Path < fields[j].Path })
	return fields
}

// NewPlan totals environment plans and hashes them.
func NewPlan(projectID string, envs []EnvPlan, warnings []string) *Plan {
	p := &Plan{ProjectID: projectID, Environments: envs, Warnings: warnings}
	if p.Environments == nil {
		p.Environments = []EnvPlan{}
	}
	for _, e := range envs {
		p.Add, p.Change, p.Destroy = p.Add+e.Add, p.Change+e.Change, p.Destroy+e.Destroy
		p.Changes = p.Changes || e.Changed()
		p.Destructive = p.Destructive || e.Destructive
		if e.Create {
			p.Create = append(p.Create, e.Name)
		}
	}
	raw, _ := json.Marshal(struct {
		P string    `json:"p"`
		E []EnvPlan `json:"e"`
	}{projectID, p.Environments})
	sum := sha256.Sum256(raw)
	p.Hash = "plan_" + hex.EncodeToString(sum[:12])
	return p
}

// diffValues lists the leaves that differ between two JSON values.
func diffValues(path []string, a, b any, out *[]domain.FieldChange) {
	ma, okA := a.(map[string]any)
	mb, okB := b.(map[string]any)
	if okA && okB {
		for _, k := range unionKeys(ma, mb) {
			diffValues(append(slices.Clone(path), k), ma[k], mb[k], out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, domain.FieldChange{Path: pointer(path...), Before: a, After: b})
	}
}

func unionKeys(a, b map[string]any) []string {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	return sortedKeys(keys)
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }
