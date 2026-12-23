package pgha

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// kindGroup is the record of a group; its id is the database's resource id.
const kindGroup = "pgha.group"

// Levels: what a group survives.
const (
	Automatic = "automatic" // three machines or more: it fails over by itself
	Manual    = "manual"    // two machines: a person presses Promote
	Process   = "process"   // one machine: a crashed process, not a dead machine
)

// Part is one member or voter.
type Part struct {
	ID     string `json:"id"`     // its resource
	Name   string `json:"name"`   // its name on the private network
	Volume string `json:"volume"` // its volume's resource
	Node   string `json:"node"`
	Site   string `json:"site,omitempty"` // its machine's region
}

// Shape is what a group looks like. A change makes a new one next to the old
// one, with voters, an authority and a password of its own, so that whatever is
// left of the old one can neither vote nor be taken for the primary (seat.go).
type Shape struct {
	Gen     int    `json:"gen"`
	Level   string `json:"level"`
	Sync    bool   `json:"sync"`
	Seed    string `json:"seed"` // the member that has the data and starts first
	Members []Part `json:"members"`
	Voters  []Part `json:"voters"`
	Proxies int    `json:"proxies"` // copies of each proxy, one a machine
	Image   string `json:"image"`
	Major   int    `json:"major"`
	Secret  string `json:"secret"`          // sealed keys
	Fixed   string `json:"fixed,omitempty"` // the settings that only a new shape takes over, as a hash
	// CertsUntil is when the first certificate ends.
	CertsUntil time.Time         `json:"certsUntil"`
	User       string            `json:"user"`            // Postgres' superuser
	DataDir    string            `json:"dataDir"`         // of the member the database began as
	Params     map[string]string `json:"params"`          // server parameters Patroni has to know, or it falls back to its own
	Slots      []string          `json:"slots,omitempty"` // physical slots that follow the primary (the continuous archive's)
	// Unmet are the members that have data from before this shape and did not start in it yet (meet).
	Unmet map[string]*Unmet `json:"unmet,omitempty"`
}

// Unmet is what is known of the data of a member that waits.
type Unmet struct {
	// Since is the first timeline of the group that began without it. When the
	// member has that one, or a later one, it made its own. 0: nobody leads yet.
	Since   int    `json:"since,omitempty"`
	Apart   bool   `json:"apart,omitempty"`   // it has its own, and pgha.fresh_copy is off
	Trouble string `json:"trouble,omitempty"` // why Kild could not look at its data the last time
}

// strangers are the members of the next shape that have data from before it.
func (g *Group) strangers(next *Shape, had func(volume string) bool) map[string]*Unmet {
	since := func(p Part) int { // one that did not start in an older shape either missed more
		shapes := []*Shape{&g.Shape}
		if g.Op != nil && g.Op.Was != nil {
			shapes = append(shapes, g.Op.Was)
		}
		for _, s := range shapes {
			if q, u := s.member(p.ID), s.Unmet[p.ID]; q != nil && u != nil && q.Volume == p.Volume {
				return u.Since
			}
		}
		return 0
	}
	out := map[string]*Unmet{}
	for _, p := range next.Members {
		if p.ID == next.Seed || !had(p.Volume) {
			continue
		}
		n, seed := since(p), since(*next.member(next.Seed))
		if n == 0 || seed > 0 && seed < n { // what the seed missed is not the group's any more, so the others are the ones that parted
			n = seed
		}
		out[p.ID] = &Unmet{Since: n}
	}
	return out
}

// began writes down the timeline a new shape starts with.
//
// shortcut: a seed that led, restarted and led again before Kild saw it has a
// later one. A member whose own timeline lies between the two is only found when
// it gets nothing (unstick).
func (s *Shape) began(timeline int) {
	for _, u := range s.Unmet {
		if u.Since == 0 {
			u.Since = timeline
		}
	}
}

func (s *Shape) member(id string) *Part {
	if i := slices.IndexFunc(s.Members, func(p Part) bool { return p.ID == id }); i >= 0 {
		return &s.Members[i]
	}
	return nil
}

func (s *Shape) named(name string) *Part {
	if i := slices.IndexFunc(s.Members, func(p Part) bool { return p.Name == name }); i >= 0 {
		return &s.Members[i]
	}
	return nil
}

// needed is how many voters have to agree.
func (s *Shape) needed() int { return len(s.Voters)/2 + 1 }

