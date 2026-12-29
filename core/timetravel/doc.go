package timetravel

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
)

// The settings of an environment after it went back. All of this is pure: what
// is decided here is the same in the plan, in the switch and after a crash.

// Keeps says that going back never changes a resource: Kild has no earlier
// data of it, or a person said so.
func Keeps(doc *domain.Document, id string) bool {
	r := doc.Resources[id]
	return r != nil && (r.Kind == domain.KindBucket || r.Kind == domain.KindQueue || stays(doc, id))
}

// goBack is now with the settings of then. What keeps names is as it is now,
// with its volumes. fresh gives every volume of then that something mounts the
// id of the new volume that takes its place: no volume in use now is ever
// mounted by what comes back. What was mounted until now stays in the project,
// beside the rest, under a name with label in it.
func goBack(then, now *domain.Document, fresh map[string]string, label string, keeps func(id string) bool) *domain.Document {
	next := then.Clone()
	if next.Resources == nil {
		next.Resources = map[string]*domain.Resource{}
	}
	take := func(id string) { // as it is now
		next.Resources[id] = clone(now.Resources[id])
		if g := now.Resources[id].VolumeGroup; g != "" {
			if next.VolumeGroups == nil {
				next.VolumeGroups = map[string]domain.VolumeGroup{}
			}
			next.VolumeGroups[g] = now.VolumeGroups[g]
		}
	}
	for id, r := range next.Resources {
		cur := now.Resources[id]
		switch {
		case r == nil:
			delete(next.Resources, id)
		case r.Kind == domain.KindVolume:
		case cur != nil && keeps(id), cur == nil && (stays(then, id) || r.Kind == domain.KindVM):
			// Its volumes of then go with it. A machine that is gone can't come back: its disk is.
			for _, v := range r.Volumes {
				delete(next.Resources, v.Volume)
			}
			delete(next.Resources, id)
		case cur != nil:
			if marked(r) { // the marks are those of now: with this one nobody would start it again
				configure(r, "timeTravel", nil)
			}
			if g := generation(cur); g > generation(r) { // the tokens of then were revoked since
				configure(r, "tokenGeneration", g)
			}
		}
	}
	for _, id := range sortedIDs(now) {
		if r := now.Resources[id]; r.Kind != domain.KindVolume && keeps(id) {
			take(id)
			for _, v := range r.Volumes {
				if now.Resources[v.Volume] != nil {
					take(v.Volume)
				}
			}
		}
	}
	for _, old := range slices.Sorted(maps.Keys(fresh)) {
		if then.Resources[old] == nil {
			continue
		}
		used := false
		for rid, r := range next.Resources {
			if now.Resources[rid] != nil && keeps(rid) {
				continue
			}
			for i := range r.Volumes {
				if r.Volumes[i].Volume == old {
					r.Volumes[i].Volume, used = fresh[old], true
				}
			}
		}
		if !used {
			continue
		}
		if !mounted(next, old) { // else what stays has it by now
			delete(next.Resources, old)
		}
		v := clone(then.Resources[old])
		v.Name = freeName(next, v.Name)
		next.Resources[fresh[old]] = v
	}
	for id, r := range next.Resources { // a volume nothing mounted then: today's says whether there still is one
		if r.Kind == domain.KindVolume && !mounted(next, id) && now.Resources[id] == nil {
			delete(next.Resources, id)
		}
	}
	return aside(next, now, label)
}

// onlyData is now with the volumes of each swap in the places of the ones they replace.
func onlyData(now *domain.Document, swaps map[string]string, label string) *domain.Document {
	next := now.Clone()
	for old, id := range swaps {
		next.Resources[id] = clone(now.Resources[old])
		delete(next.Resources, old)
		for _, r := range next.Resources {
			for i := range r.Volumes {
				if r.Volumes[i].Volume == old {
					r.Volumes[i].Volume = id
				}
			}
		}
	}
	return aside(next, now, label)
}

// aside puts the volumes of now that next has no place for into it, mounted by
// nothing, out of their size groups (they would fill them), and with label in
// the names of those that were mounted.
func aside(next, now *domain.Document, label string) *domain.Document {
	for _, id := range sortedIDs(now) {
		r := now.Resources[id]
		if r.Kind != domain.KindVolume || next.Resources[id] != nil && mounted(next, id) {
			continue
		}
		v := clone(r)
		v.HA = nil
		ungrouped(v, now)
		if mounted(now, id) {
			v.Name = strings.TrimSpace(cutLabel(v.Name)) + " (" + label + ")"
		}
		delete(next.Resources, id)
		v.Name = freeName(next, v.Name)
		next.Resources[id] = v
	}
	return next
}

// labels a volume may already have from an earlier run.
var labels = []string{" (before ", " (from "}

