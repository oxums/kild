package timetravel

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// How the data of a resource can go back.
const (
	WayMoment = "moment" // to any second its archive has
	WayPoints = "points"
	WayBackup = "backup" // to the last good backup before a moment
	WayNone   = "none"
)

// Stays is config.timeTravel of a resource that keeps its data when the environment goes back.
const Stays = "stays"

// Ability is what Kild can do with one resource that has data.
type Ability struct {
	Resource string              `json:"resourceId"`
	Name     string              `json:"name"`
	Kind     domain.ResourceKind `json:"kind"`
	Engine   string              `json:"engine,omitempty"`
	Way      string              `json:"way" enum:"moment,points,backup,none" doc:"moment: any second in windows. points: a point that was taken. backup: only its last good backup before a moment. none: Kild can't bring its data back."`
	Stays    bool                `json:"stays" doc:"A person marked it: it stays as it is when the environment goes back (config.timeTravel)."`
	Points   bool                `json:"points" doc:"A point can have its data."`
	Why      string              `json:"why,omitempty" doc:"With way none, and when points can't have it: why."`
	Fix      string              `json:"fix,omitempty"`
	Windows  []pitr.Window       `json:"windows" nullable:"false" doc:"Where any second can be reached."`
	Gaps     []pitr.Gap          `json:"gaps" nullable:"false"`
	Backups  []time.Time         `json:"backups" nullable:"false" doc:"With way backup: of when those are that it can go back to, newest first."`
}

// thing is a resource with data, and where that is.
type thing struct {
	Ability
	over    bool // its archive ended, and has no successor
	r       *domain.Resource
	holder  string                    // the resource whose volumes have the data: itself, or the group's primary
	volumes []domain.VolumeAttachment // its own; none for a key-value store
	held    []domain.VolumeAttachment // the holder's: what a point takes
	store   string                    // a key-value store: the instance it is on
	backups []*store.Backup           // that have data of it, newest first
	points  bool
	unsure  bool // whether a point can have its data is not known: something did not answer
	place   Place
}

// can is what a volume driver can do, or why it did not say.
type can struct {
	*volumev1.Capabilities
	err error
}

func marked(r *domain.Resource) bool {
	var s struct {
		Config struct {
			TimeTravel string `json:"timeTravel"`
		} `json:"config"`
	}
	return r != nil && json.Unmarshal(r.Spec, &s) == nil && s.Config.TimeTravel == Stays
}

// stays says that a resource keeps what it has: a person marked it. What a
// group is made of goes with its database.
func stays(doc *domain.Document, id string) bool {
	r := doc.Resources[id]
	if r != nil && r.HA != nil && r.HA.Of != "" {
		r = doc.Resources[r.HA.Of]
	}
	return marked(r)
}

const markIt = "or mark it in its Settings: stays as it is when going back"

// look says of every resource of doc that has data what Kild can do with it.
// The marks are read from now, the settings of today. What is in served has its
// volumes where that deployment has them, whatever the settings say. full: with
// its archive and its backups too, which a point does not need.
func (m *Manager) look(ctx context.Context, p *place, doc, now *domain.Document, served map[string]*domain.Deployment, full bool) ([]*thing, error) {
	var out []*thing
	var lines map[string]*pitr.Timeline
	var backups []*store.Backup
	var err error
	if full {
		if m.Archive != nil {
			if lines, err = m.Archive.Timelines(ctx, p.env.ID); err != nil {
				return nil, err
			}
		}
		if backups, err = m.backups(ctx, p.env.ID); err != nil {
			return nil, err
		}
	}
	caps := map[string]*can{}
	for _, id := range sortedIDs(doc) {
		r := doc.Resources[id]
		if r.Kind == domain.KindVolume || r.HA != nil && r.HA.Part != domain.HADatabase {
			continue
		}
		t := &thing{Ability: Ability{Resource: id, Name: r.Name, Kind: r.Kind, Way: WayNone, Windows: []pitr.Window{}, Gaps: []pitr.Gap{}, Backups: []time.Time{}}, r: r, holder: id, volumes: r.Volumes, held: r.Volumes}
		if now.Resources[id] != nil {
			t.Stays = stays(now, id)
		} else {
			t.Stays = stays(doc, id)
		}
		switch r.Kind {
		case domain.KindBucket:
			t.Why, t.Fix = "Kild has no earlier versions of the files in a bucket.", "Mark it in its Settings: stays as it is when going back."
		case domain.KindQueue:
			t.Why, t.Fix = "Kild has no earlier versions of a queue's messages.", "Mark it in its Settings: stays as it is when going back."
		case domain.KindVM:
			t.Why, t.Fix = "Kild can't take a virtual machine's disk back yet.", "Mark it in its Settings: stays as it is when going back."
		case domain.KindKV:
			inst, ok := m.Stores.BuiltInFor(p.proj.ID, p.env.ID, doc, r)
			if t.store = inst; t.store == "" {
				t.store = "builtin"
			}
			if t.points = ok; ok {
				t.Way = WayPoints
			} else {
				t.Why, t.Fix = "Its keys are in "+inst+", which can't copy one moment of a store.", "Move it to Kild's own key-value store, "+markIt+"."
			}
		default:
			if len(r.Volumes) == 0 {
				continue // settings and a version, which history has
			}
			m.volumes(ctx, p, doc, t, served, caps)
			if x := lines[id]; x != nil && t.Engine == "postgres" {
				t.over = len(x.Windows) > 0 && !slices.ContainsFunc(x.Windows, func(w pitr.Window) bool { return w.Live })
				t.Gaps = x.Gaps
				for _, w := range x.Windows {
					w.From = *whole(&w.From) // or its start, in the milliseconds of a browser, is not in it yet
					t.Way, t.Windows = WayMoment, append(t.Windows, w)
				}
			}
			for _, b := range backups {
				if b.ResourceID == id || t.Engine == "" && slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == b.ResourceID }) {
					t.backups = append(t.backups, b)
				}
			}
			if t.Engine != "" && len(r.Volumes) > 1 && len(t.Windows)+len(t.backups) > 0 {
				t.Way, t.Windows, t.Gaps, t.backups = WayPoints, []pitr.Window{}, []pitr.Gap{}, nil
				if !t.points {
					t.Way, t.Why = WayNone, t.Why+" Its archive and its backups fill only one of its volumes."
				}
			}
			if t.Way == WayNone {
				h := have{resource: id, volumes: t.volumes, engine: t.Engine != "", backups: t.backups}
				for _, b := range t.backups {
					if h.backup(func(at time.Time) bool { return !at.After(*b.FinishedAt) }) != nil { // with several volumes it takes one of each
						t.Way, t.Backups = WayBackup, append(t.Backups, *whole(b.FinishedAt))
					}
				}
			}
		}
		t.Points = t.points
		out = append(out, t)
	}
	return out, nil
}