// Group is a group's record. Nothing in it is a secret in the clear.
type Group struct {
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name"`  // what its parts are named after
	Host          string `json:"host"`  // the database's hostname, which goes to the primary
	Ready         bool   `json:"ready"` // the conversion got as far as a primary of the group's own
	Shape
	Proxy    string `json:"proxy"`
	Reader   string `json:"reader"`
	ReadHost string `json:"readHost,omitempty"` // the reader's hostname

	Top      int       `json:"top,omitempty"`      // the highest generation there was, when an older one came back
	Revision int64     `json:"revision,omitempty"` // of the project, that brought this shape: older deployments are another shape's
	Primary  string    `json:"primary"`            // the last one seen, a member's resource
	Timeline int       `json:"timeline,omitempty"`
	MovedAt  time.Time `json:"movedAt,omitzero"`   // when it became that, planned or not
	Sent     string    `json:"sent,omitempty"`     // the shared configuration the members have, as a hash
	Failover *Failover `json:"failover,omitempty"` // the last one

	ConvertedAt    time.Time  `json:"convertedAt,omitzero"`
	RevertUntil    *time.Time `json:"revertUntil,omitempty"` // nil with ConvertedAt set: always
	BackupID       string     `json:"backupId,omitempty"`
	FromDeployment string     `json:"fromDeployment,omitempty"` // what ran before

	Next *Shape `json:"next,omitempty"` // what Op is making
	Op   *Op    `json:"op,omitempty"`   // what runs now
	Last *Op    `json:"last,omitempty"` // what ran last

	Bad      string    `json:"bad,omitempty"` // what is wrong, since BadSince
	BadSince time.Time `json:"badSince,omitzero"`
	Told     bool      `json:"told,omitempty"` // people were notified of it
	// Pending are parts that have to start anew, for new limits, or to read new
	// certificates that their container backend can't write in place.
	Pending   []string `json:"pending,omitempty"`
	Renew     bool     `json:"renew,omitempty"`     // the replication password has to change (Rotate)
	CertsTold bool     `json:"certsTold,omitempty"` // people know that a renewal does not work
	Trash     waste    `json:"trash,omitempty"`

	version time.Time // of the record this was read from
}

// waste are volumes that nothing in the project uses any more, each with the
// part that had it and may still be stopping ("": nothing).
type waste map[string]string

func (g *Group) discard(w waste) {
	if g.Trash == nil {
		g.Trash = waste{}
	}
	maps.Copy(g.Trash, w)
}

// Failover is one change of the primary that nobody asked for.
type Failover struct {
	At   time.Time `json:"at"`
	From string    `json:"from"`
	To   string    `json:"to"`
}

// keys are a shape's secrets, sealed in Shape.Secret.
type keys struct {
	Password string `json:"password"`       // of the role kild_ha
	Next     string `json:"next,omitempty"` // the password that takes its place (watch.go)
	CA       []byte `json:"ca"`             // PEM
	CAKey    []byte `json:"caKey"`
}

func (m *Manager) seal(ctx context.Context, st store.Ops, g *Group, k *keys) (string, error) {
	b, err := json.Marshal(k)
	if err != nil {
		return "", err
	}
	s, err := m.Store.Sealer().Seal(ctx, st, secrets.Project(g.ProjectID), "pgha/"+g.ResourceID, b)
	if err != nil {
		return "", fmt.Errorf("seal the group's keys: %w", err)
	}
	return s, nil
}

func (m *Manager) open(ctx context.Context, st store.Ops, g *Group, s *Shape) (*keys, error) {
	b, err := m.Store.Sealer().Open(ctx, st, "pgha/"+g.ResourceID, s.Secret)
	if err != nil {
		return nil, fmt.Errorf("open the keys of %s's group with the master key: %w. Restore the master key this database was written with (kild import, or the recovery key)", g.Name, err)
	}
	var k keys
	return &k, json.Unmarshal(b, &k)
}

// get reads a group; nil when the database is not one.
func (m *Manager) get(ctx context.Context, st store.Ops, resID string) (*Group, error) {
	r, err := st.GetRecord(ctx, kindGroup, resID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return groupOf(r)
}

func groupOf(r *store.Record) (*Group, error) {
	g := &Group{version: r.UpdatedAt}
	if err := json.Unmarshal(r.Data, g); err != nil {
		return nil, fmt.Errorf("the record of group %s can't be read: %w", r.ID, err)
	}
	return g, nil
}

// all lists the groups.
func (m *Manager) all(ctx context.Context) ([]*Group, error) {
	var out []*Group
	for after := ""; ; {
		page, err := m.Store.ListRecords(ctx, store.RecordFilter{Kind: kindGroup}, store.Page{After: after, Limit: 200})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Items {
			g, err := groupOf(r)
			if err != nil {
				m.Logger.Error("a group is left alone", "err", err)
				continue
			}
			out = append(out, g)
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

func put(ctx context.Context, tx store.Ops, g *Group) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: kindGroup, ID: g.ResourceID, Scope: "environment", ScopeID: g.EnvironmentID, Data: b})
}

// change edits a group's record as it is now. edit returns false to leave it alone.
func (m *Manager) change(ctx context.Context, resID string, edit func(tx store.Tx, g *Group) (bool, error)) (*Group, error) {
	var out *Group
	err := m.Store.Tx(ctx, func(tx store.Tx) error {
		g, err := m.get(ctx, tx, resID)
		if err != nil {
			return err
		}
		if g == nil {
			return errGone
		}
		out = g
		ok, err := edit(tx, g)
		if err != nil || !ok {
			return err
		}
		return put(ctx, tx, g)
	})
	return out, err
}

var errGone = fmt.Errorf("%w: the group is gone", store.ErrNotFound)

// roleName is the role members copy and rewind with.
const roleName = "kild_ha"

// host is a part's address on the private network.
func host(name string) string { return name + ".internal" }

// newID makes a resource id.
func newID() string { return domain.NewID(domain.PrefixResource) }
