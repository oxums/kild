package timetravel

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// What really ran at a moment. The settings of then can be ahead of it: somebody
// had applied them, and their deployment was only about to start, failed, or was
// never made. Going back there has to bring back what worked. So what only a
// deployment brings into effect (a version, variables, volumes) is as the one
// that served had it, and what takes effect at once (addresses, who may open it)
// is as of then.

// then is what a resource ran at the moment.
type then struct {
	Deployment string `json:"deployment"`
	Revision   int64  `json:"revision"`         // the settings it was made from
	Ahead      bool   `json:"ahead,omitempty"`  // those of the moment are others
	Behind     bool   `json:"behind,omitempty"` // a newer deployment did not serve, or somebody had rolled it back
	Paused     bool   `json:"paused,omitempty"` // it is made, and doesn't start until somebody resumes it
	Crashed    bool   `json:"crashed,omitempty"`
	Stopped    bool   `json:"stopped,omitempty"` // somebody had ended it for good
	Image      Image  `json:"image,omitempty"`
}

// idle says that a resource did not run at the moment, so it is not started. It
// had never run by then, had crashed, or somebody had stopped it.
func (t then) idle() bool { return t.Deployment == "" || t.Crashed || t.Stopped }

// ranAt is served, the answer of Store.DeploymentsAt, beside the settings of that moment.
func ranAt(rev *domain.Revision, served map[string]*domain.Deployment) map[string]then {
	out := map[string]then{}
	for id, d := range served {
		t := then{Deployment: d.ID, Revision: d.Revision, Behind: d.Behind || d.RollbackOf != "", Paused: d.State == domain.DeployPaused, Crashed: crashed(d), Stopped: stopped(d)}
		if r := rev.Document.Resources[id]; r != nil && d.Revision != rev.Number && !t.Stopped { // that one had nothing left to be ahead of
			t.Ahead = t.Behind || !sameJSON(deploy.ReadSnapshot(d).Resource, r)
		}
		out[id] = t
	}
	return out
}

// The states DeploymentsAt gives a deployment: how it was at that moment.
func crashed(d *domain.Deployment) bool  { return d.State == domain.DeployCrashed }
func stopped(d *domain.Deployment) bool  { return d.State == domain.DeployRemoved }
func pausedAt(d *domain.Deployment) bool { return d.State == domain.DeployPaused }

// lastOf is what serves in an environment now, or did last. Whatever the clock
// says: somebody may have set it back.
func (m *Manager) lastOf(ctx context.Context, envID string) (map[string]*domain.Deployment, error) {
	return m.Store.DeploymentsAt(ctx, envID, m.now().AddDate(100, 0, 0))
}

// ranOn says that a deployment has one of volumes.
func ranOn(d *domain.Deployment, volumes []domain.VolumeAttachment) bool {
	return d != nil && slices.ContainsFunc(deploy.ReadSnapshot(d).Volumes, func(x deploy.Mount) bool {
		return slices.ContainsFunc(volumes, func(v domain.VolumeAttachment) bool { return v.Volume == x.VolumeID })
	})
}

// everRan says that something had run on a volume by the moment: whichever
// service that was, and whatever served then. One that was made paused serves,
// and may never have run.
func (m *Manager) everRan(ctx context.Context, d *draft, v domain.VolumeAttachment) (bool, error) {
	if d.on == nil {
		on := map[string][]string{}
		if err := eachDeployment(ctx, m.Store, store.DeploymentFilter{EnvironmentID: d.p.env.ID}, func(x *domain.Deployment) bool {
			if s := d.served[x.ResourceID]; !x.CreatedAt.After(d.asOf) || s != nil && s.ID == x.ID { // that one was there, whatever a clock that was set back says
				for _, v := range deploy.ReadSnapshot(x).Volumes {
					on[v.VolumeID] = append(on[v.VolumeID], x.ID)
				}
			}
			return true
		}); err != nil {
			return false, err
		}
		d.on = on
	}
	for _, id := range d.on[v.Volume] {
		list, err := m.Store.ListDeploymentTransitions(ctx, id)
		if err != nil || slices.ContainsFunc(list, func(t *domain.DeploymentTransition) bool { return t.To == domain.DeployActive && !t.At.After(d.asOf) }) {
			return err == nil, err
		}
	}
	return false, nil
}

