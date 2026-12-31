package timetravel

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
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
	next.KeepTokens(now) // of what was deleted since, the store does (AppendRevision)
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
		case cur != nil && marked(r): // the marks are those of now: with this one nobody would start it again
			configure(r, "timeTravel", nil)
		}
	}
	for _, id := range sortedIDs(now) {
		if r := now.Resources[id]; r.Kind != domain.KindVolume && keeps(id) {
			asNow(next, now, id)
			for _, v := range r.Volumes {
				if now.Resources[v.Volume] != nil {
					asNow(next, now, v.Volume)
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

// asNow puts a resource of now into next, as it is.
func asNow(next, now *domain.Document, id string) {
	next.Resources[id] = clone(now.Resources[id])
	if g := now.Resources[id].VolumeGroup; g != "" {
		if next.VolumeGroups == nil {
			next.VolumeGroups = map[string]domain.VolumeGroup{}
		}
		next.VolumeGroups[g] = now.VolumeGroups[g]
	}
}

// restored is the settings of then for an environment that keeps its data. now
// is what it has today, was and is say where the data was then and is today, and
// touched has the volumes that runs made, copied or took out of use.
// What a resource had then, it gets in the volume that has that data today: with
// the one of then, today's data would leave the settings without a word. A
// volume that somebody exchanged for another one is a setting like any other: it
// comes back, also when it is not in the settings of now, with the data it had
// last. That stayed on the disk. What runs took out of use stays beside.
func restored(then, now *domain.Document, was, is layout, touched map[string]bool) *domain.Document {
	next := then.Clone()
	type place struct {
		id    string // whose it is
		i     int    // in its volumes
		then  string // the volume of then
		today string // the one that has its data today. "": nobody knows
		here  string // what is at its path today
		last  int64  // when that data was there last
	}
	var places []place
	for _, id := range sortedIDs(then) {
		for i, v := range then.Resources[id].Volumes {
			p, spot := place{id: id, i: i, then: v.Volume, here: at(now.Resources[id], v.MountPath)}, mount{id, v.MountPath}
			if p.today = is.today(was, v.Volume, spot); p.today == "" && p.here == p.then {
				p.today = p.then
			}
			p.last = is[is.of(p.today)].at(spot)
			places = append(places, p)
		}
	}
	slices.SortStableFunc(places, func(a, b place) int { return cmp.Compare(b.last, a.last) }) // and not to who only looked into it
	ids := maps.Clone(touched)                                                                 // and of all that had one of the places
	if ids == nil {
		ids = map[string]bool{}
	}
	took := map[string]string{} // each volume that was given, with the one of then whose place it has
	give := func(p place, v string) {
		next.Resources[p.id].Volumes[p.i].Volume = v
		took[v], ids[v], ids[p.then] = p.then, true, true
	}
	there := func(volume string) string {
		if now.Resources[volume] == nil {
			return ""
		}
		return volume
	}
	for _, wants := range []func(p place) string{ // the better right to a volume comes first
		func(p place) string { return there(p.today) },
		func(p place) string { return there(p.then) },
		func(p place) string {
			if touched[p.then] { // the clean-up of a run deleted it
				return p.here
			}
			return ""
		},
		func(p place) string { return p.then },
	} {
		places = slices.DeleteFunc(places, func(p place) bool {
			v := wants(p)
			if v == "" || took[v] != "" {
				return false
			}
			give(p, v)
			return true
		})
	}
	for _, p := range places { // another one has it by now, who had one too: they change places
		v := p.then
		for took[v] != "" {
			v = took[v]
		}
		give(p, v)
	}

	var came, stay []string // both as they are now. What is where it was then is as it was then
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		switch {
		case !mounted(next, id):
			stay = append(stay, id)
		case took[id] != id && now.Resources[id] != nil:
			came = append(came, id)
		default:
			continue
		}
		delete(next.Resources, id)
	}
	for _, id := range append(came, stay...) {
		if x := now.Resources[id]; x != nil {
			name := freeName(next, x.Name) // something else of then may have it
			asNow(next, now, id)
			next.Resources[id].Name = name
		}
	}
	return next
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
	return doc != nil && doc.Resources[volume] != nil && doc.Resources[volume].Kind == domain.KindVolume && !mounted(doc, volume)
}

// grouped says that a resource has a volume in a size group.
func grouped(doc *domain.Document, id string) bool {
	r := doc.Resources[id]
	return r != nil && slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool {
		return doc.Resources[v.Volume] != nil && doc.Resources[v.Volume].VolumeGroup != ""
	})
}

// places says for each volume of then which one of now is in its place: the one
// that has its data by now, or itself, also at another path, else the one that
// is mounted at the same path.
func places(then, now []domain.VolumeAttachment, today func(v domain.VolumeAttachment) string) map[string]string {
	out, taken := map[string]string{}, map[string]bool{}
	for _, same := range []func(a, b domain.VolumeAttachment) bool{
		func(a, b domain.VolumeAttachment) bool { return today(a) == b.Volume },
		func(a, b domain.VolumeAttachment) bool { return a == b },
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

// has says that a resource, as it is or was last, has the volume of an
// attachment: at that path, or at another one when nothing is there.
func has(r *domain.Resource, v domain.VolumeAttachment) bool {
	here := at(r, v.MountPath)
	return here == v.Volume || r != nil && here == "" && slices.ContainsFunc(r.Volumes, func(w domain.VolumeAttachment) bool { return w.Volume == v.Volume })
}

// at is the volume a resource has at a path. "": none.
func at(r *domain.Resource, path string) string {
	if r != nil {
		for _, v := range r.Volumes {
			if v.MountPath == path {
				return v.Volume
			}
		}
	}
	return ""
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
