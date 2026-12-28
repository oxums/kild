package pgha

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// What a person may do to the parts of a group. Every revision that is not
// made here goes through Edited, every deployment through Busy.

func (m *Manager) ofEnvironment(ctx context.Context, tx store.Ops, envID string) (map[string]*Group, error) {
	page, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindGroup, Scope: "environment", ScopeIDs: []string{envID}}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	out := map[string]*Group{}
	for _, r := range page.Items {
		g, err := groupOf(r)
		if err != nil {
			return nil, err
		}
		out[g.ResourceID] = g
	}
	return out, nil
}

// Edited checks a revision a person makes, in its transaction. What a group
// keeps together can't be changed part by part. When a database leaves the
// project its group goes with it: the document without it is returned then, nil otherwise.
func (m *Manager) Edited(ctx context.Context, tx store.Tx, envID string, before, after *domain.Document) (*domain.Document, error) {
	groups, err := m.ofEnvironment(ctx, tx, envID)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, d := range []*domain.Document{before, after} {
		for id := range d.Resources {
			ids[id] = true
		}
	}
	var gone []*Group
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		b, a := before.Resources[id], after.Resources[id]
		if a != nil && a.InHA() && !same(a.HA, haOfPart(b)) {
			return nil, conflict("part_of_group", a.Name+" can't be made a part of a group by hand", "Its ha field belongs to Kild, which makes the parts of a group fit each other.", "Leave ha out. To make a database highly available: kild db ha <name> --convert.")
		}
		of := id
		if b.InHA() {
			of = b.HA.Of
		}
		g := groups[of]
		if g == nil || same(b, a) {
			continue
		}
		db := before.Resources[of]
		if b == nil || db == nil { // it comes back while its group is still being removed
			return nil, busy(g)
		}
		if g.Op != nil && (a == nil || !same(b.Spec, a.Spec) || !same(b.Volumes, a.Volumes)) {
			return nil, busy(g)
		}
		switch {
		case a == nil && id == of:
			gone = append(gone, g)
		case a == nil && b.InHA() && after.Resources[of] == nil: // everything goes
		case b.InHA() && (a == nil || !same(fixed(b), fixed(a))):
			return nil, conflict("part_of_group", b.Name+" can't be changed like this", "It is a part of the high-availability group of "+db.Name+", and its image, volume, machine and start are the group's.",
				"Change the group: kild db ha "+g.Host+". Limits, variables and public ports are changed on "+db.Name+" itself; the other members follow one after the other.")
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	after = after.Clone()
	for _, g := range gone {
		left := leave(after, before.Resources[g.ResourceID], g)
		if !g.Ready { // it was a single Postgres
			if len(g.Trash)+len(left) == 0 {
				if err := tx.DeleteRecord(ctx, kindGroup, g.ResourceID); err != nil {
					return nil, err
				}
				continue
			}
		}
		g.Op, g.Ready, g.Next = newOp(OpDelete, store.Actor(ctx)), false, nil
		g.discard(left)
		if err := put(ctx, tx, g); err != nil {
			return nil, err
		}
	}
	m.poke()
	return after, nil
}

func haOfPart(r *domain.Resource) *domain.HAPart {
	if r == nil {
		return nil
	}
	return r.HA
}

func same(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// fixed is what only the group may change of a part. Of the database itself
// that is less: a person's settings stay a person's.
func fixed(r *domain.Resource) *domain.Resource {
	c := *r
	c.Name, c.Icon, c.Group = "", domain.Icon{}, ""
	if !r.InHA(domain.HADatabase) {
		return &c
	}
	var spec struct {
		Source json.RawMessage            `json:"source"`
		Config map[string]json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &spec)
	keep := map[string]json.RawMessage{}
	for _, k := range domain.HAConfig {
		if v, ok := spec.Config[k]; ok {
			keep[k] = v
		}
	}
	c.Spec, _ = json.Marshal(map[string]any{"source": spec.Source, "config": keep})
	c.Variables, c.SharedVariables, c.DependsOn, c.Bindings = map[string]domain.Variable{"PGDATA": r.Variables["PGDATA"]}, nil, nil, nil
	c.Files = slices.DeleteFunc(slices.Clone(r.Files), func(f domain.FileMount) bool { return !isOurs(f) })
	return &c
}

func isOurs(f domain.FileMount) bool {
	return len(f.ID) > len(domain.HAFilePrefix) && f.ID[:len(domain.HAFilePrefix)] == domain.HAFilePrefix
}

// leave takes what is left of a group out of a document its database was
// deleted from. The database's volume stays in the project, as it does for a single one, and
// is the one of the last primary then. It says which volumes have no use any more.
func leave(doc *domain.Document, db *domain.Resource, g *Group) waste {
	left := waste{}
	if len(db.Volumes) == 1 {
		own := db.Volumes[0].Volume
		if kept := doc.Resources[own]; kept != nil {
			kept.HA = nil
			if p := g.member(cmp.Or(g.Primary, g.Seed)); p != nil { // a new shape's seed has the data before it leads
				left = keepData(doc, own, p.Volume)
			}
		}
	}
	maps.Copy(left, drop(doc, g.ResourceID, func(string) bool { return true }))
	return left
}

// Busy refuses to start, stop or restart a part by hand while its group is
// being changed; with stop also at any other time, since the group would start it again.
func (m *Manager) Busy(ctx context.Context, st store.Ops, r *domain.Resource, resID string, stop bool) error {
	of := resID
	if r.InHA() {
		of = r.HA.Of
	}
	g, err := m.get(ctx, st, of)
	if err != nil || g == nil {
		return err
	}
	if g.Op != nil && (r.InHA() || g.Op.Step != stepBackup && g.Op.Step != stepCheck && g.Op.Step != stepVoters) {
		return busy(g)
	}
	if p := g.member(resID); p != nil && !stop && g.Ready && g.Primary == "" && resID != g.Seed {
		seed := cmpName(g, g.Seed)
		return conflict("no_primary", p.Name+" waits for "+seed, "The last change stopped before "+seed+", which has the newest data, was the primary. Started before it, "+p.Name+" would take its place without the last writes.",
			"Look at the logs of "+seed+", fix what they say and deploy that. If it is lost for good: kild db ha "+g.Host+" --promote --to "+p.Name+".")
	}
	if p := g.member(resID); p != nil && !stop && g.Unmet[resID] != nil {
		if m.kept(ctx, g, *p) {
			return conflict("member_apart", p.Name+" led on its own", g.apart(*p), "To delete its data and copy the primary's: kild config set pgha.fresh_copy true. It starts by itself then.")
		}
		if g.Unmet[resID].Trouble != "" {
			return conflict("member_unmet", p.Name+" can't start yet", "It has not run since the group last changed its primary, and Kild has to look at its data first.", g.unseen(*p))
		}
		return conflict("member_unmet", p.Name+" starts by itself", "It has not run since the group last changed its primary. Kild looks at its data first: if it led on its own meanwhile, it must not follow with that.",
			"Wait until the primary answers and Kild has looked: kild db ha "+g.Host+" shows both.")
	}
	if stop && r.InHA() {
		return conflict("part_of_group", r.Name+" can't be stopped on its own", "It is a part of the high-availability group of "+g.Host+", which would count it as lost, fail over, and start it again.",
			"To move the primary away: kild db ha "+g.Host+" --switchover. To have a single Postgres, which can be paused: kild db ha "+g.Host+" --revert.")
	}
	return nil
}

// Changing refuses to put other data in a database's place while its group is
// being changed. One that is only unwell may well need that data.
func (m *Manager) Changing(ctx context.Context, st store.Ops, resID string) error {
	g, err := m.get(ctx, st, resID)
	if err != nil || g == nil || g.Op == nil {
		return err
	}
	return busy(g)
}

// Roll has members of a group start anew for a change, one after the other
// while all others are well, the primary last. It returns the ids it does not take.
func (m *Manager) Roll(ctx context.Context, tx store.Tx, doc *domain.Document, ids []string) ([]string, error) {
	rest := []string{}
	for _, id := range ids {
		r := doc.Resources[id]
		if !r.InHA(domain.HADatabase, domain.HAMember, domain.HAVoter) {
			rest = append(rest, id)
			continue
		}
		g, err := m.get(ctx, tx, r.HA.Of)
		if err != nil {
			return nil, err
		}
		if g == nil {
			return nil, fmt.Errorf("%w: %s says it is a part of a group that is not there. Repair the project: remove its ha field", store.ErrConflict, r.Name)
		}
		if !slices.Contains(g.Pending, id) {
			g.Pending = append(g.Pending, id)
			if err := put(ctx, tx, g); err != nil {
				return nil, err
			}
		}
	}
	m.poke()
	return rest, nil
}