// restorer finds when a restore or a guided upgrade had filled a volume. The zero
// time: none did.
type restorer func(volume string) (time.Time, error)

// restorers reads the restores once, and only when somebody asks.
func (m *Manager) restorers(ctx context.Context, envID string) restorer {
	read := sync.OnceValues(func() (map[string]time.Time, error) {
		out := map[string]time.Time{}
		for p := (store.Page{Limit: 500}); ; {
			l, err := m.Store.ListRestores(ctx, store.RestoreFilter{EnvironmentID: envID}, p)
			if err != nil {
				return nil, err
			}
			for _, r := range l.Items {
				out[r.StagedVolumeID] = r.UpdatedAt
				if n := len(r.Steps); r.Purpose == backup.PurposeUpgrade && n > 0 && r.Steps[n-1].FinishedAt != nil { // it is saved again when the old volume is deleted
					out[r.StagedVolumeID] = *r.Steps[n-1].FinishedAt
				}
			}
			if p.After = l.Next; p.After == "" {
				return out, nil
			}
		}
	})
	return func(volume string) (time.Time, error) {
		list, err := read()
		return list[volume], err
	}
}

// maker finds the copy a run made a volume as. nil: no run did.
type maker func(volume string) (*Item, *Copy, error)

// makers reads the runs once, and only when somebody asks.
func (m *Manager) makers(ctx context.Context, envID string) maker {
	runs := sync.OnceValues(func() ([]*run, error) { return all[run](ctx, m.Store, KindRun) }) // a copy's run belongs to the environment it was made of
	return func(volume string) (*Item, *Copy, error) {
		list, err := runs()
		for _, r := range list {
			for _, it := range r.Items {
				for i := range it.Copies {
					if r.Into == envID && it.Copies[i].New == volume {
						return it, &it.Copies[i], nil
					}
				}
			}
		}
		return nil, nil, err
	}
}

// reader is the deployment that can use what is on volumes: the last one that
// ran. When it had been stopped and a run brought its data back since, on new
// volumes, it is the one that data was read as. nil: nobody knows.
func (m *Manager) reader(ctx context.Context, made maker, last *domain.Deployment, volumes []domain.VolumeAttachment) (*domain.Deployment, error) {
	if last != nil && !stopped(last) || ranOn(last, volumes) {
		return last, nil
	}
	for _, v := range volumes {
		it, _, err := made(v.Volume)
		if err != nil {
			return nil, err
		}
		if it == nil || it.Deployment == "" {
			continue
		}
		if d, err := m.Store.GetDeployment(ctx, it.Deployment); !errors.Is(err, store.ErrNotFound) {
			return d, err
		}
	}
	return nil, nil
}

// filled says whether volumes that what served at the moment had not run on had
// data all the same: something ran on them before, or a run or a restore had put
// it there. When nobody can tell, nobody says that they were empty.
func (m *Manager) filled(ctx context.Context, d *draft, c *choice, points []*Point) (bool, error) {
	for _, v := range c.volumes {
		if _, x, err := d.made(v.Volume); err != nil || x != nil && !x.empty() { // the settings only have a run's copy once its data is in it
			return true, err
		}
		if at, err := d.restored(v.Volume); err != nil || !at.IsZero() { // nor a restore's
			return true, err
		}
		if ran, err := m.everRan(ctx, d, v); err != nil || ran {
			return true, err
		}
		if c.t.place.Named {
			continue // shortcut: Docker does not say of its own volumes when they were made, and only a start that failed can have left something there; ask the backend once it can tell
		}
		x, err := m.volume(ctx, c.t.place.Driver, d.p.env.ID, v.Volume)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		there := err == nil && x != nil && x.CreatedAtMs <= d.At.UnixMilli()
		if err == nil && !there && !slices.ContainsFunc(points, func(p *Point) bool {
			return p.State == PointDone && !p.At.After(d.At) && slices.ContainsFunc(p.Parts, func(x Part) bool { return x.Resource == c.t.Resource && x.Volume == v.Volume })
		}) {
			continue
		}
		if there && c.h.engine { // a service's files can be somebody's all the same
			if own, err := m.ownStart(ctx, d.p.env.ID, c.t.Resource, v, x); err != nil {
				return false, err
			} else if own {
				continue
			}
		}
		return true, nil
	}
	return false, nil
}

