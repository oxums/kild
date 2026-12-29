package envs

import (
	"encoding/json"
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// SyncPlan is what syncing one environment into another would change: the
// diff from the target to the desired document, resource by resource.
type SyncPlan struct {
	Diff    domain.DocumentDiff `json:"diff"`
	Notes   []Note              `json:"notes"`
	desired *domain.Document
	target  *domain.Document
}

// Plan compares from (the source) with to (the target, usually the target's
// draft) and returns what a sync would stage. Resources are paired by name
// (MatchByName): a renamed resource shows as removed and added. Values that belong to the
// target stay as they are: its sealed variables, its domains and the branch
// each service follows. suffix renames generated domains of resources the
// target does not have yet (see CopyOptions.DomainSuffix).
func Plan(from, to *domain.Document, suffix string) *SyncPlan {
	from, to = domain.WithoutHA(from), domain.WithoutHA(to) // a high-availability group is one database to the other side
	keyed, _ := Rekey(from, MatchByName(to, suffix))
	desired, notes := Copy(keyed, CopyOptions{DomainSuffix: suffix})
	// The source's sealed values were dropped by Copy; the target keeps its own.
	for k, v := range to.SharedVariables {
		if vars.IsSealed(v) {
			if desired.SharedVariables == nil {
				desired.SharedVariables = map[string]domain.Variable{}
			}
			desired.SharedVariables[k] = v
		}
	}
	for id, tr := range to.Resources {
		dr := desired.Resources[id]
		if dr == nil || tr == nil {
			continue
		}
		for k, v := range tr.Variables {
			if _, has := dr.Variables[k]; vars.IsSealed(v) || !has && readsOutside(v) { // Copy closed the outside address; the target may have its own
				if dr.Variables == nil {
					dr.Variables = map[string]domain.Variable{}
				}
				dr.Variables[k] = v
			}
		}
		for _, k := range tr.SharedVariables {
			if v, ok := desired.SharedVariables[k]; ok && vars.IsSealed(v) && !slices.Contains(dr.SharedVariables, k) {
				dr.SharedVariables = append(dr.SharedVariables, k)
			}
		}
		keepLocal(dr, tr)
	}
	// Notes about values the target keeps anyway are noise: keep only those about what changes.
	kept := notes[:0]
	for _, n := range notes {
		if n.Kind == NoteSealed && n.ResourceID == "" {
			if v, ok := to.SharedVariables[n.Key]; ok && vars.IsSealed(v) {
				continue
			}
		}
		if n.Kind == NoteSealed && n.ResourceID != "" {
			if tr := to.Resources[n.ResourceID]; tr != nil {
				if v, ok := tr.Variables[n.Key]; ok && vars.IsSealed(v) {
					continue
				}
			}
		}
		if (n.Kind == NoteDomain || n.Kind == NoteCustomDomain || n.Kind == NoteTCPProxy || n.Kind == NoteEmpty) && to.Resources[n.ResourceID] != nil {
			continue // the target keeps its own networking and data
		}
		kept = append(kept, n)
	}
	return &SyncPlan{Diff: domain.Diff(to, desired), Notes: kept, desired: desired, target: to}
}

// keepLocal copies the target's environment-local spec values into the
// desired resource: domains, its tokens' generation, who reaches its connection
// string from outside, and the followed branch.
func keepLocal(dr, tr *domain.Resource) {
	ds, okD := specMap(dr)
	ts, okT := specMap(tr)
	if !okD && !okT {
		return
	}
	if ds == nil {
		ds = map[string]any{}
	}
	if ts == nil {
		ts = map[string]any{}
	}
	tcfg, _ := ts["config"].(map[string]any)
	for _, k := range []string{"domains", "tokenGeneration"} { // the source's generation would revoke the target's tokens
		if v, ok := tcfg[k]; ok {
			cfgOf(ds)[k] = v
		} else if dcfg, _ := ds["config"].(map[string]any); dcfg != nil {
			delete(dcfg, k)
		}
	}
	tcs, _ := tcfg["compat"].(map[string]any)
	dcfg, _ := ds["config"].(map[string]any)
	if dcs, _ := dcfg["compat"].(map[string]any); dcs != nil {
		for _, k := range []string{"public", "addresses"} {
			if v, ok := tcs[k]; ok && (k != "public" || tcs["enabled"] == true) { // one that is off must not open with the sync that turns it on
				dcs[k] = v
			} else {
				delete(dcs, k)
			}
		}
	}
	tsrc, _ := ts["source"].(map[string]any)
	dsrc, _ := ds["source"].(map[string]any)
	if tsrc != nil && dsrc != nil && tsrc["repo"] == dsrc["repo"] {
		if b, ok := tsrc["branch"]; ok {
			dsrc["branch"] = b
		} else {
			delete(dsrc, "branch")
		}
	}
	dr.Spec, _ = json.Marshal(ds)
}

// Patches returns the canonical patches that sync the chosen resources
// (and, with shared, the document-level fields: shared variables, bindings,
// size groups). nil ids means every changed resource; an empty list, none
// (only the shared fields), so unpicking every resource never syncs them all.
func (p *SyncPlan) Patches(ids []string, shared bool) []domain.Patch {
	var out []domain.Patch
	for _, pt := range domain.PatchesBetween(p.target, p.desired) {
		switch {
		case pt.ResourceID == "":
			if shared {
				out = append(out, pt)
			}
		case ids == nil || slices.Contains(ids, pt.ResourceID):
			out = append(out, pt)
		}
	}
	return out
}

// Removes names the resources that syncing the chosen ones (nil: all) deletes from the target.
func (p *SyncPlan) Removes(ids []string) []string {
	var out []string
	for _, rd := range p.Diff.Resources {
		if rd.Change == domain.ResourceRemoved && (ids == nil || slices.Contains(ids, rd.ID)) {
			out = append(out, rd.Name)
		}
	}
	return out
}