func cutLabel(name string) string {
	for _, l := range labels {
		if i := strings.LastIndex(name, l); i > 0 && strings.HasSuffix(name, ")") {
			return name[:i]
		}
	}
	return name
}

// ungrouped takes a volume of doc out of its size group and gives it a size of its own.
func ungrouped(v *domain.Resource, doc *domain.Document) {
	if v.VolumeGroup == "" {
		return
	}
	if limit := doc.VolumeGroups[v.VolumeGroup].MaxBytes; sizeOf(v) == 0 && limit > 0 {
		configure(v, "sizeBytes", limit)
	}
	v.VolumeGroup = ""
}

// configure sets a key of a resource's config. nil: it has none.
func configure(r *domain.Resource, key string, value any) {
	var spec map[string]any
	_ = json.Unmarshal(r.Spec, &spec)
	if spec == nil {
		spec = map[string]any{}
	}
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	if cfg[key] = value; value == nil {
		delete(cfg, key)
	}
	spec["config"] = cfg
	r.Spec, _ = json.Marshal(spec)
}

// generation is the one of the tokens of a queue, a key-value store or a service
// with workflows: older ones are refused.
func generation(r *domain.Resource) int64 { return kvs.ConfigOf(r).TokenGeneration } // the same for all of them

// mustStay says why a resource of now can't go or change by going back to next.
// code "": it can.
func mustStay(now, next *domain.Document, id string) (code, why, fix string) {
	const mark = "or mark it in its Settings: stays as it is when going back."
	switch r := now.Resources[id]; {
	case r.Kind == domain.KindVM && next.Resources[id] == nil:
		return "machine_would_go", r.Name + " is a virtual machine that did not exist then, and Kild does not delete one with its disk for you.", "Delete it yourself, " + mark
	case r.HA != nil && r.HA.Part == domain.HADatabase:
		return "group", r.Name + " is a high-availability group, and Kild can't take one back in place.", "Make it a single Postgres first (its High availability settings), " + mark
	}
	return "", "", ""
}

// sizeOf is a volume's own size. 0: the driver's default.
func sizeOf(v *domain.Resource) uint64 {
	var s struct {
		Config struct {
			SizeBytes uint64 `json:"sizeBytes"`
		} `json:"config"`
	}
	if v != nil {
		_ = json.Unmarshal(v.Spec, &s)
	}
	return s.Config.SizeBytes
}

func mounted(doc *domain.Document, volume string) bool { return ownerOf(doc, volume) != "" }

// spare says that doc has a volume that nothing mounts.
func spare(doc *domain.Document, volume string) bool {
	return doc != nil && doc.Resources[volume] != nil && !mounted(doc, volume)
}

// grouped says that a resource has a volume in a size group.
func grouped(doc *domain.Document, id string) bool {
	r := doc.Resources[id]
	return r != nil && slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool {
		return doc.Resources[v.Volume] != nil && doc.Resources[v.Volume].VolumeGroup != ""
	})
}

// places says for each volume of then which one of now is in its place: itself
// where it is still mounted, else the one that is mounted at the same path.
func places(then, now []domain.VolumeAttachment) map[string]string {
	out, taken := map[string]string{}, map[string]bool{}
	for _, same := range []func(a, b domain.VolumeAttachment) bool{
		func(a, b domain.VolumeAttachment) bool { return a.Volume == b.Volume },
		func(a, b domain.VolumeAttachment) bool { return a.MountPath == b.MountPath },
	} {
		for _, a := range then {
			i := slices.IndexFunc(now, func(b domain.VolumeAttachment) bool { return !taken[b.Volume] && same(a, b) })
			if out[a.Volume] == "" && i >= 0 {
				out[a.Volume], taken[now[i].Volume] = now[i].Volume, true
			}
		}
	}
	return out
}

// ownerOf is what mounts a volume. "": nothing does.
func ownerOf(doc *domain.Document, volume string) string {
	for id, r := range doc.Resources {
		if r != nil && slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == volume }) {
			return id
		}
	}
	return ""
}

func clone(r *domain.Resource) *domain.Resource {
	raw, _ := json.Marshal(r)
	out := &domain.Resource{}
	_ = json.Unmarshal(raw, out) // it was marshalled a line ago
	return out
}

// freeName is name, or name with a number when something in doc has it.
func freeName(doc *domain.Document, name string) string {
	taken := func(s string) bool {
		for _, r := range doc.Resources {
			if r != nil && strings.EqualFold(strings.TrimSpace(r.Name), s) {
				return true
			}
		}
		return false
	}
	out := name
	for i := 2; taken(out); i++ {
		out = fmt.Sprintf("%s %d", name, i)
	}
	return out
}