// ownStart says that a start of the resource made a volume. When none ran on it,
// that start failed, and what a database leaves then is no data. A restore and a
// copy leave their mark on a volume, and one that was another service's is older
// than every deployment of this one with it.
func (m *Manager) ownStart(ctx context.Context, envID, resID string, v domain.VolumeAttachment, at *volumev1.Volume) (own bool, err error) {
	if at.Labels[backup.LabelBackup] != "" || at.Labels[labelSnapshot] != "" {
		return false, nil
	}
	err = eachDeployment(ctx, m.Store, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID}, func(x *domain.Deployment) bool {
		own = x.CreatedAt.UnixMilli() <= at.CreatedAtMs && ranOn(x, []domain.VolumeAttachment{v})
		return !own
	})
	return own, err
}

// eachDeployment goes through deployments, newest first, until next is false.
func eachDeployment(ctx context.Context, st store.Ops, f store.DeploymentFilter, next func(x *domain.Deployment) bool) error {
	for p := (store.Page{Limit: 200}); ; {
		l, err := st.ListDeployments(ctx, f, p)
		if err != nil {
			return err
		}
		for _, x := range l.Items {
			if !next(x) {
				return nil
			}
		}
		if p.After = l.Next; p.After == "" {
			return nil
		}
	}
}