// volumes says where a resource has its volumes and whether a point can have them.
func (m *Manager) volumes(ctx context.Context, p *place, doc *domain.Document, t *thing, served map[string]*domain.Deployment, caps map[string]*can) {
	if eng, _ := backup.Detect(t.r, ""); eng != nil {
		t.Engine = eng.Name
	}
	if t.r.HA != nil {
		if t.holder = m.Host.Primary(ctx, doc, t.Resource); doc.Resources[t.holder] != nil {
			t.held = doc.Resources[t.holder].Volumes
		}
	}
	var err error
	if d := served[t.holder]; d != nil && (!stopped(d) || ranOn(d, t.held)) {
		t.place, err = m.Host.Ran(ctx, d)
	} else {
		t.place, err = m.Host.Where(ctx, p.env, doc, t.holder)
	}
	if err != nil {
		t.unsure, t.Why, t.Fix = true, "Kild can't tell where its volumes are: "+asProblem(err, "", "").Why, "Fix that, "+markIt+"."
		return
	}
	if t.points, t.Why, t.Fix = m.snapshots(ctx, t, caps); t.points {
		t.Way = WayPoints
	}
}

// snapshots says whether a driver can take the volumes of t at one moment.
func (m *Manager) snapshots(ctx context.Context, t *thing, caps map[string]*can) (ok bool, why, fix string) {
	if t.place.Named {
		return false, "Its volumes are Docker's own, and Docker can't take snapshots of them.", "Run it on a container backend that uses a volume driver with snapshots (btrfs or ZFS), " + markIt + "."
	}
	c := caps[t.place.Driver]
	if c == nil {
		c = &can{}
		caps[t.place.Driver] = c // one that is away is asked once, not for every resource
		v, err := m.Host.Volumes(t.place.Driver)
		if err == nil {
			var res *connect.Response[volumev1.GetCapabilitiesResponse]
			if res, err = v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{})); err == nil {
				c.Capabilities = res.Msg.GetCapabilities()
			}
		}
		c.err = err
	}
	switch {
	case c.err != nil:
		t.unsure = true
		return false, "Its volume driver " + t.place.Name + " does not answer: " + strings.TrimSuffix(plain(c.err).Error(), ".") + ".", "Look at it under Settings, Components, " + markIt + "."
	case !c.GetSnapshots():
		return false, "It is on a volume without snapshots (" + t.place.Name + ").", "Move it to btrfs or ZFS, " + markIt + "."
	case t.Engine != "" && len(t.held) > 1 && !c.GetSnapshotAtomic():
		return false, fmt.Sprintf("It has %d volumes, and %s can't take them in one step. A database needs all of its files from the same moment.", len(t.held), t.place.Name),
			"Give it one volume, or use ZFS on a machine with the newest agent, " + markIt + "."
	}
	return true, "", ""
}

// backups are the good backups of an environment that hold data a run can bring
// back (dumps, archives of files), newest first.
func (m *Manager) backups(ctx context.Context, envID string) ([]*store.Backup, error) {
	var out []*store.Backup
	for p := (store.Page{Limit: 1000}); ; {
		l, err := m.Store.ListBackups(ctx, store.BackupFilter{EnvironmentID: envID, States: []store.BackupState{store.BackupSucceeded}}, p)
		if err != nil {
			return nil, err
		}
		for _, b := range l.Items {
			if b.Method != backup.MethodBase && b.Method != backup.MethodMachine && b.FinishedAt != nil {
				out = append(out, b)
			}
		}
		if p.After = l.Next; p.After == "" {
			break
		}
	}
	slices.SortStableFunc(out, func(a, b *store.Backup) int { return b.FinishedAt.Compare(*a.FinishedAt) })
	return out, nil
}
