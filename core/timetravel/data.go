package timetravel

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Which volume has which data. A run puts a new volume in the place of another,
// so the same data is in one after the other, and the ones out of use stay for a
// while. The settings of another day name the volumes of that day. Each run
// writes down where all data is after it, and what people do since is in the
// settings: that says which volume has the data of any day now.

// mount is a place for a volume: what mounts it, and where.
type mount struct {
	Resource string `json:"resource"`
	Path     string `json:"path"`
}

// data is what one volume has after the other.
type data struct {
	Volume string `json:"volume"`           // the one that has it
	Places []spot `json:"places,omitempty"` // where it was mounted, the last place at the end
	Out    bool   `json:"out,omitempty"`    // a run took it out of use
}

// spot is a place with the last settings that had the data there.
type spot struct {
	mount
	Revision int64 `json:"revision"`
}

// last is where it is mounted, or was last.
func (d data) last() spot {
	if len(d.Places) == 0 {
		return spot{}
	}
	return d.Places[len(d.Places)-1]
}

// at is the last revision that had it at a place. 0: none.
func (d data) at(place mount) int64 {
	for _, p := range d.Places {
		if p.mount == place {
			return p.Revision
		}
	}
	return 0
}

// layout is where the data of an environment is, by the volume each was in
// first. No two are in the same one.
type layout map[string]data

// of says which data a volume has. What no run knows has its own.
func (l layout) of(volume string) string {
	for key, d := range l {
		if d.Volume == volume {
			return key
		}
	}
	return volume
}

// change is after somebody changed the settings to doc. A volume that is out of
// use and is attached by hand is data of its own from then on.
func (l layout) change(doc *domain.Document, revision int64) {
	keys := make(map[string]string, len(l))
	for key, d := range l {
		keys[d.Volume] = key
	}
	for id, r := range doc.Resources {
		if r == nil {
			continue
		}
		for _, v := range r.Volumes {
			key, known := keys[v.Volume]
			if !known {
				if key = v.Volume; doc.Resources[l[key].Volume] != nil { // else its data is gone, and this is what is left of it
					key = fmt.Sprintf("%s@%d", v.Volume, revision)
				}
			}
			d, place := l[key], mount{id, v.MountPath}
			if d.Out {
				d.Places = nil
			}
			d.Places = append(slices.DeleteFunc(slices.Clone(d.Places), func(p spot) bool { return p.mount == place }), spot{place, revision})
			d.Volume, d.Out = v.Volume, false
			l[key] = d
		}
	}
}

// today is the volume that has the data one had at a place, as then says. "":
// nobody knows. Going by the data and not by the place, it is not the one that
// somebody only looks into, and not another one that has the place by now.
func (l layout) today(then layout, volume string, place mount) string {
	d := l[then.of(volume)]
	x := l[l.of(volume)]
	if x.Volume != volume || x.Out { // it is out of use
		return d.Volume
	}
	// But the very one, when somebody put it back there after that, or uses only
	// that. One that is mounted beside the data is only looked into.
	now, was := x.last(), d.at(place)
	only := now.Revision > d.last().Revision
	if d.Out || x.at(place) > was && (only || was > 0) || only && d.at(now.mount) > 0 {
		return volume
	}
	return d.Volume
}

// lay is where the data is after a run wrote the settings next. then and now
// say where it was at the moment and right before, ran and doc are the settings
// of both, those of the moment as they ran.
func (r *run) lay(then, now layout, ran, doc, next *domain.Document, kept func(id string) bool, revision int64) layout {
	came := map[string]string{} // volume → the new one that has its data
	for _, it := range r.Items {
		for _, c := range it.Copies {
			came[first(c.Place, c.Volume)] = c.New
		}
	}
	out := maps.Clone(now)
	if r.What == OnlyData {
		for key, d := range out {
			if v := came[d.Volume]; v != "" {
				out[key] = data{Volume: v} // it was nowhere yet: its places are not those of the one before
			}
		}
		return out.settle(now, next, revision)
	}
	for key, d := range out {
		d.Out = d.Out || mounted(doc, d.Volume) && !kept(ownerOf(doc, d.Volume))
		out[key] = d
	}
	then = maps.Clone(then)
	for _, id := range sortedIDs(ran) { // never mounted by then
		if key := then.of(id); spare(ran, id) && then[key].Volume == "" {
			then[key] = data{Volume: id}
		}
	}
	for key, d := range then {
		if d.Out || kept(ownerOf(ran, d.Volume)) || kept(ownerOf(doc, now[key].Volume)) {
			continue
		}
		if v := came[d.Volume]; v != "" {
			d.Volume, d.Places = v, nil
		} else if !spare(ran, d.Volume) || next.Resources[d.Volume] == nil {
			continue // it does not come back
		} // else nothing used it then: it lies there again, with what is in it
		out.put(key, d)
	}
	return out.settle(now, next, revision)
}

