package iac

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// One resource, or one shared variable, by its key (D376): what a tool that
// manages things one at a time needs (the Terraform provider). The rest of the
// document is not rebuilt from the file form, which cannot say everything a
// document holds: it is the live one, value for value.

// Missing is something a resource names that its environment does not have.
type Missing struct {
	Kind    string `json:"kind" enum:"volume,sharedVariable,reference"`
	Name    string `json:"name" doc:"The key of the volume, the name of the shared variable, or the reference, like db.DATABASE_URL."`
	Path    string `json:"path" doc:"Where it is named: a JSON Pointer inside the resource."`
	Message string `json:"message"`
}

// Merged is the resource with this key after an RFC 7386 merge patch (null
// takes a value away). A key that is not there starts empty. Problems are
// located inside the resource.
func Merged(live *domain.Document, key string, patch any) (*Resource, []Problem) {
	var cur any
	if r := Export(live).Resources[key]; r != nil {
		cur = jsonValue(r)
	}
	return Checked(key, domain.MergePatch(cur, patch))
}

// Checked reads one resource, against the same schema as the project file.
func Checked(key string, v any) (*Resource, []Problem) {
	if !domain.IsDNSLabel(key) {
		return nil, []Problem{{Message: fmt.Sprintf("%q is not a valid resource key: it is the private hostname (%s.internal), so 1-63 lowercase letters, digits or '-', not starting or ending with '-'.", key, key), Fix: "Use another key, e.g. " + domain.HostnameFor(nil, key, "") + "."}}
	}
	at := pointer("resources", key)
	if ps := validateSchema(map[string]any{"version": Version, "resources": map[string]any{key: v}}); len(ps) > 0 {
		return nil, inside(at, ps)
	}
	var r Resource
	if err := decodeStrict(mustRaw(v), &r); err != nil {
		return nil, []Problem{{Message: upper(err.Error()) + "."}}
	}
	return &r, nil
}

func mustRaw(v any) []byte {
	b, _ := json.Marshal(v)
	return bytes.TrimSpace(b)
}

// inside makes problems of a file relative to one place in it.
func inside(at string, ps []Problem) []Problem {
	out := slices.Clone(ps)
	for i := range out {
		if rest, ok := strings.CutPrefix(out[i].Path, at); ok && (rest == "" || rest[0] == '/') {
			out[i].Path = rest
		} else if strings.HasPrefix(out[i].Path, "/resources/") {
			out[i].Path = "" // of two that clash the check may name the other one, but this one changed
		}
	}
	return out
}

// KeyID is the id of the live resource with this key, or "".
func KeyID(doc *domain.Document, key string) string {
	for id, k := range keysOf(doc) {
		if k == key && doc.Resources[id] != nil {
			return id
		}
	}
	return ""
}

// Renamed gives the resource with this key another one: only its private hostname
// changes. live itself stays as it is.
func Renamed(live *domain.Document, key, to string) (*domain.Document, []Problem) {
	if !domain.IsDNSLabel(to) {
		_, ps := Checked(to, nil)
		return nil, ps
	}
	if KeyID(live, to) != "" {
		return nil, []Problem{{Path: "/key", Message: fmt.Sprintf("Another resource here already has the key %s.", to), Fix: "Use another key."}}
	}
	doc := live.Clone()
	doc.Resources[KeyID(live, key)].Hostname = to
	pinHostnames(live, doc)
	return doc, nil
}

// PlanOne sets the resource with this key, or takes it away when r is nil, and
// changes nothing else. The plan's document holds the whole environment. What
// the resource names and the environment does not have is in missing: volumes
// and shared variables among it are left out of the document, so a caller that
// writes it refuses first.
func PlanOne(name, envID string, base int64, live *domain.Document, key string, r *Resource, o Options) (ep EnvPlan, id string, missing []Missing, problems []Problem) {
	if live == nil {
		live = domain.NewDocument()
	}
	id = KeyID(live, key)
	body := Export(live)
	at := pointer("resources", key)
	if r == nil {
		delete(body.Resources, key)
		doc := live.Clone()
		delete(doc.Resources, id)
		pinHostnames(live, doc)
		return planTo(name, envID, base, live, doc, nil, nil), id, nil, nil
	}
	if lr := live.Resources[id]; lr != nil && lr.Kind != r.Kind {
		return EnvPlan{}, id, nil, []Problem{{Path: "/kind", Message: fmt.Sprintf("%s is a %s here, and what a resource is cannot change.", key, lr.Kind), Fix: "Use another key, or delete the " + string(lr.Kind) + " first (its data goes with it)."}}
	}
	want := *r
	want.Volumes, want.SharedVariables = nil, nil
	for i, va := range r.Volumes {
		if v := body.Resources[va.Volume]; v == nil || v.Kind != domain.KindVolume {
			missing = append(missing, Missing{Kind: "volume", Name: va.Volume, Path: fmt.Sprintf("/volumes/%d/volume", i), Message: fmt.Sprintf("There is no volume %q in this environment.", va.Volume)})
			continue
		}
		want.Volumes = append(want.Volumes, va)
	}
	for i, n := range r.SharedVariables {
		if _, ok := live.SharedVariables[n]; !ok {
			missing = append(missing, Missing{Kind: "sharedVariable", Name: n, Path: fmt.Sprintf("/sharedVariables/%d", i), Message: fmt.Sprintf("There is no shared variable %s in this environment.", n)})
			continue
		}
		want.SharedVariables = append(want.SharedVariables, n)
	}
	if body.Resources == nil {
		body.Resources = map[string]*Resource{}
	}
	body.Resources[key] = &want
	built, secrets, warnings, ps := Build(body, live, o)
	if len(ps) > 0 {
		return EnvPlan{}, id, missing, inside(at, ps)
	}
	id = KeyID(built, key)
	doc := live.Clone()
	doc.Resources[id] = built.Resources[id]
	pinHostnames(live, doc)
	if err := doc.Validate(); err != nil {
		return EnvPlan{}, id, missing, []Problem{{Message: upper(strings.ReplaceAll(err.Error(), id, key)) + "."}}
	}
	missing = append(missing, missingRefs(doc, id)...)
	return planTo(name, envID, base, live, doc, secrets, warnings), id, missing, nil
}