// storeAt is the store a key-value resource had its keys in with the settings of
// a revision: runs in place change both at once, and so do their undos. What was
// copied from another store is from before or after such a change, not from the
// past of this one. "": no run ever changed it.
func storeAt(runs []*run, res string, revision int64) (id string) {
	type change struct {
		revision int64
		was, is  string
	}
	var list []change
	for _, r := range runs {
		it := r.item(res)
		if r.Work.After == 0 || it == nil || it.Kind != domain.KindKV || len(it.Copies) == 0 {
			continue
		}
		before, made := "", it.Copies[0].New
		if rec := r.Work.Stores[res]; rec != nil {
			before = rec.StoreID()
		}
		list = append(list, change{r.Work.After, before, made})
		if r.Work.Back != 0 && !slices.ContainsFunc(r.Work.Old, func(o old) bool { return o.Store != "" && o.Store == before }) { // else it stayed as it was at the undo
			list = append(list, change{r.Work.Back, made, before})
		}
	}
	slices.SortFunc(list, func(a, b change) int { return cmp.Compare(a.revision, b.revision) })
	for i, c := range list {
		if i == 0 {
			id = c.was
		}
		if c.revision <= revision {
			id = c.is
		}
	}
	return id
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// asRan is the settings of rev as they ran, and the resources that had others.
// It is the same each time for the same ran, so a run needs no copy of it.
func (m *Manager) asRan(ctx context.Context, rev *domain.Revision, ran map[string]then) (*domain.Document, []string, error) {
	docs := map[int64]*domain.Document{rev.Number: rev.Document}
	of := func(n int64) (*domain.Document, error) { // one query for each revision, and only for those that are needed
		if docs[n] == nil {
			x, err := m.Store.GetRevision(ctx, rev.EnvironmentID, n)
			if err != nil {
				return nil, err
			}
			docs[n] = x.Document
		}
		return docs[n], nil
	}
	next, older := rev.Document.Clone(), []string{}
	for _, id := range sortedIDs(rev.Document) {
		if !ran[id].Ahead {
			continue
		}
		old, err := of(ran[id].Revision)
		if err != nil {
			return nil, nil, err
		}
		x := m.Host.AsRan(rev.Document, old, id, ran[id].Behind)
		if x == nil {
			continue
		}
		next.Resources[id], older = x, append(older, id)
		for _, v := range x.Volumes {
			if o := old.Resources[v.Volume]; o != nil && next.Resources[v.Volume] == nil { // the newer settings had given it up
				o = clone(o)
				ungrouped(o, old)
				o.Name = freeName(next, o.Name)
				next.Resources[v.Volume] = o
			}
			for other, r := range next.Resources { // or promised it to something that had never run with it
				if t, served := ran[other]; other != id && (!served || t.Stopped) {
					r.Volumes = slices.DeleteFunc(r.Volumes, func(a domain.VolumeAttachment) bool { return a.Volume == v.Volume })
				}
			}
		}
	}
	for _, s := range shelves {
		for _, id := range sortedIDs(rev.Document) {
			if !ran[id].Ahead {
				continue
			}
			old, err := of(ran[id].Revision)
			if err != nil {
				return nil, nil, err
			}
			for _, key := range s.used(old, id) {
				was, had := s.get(old, key)
				is, has := s.get(rev.Document, key)
				if !had || has && (sameJSON(was, is) || !ran[id].Behind) { // one that changed without a deployment is as of then: that deployed nobody
					continue
				}
				alone := true
				for other, t := range ran { // it has one value for all: the old one only if nobody ran with another
					if !has || t.Stopped || rev.Document.Resources[other] == nil {
						continue
					}
					doc, err := of(t.Revision)
					if err != nil {
						return nil, nil, err
					}
					if x, _ := s.get(doc, key); slices.Contains(s.used(doc, other), key) && !sameJSON(x, was) {
						alone = false
					}
				}
				if alone {
					s.put(next, key, old)
					older = appendOnce(older, id)
				}
			}
		}
	}
	return next, older, nil
}

// shelf is what resources of an environment share.
type shelf struct {
	used func(doc *domain.Document, id string) []string
	get  func(doc *domain.Document, key string) (any, bool)
	put  func(next *domain.Document, key string, from *domain.Document)
}

var shelves = []shelf{{
	used: func(doc *domain.Document, id string) []string { // shortcut: not what a shared variable takes from another one; follow those when somebody needs it
		if doc.Resources[id] == nil {
			return nil
		}
		out := slices.Clone(doc.Resources[id].SharedVariables)
		vars.NewResolver(doc).Edges(id, func(_, to string) {
			if key, ok := strings.CutPrefix(to, vars.SharedOwner+"/"); ok {
				out = appendOnce(out, key)
			}
		})
		return out
	},
	get: func(doc *domain.Document, key string) (any, bool) { v, ok := doc.SharedVariables[key]; return v, ok },
	put: func(next *domain.Document, key string, from *domain.Document) {
		if next.SharedVariables == nil {
			next.SharedVariables = map[string]domain.Variable{}
		}
		next.SharedVariables[key] = from.SharedVariables[key]
	},
}, {
	used: func(doc *domain.Document, id string) (out []string) {
		if doc.Resources[id] == nil {
			return nil
		}
		for _, f := range doc.Resources[id].Files {
			if f.Shared != "" {
				out = appendOnce(out, f.Shared)
			}
		}
		return out
	},
	get: func(doc *domain.Document, key string) (any, bool) { v, ok := doc.SharedFiles[key]; return v, ok },
	put: func(next *domain.Document, key string, from *domain.Document) {
		if next.SharedFiles == nil {
			next.SharedFiles = map[string]domain.SharedFile{}
		}
		next.SharedFiles[key] = from.SharedFiles[key]
	},
}}