// undo is where the data is after an undo wrote the settings next. was and l
// say where it was right before the run and right before the undo, doc and now
// are the settings of both, and made is what the run made and the undo takes out of use.
func (l layout) undo(was layout, doc, now, next *domain.Document, kept func(id string) bool, made []old, revision int64) layout {
	out, was := maps.Clone(l), maps.Clone(was)
	for key, d := range l {
		if _, ok := was[key]; ok {
			continue
		}
		// All of its places are since the run, and what does not stay is undone.
		d.Places = slices.DeleteFunc(slices.Clone(d.Places), func(p spot) bool { return !kept(p.Resource) })
		if was.of(key) == key && doc.Resources[key] != nil { // nothing mounted it by then: its data was in its first one
			was[key] = data{Volume: key, Places: d.Places}
		} else { // what somebody added or used by hand stays theirs
			d.Out = d.Out || slices.ContainsFunc(made, func(o old) bool { return o.Volume == d.Volume })
			out[key] = d
		}
	}
	for key, d := range was {
		if !kept(ownerOf(doc, d.Volume)) && !kept(ownerOf(now, l[key].Volume)) {
			out.put(key, d)
		}
	}
	return out.settle(l, next, revision)
}

// put says where some data is. Whatever was said to be in that volume is not.
func (l layout) put(key string, d data) {
	maps.DeleteFunc(l, func(_ string, x data) bool { return x.Volume == d.Volume })
	l[key] = d
}

// settle is l with the settings that a run wrote. What had data before that and
// has none by now is out of use.
func (l layout) settle(before layout, next *domain.Document, revision int64) layout {
	for _, d := range before {
		if _, ok := l[d.Volume]; !ok && l.of(d.Volume) == d.Volume {
			d.Out = true
			l[d.Volume] = d
		}
	}
	l.change(next, revision)
	maps.DeleteFunc(l, func(_ string, d data) bool { return next.Resources[d.Volume] == nil })
	return l
}

// left is where the data was after the last run until a revision, as that wrote
// it down, and the revision that did. 0: there was none.
func left(runs []*run, number int64) (from int64, l layout) {
	for _, r := range runs {
		if n := r.Work.After; from < n && n <= number {
			from, l = n, r.Work.Data
		}
		if n := r.Work.Back; from < n && n <= number {
			from, l = n, r.Work.Undone
		}
	}
	return from, l
}

// layoutAt is where the data was with the settings of a revision. Before the
// first run, each volume has its own, and that is empty.
// shortcut: reads all settings since the last run, about 0.8 s for 1000 changes; write the layout down with each change when that gets too slow.
func layoutAt(ctx context.Context, st store.Ops, envID string, runs []*run, number int64) (layout, error) {
	from, l := left(runs, number)
	if from == 0 {
		return layout{}, nil
	}
	out := layout{}
	maps.Copy(out, l)
	const some = 50
	for from++; from <= number; from += some {
		revs, err := st.RevisionsSince(ctx, envID, min(from+some-1, number), time.Time{}, some)
		if err != nil {
			return nil, err
		}
		for _, rev := range slices.Backward(revs) {
			if rev.Number >= from {
				out.change(rev.Document, rev.Number)
			}
		}
		if len(revs) == 0 || revs[0].Number < from+some-1 {
			break
		}
	}
	return out, nil
}

// layouts say where the data was with the settings of a revision, and where it
// is with now, the settings of head.
func layouts(ctx context.Context, st store.Ops, envID string, runs []*run, number, head int64, now *domain.Document) (was, is layout, err error) {
	if was, err = layoutAt(ctx, st, envID, runs, number); err != nil {
		return nil, nil, err
	}
	if is, err = layoutAt(ctx, st, envID, runs, head); err != nil {
		return nil, nil, err
	}
	is.change(now, head)
	return was, is, nil
}