// PlanShared sets one shared variable, or takes it away when v is nil.
func PlanShared(name, envID string, base int64, live *domain.Document, key string, v *Var, o Options) (EnvPlan, []Missing, []Problem) {
	if live == nil {
		live = domain.NewDocument()
	}
	doc := live.Clone()
	if v == nil {
		delete(doc.SharedVariables, key)
		var users []string
		keys := keysOf(live)
		for id, r := range live.Resources {
			if r != nil && slices.Contains(r.SharedVariables, key) {
				users = append(users, keys[id])
			}
		}
		if len(users) > 0 {
			sort.Strings(users)
			return EnvPlan{}, nil, []Problem{{Message: fmt.Sprintf("%s is attached to %s.", key, strings.Join(users, ", ")), Fix: "Take it out of their shared variables first."}}
		}
		return planTo(name, envID, base, live, doc, nil, nil), nil, nil
	}
	b := &builder{live: live, liveKeys: keysOf(live), o: o}
	at := "/sharedVariables/" + escape(key)
	dv, ok := b.variable(at, vars.SharedOwner, key, *v, live.SharedVariables)
	if !ok {
		return EnvPlan{}, nil, inside(at, b.problems)
	}
	if doc.SharedVariables == nil {
		doc.SharedVariables = map[string]domain.Variable{}
	}
	doc.SharedVariables[key] = dv
	if cyc := vars.Cycle(doc); len(cyc) > 0 {
		return EnvPlan{}, nil, []Problem{{Message: "Variable references form a cycle: " + strings.Join(cyc, " → ") + ".", Fix: "Break the loop: one of these variables must not reference the next."}}
	}
	var missing []Missing
	if !dv.Sealed {
		missing = refsOf(vars.NewResolver(doc), "", dv.Value, "/value")
	}
	return planTo(name, envID, base, live, doc, b.secrets, b.warnings), missing, nil
}

// planTo compares two documents of one environment.
func planTo(name, envID string, base int64, live, doc *domain.Document, secrets []SecretChange, warnings []string) EnvPlan {
	ep := EnvPlan{Name: name, EnvironmentID: envID, BaseRevision: base, Resources: []ResourceChange{}, Warnings: warnings, Document: doc, secrets: secrets}
	ep.Refresh(live)
	return ep
}

// pinHostnames keeps the hostname of everything else: names that follow from a
// display name move up when a resource of the same name goes, and the services
// that connect to them would find another one there.
func pinHostnames(live, doc *domain.Document) {
	was := domain.EffectiveHostnames(live)
	for range len(doc.Resources) + 1 { // each pass only makes automatic names explicit, so this ends
		changed := false
		for id, h := range domain.EffectiveHostnames(doc) {
			if live.Resources[id] != nil && doc.Resources[id].Hostname == "" && h != was[id] { // one set by hand is meant
				doc.Resources[id].Hostname, changed = was[id], true
			}
		}
		if !changed {
			return
		}
	}
}

// missingRefs lists the references of a resource's own variables that lead nowhere.
func missingRefs(doc *domain.Document, id string) []Missing {
	res := vars.NewResolver(doc)
	r := doc.Resources[id]
	var out []Missing
	for _, name := range sortedKeys(r.Variables) {
		if v := r.Variables[name]; !vars.IsSealed(v) {
			out = append(out, refsOf(res, id, v.Value, pointer("variables", name))...)
		}
	}
	return out
}

func refsOf(res *vars.Resolver, self, value, path string) []Missing {
	var out []Missing
	for _, ref := range vars.Parse(value) {
		if ref.Func != "" || ref.NS == "" {
			continue // a function, or one of its own names, which the platform may add later
		}
		if node, _ := res.Resolve(self, ref); node != "" {
			continue
		}
		msg := fmt.Sprintf("${{ %s }} names %s, which this environment does not have.", ref.Raw, ref.NS)
		if strings.EqualFold(ref.NS, "shared") {
			msg = fmt.Sprintf("${{ %s }} names the shared variable %s, which this environment does not have.", ref.Raw, ref.Key)
		} else if res.Has(ref.NS) {
			continue // the resource is there; what it exports can depend on its deployment, which says so itself
		}
		out = append(out, Missing{Kind: "reference", Name: ref.Raw, Path: path, Message: msg})
	}
	return out
}
