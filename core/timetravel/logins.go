package timetravel

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// A database keeps its logins in its data, and what logs in has them in its
// settings. The two have to be of one moment, or nobody gets in afterwards.

// passwords are the variables whose value a database also keeps in its data,
// where Kild can't change it. (It can change POSTGRES_PASSWORD.)
var passwords = []string{"MYSQL_ROOT_PASSWORD", "MYSQL_PASSWORD", "MARIADB_ROOT_PASSWORD", "MARIADB_PASSWORD", "MONGO_INITDB_ROOT_PASSWORD",
	"POSTGRES_USER", "MYSQL_USER", "MARIADB_USER", "MONGO_INITDB_ROOT_USERNAME"}

// changed is the first of passwords that is another one in b. "": none.
func changed(a, b map[string]string) string {
	of := func(m map[string]string, k string) string {
		if k == "POSTGRES_USER" {
			return first(m[k], "postgres") // the image's own
		}
		return m[k]
	}
	for _, k := range passwords {
		if of(a, k) != of(b, k) {
			return k
		}
	}
	return ""
}

// wrote says whether the database of c can use what another deployment of it
// wrote, and whether that has another password, which it then has to get.
func (m *Manager) wrote(ctx context.Context, c *choice, id string) (fits, login bool) {
	d, err := m.Store.GetDeployment(ctx, id)
	if err != nil || c.h.group {
		return err == nil, false
	}
	if !sameServer(d, c.d, func(x *domain.Deployment) string { return deploy.ReadSnapshot(x).Image }) {
		return false, false
	}
	a, err := m.Host.Vars(ctx, d)
	if err != nil {
		return false, false
	}
	b, err := m.Host.Vars(ctx, c.d)
	return err == nil && changed(a, b) == "", a["POSTGRES_PASSWORD"] != b["POSTGRES_PASSWORD"]
}

// rotated is a variable whose value Kild rotated (core/rotation).
type rotated struct {
	owner, name string
	database    string // whose login it is
	second      bool   // it goes back and forth between two logins
	at          time.Time
}

func rotations(doc *domain.Document) (out []rotated) {
	add := func(owner string, all map[string]domain.Variable) {
		for _, name := range slices.Sorted(maps.Keys(all)) {
			r := all[name].Rotation
			if r == nil || r.RotatedAt == nil {
				continue
			}
			x := rotated{owner: owner, name: name, second: r.Clone != "", at: r.RotatedAt.UTC()}
			if r.Rotator == domain.RotatorDatabase {
				x.database = first(r.Database, owner)
			}
			out = append(out, x)
		}
	}
	add(vars.SharedOwner, doc.SharedVariables)
	for _, id := range sortedIDs(doc) {
		add(id, doc.Resources[id].Variables)
	}
	return out
}

func (x rotated) label(doc *domain.Document) string {
	if r := doc.Resources[x.owner]; r != nil {
		return r.Name + "." + x.name
	}
	return x.owner + "." + x.name
}

func (x rotated) in(doc *domain.Document) bool {
	all := doc.SharedVariables
	if x.owner != vars.SharedOwner {
		if all = nil; doc.Resources[x.owner] != nil {
			all = doc.Resources[x.owner].Variables
		}
	}
	_, ok := all[x.name]
	return ok
}

// logins refuses a plan that takes only one side of a rotated login back past
// its rotation, and names the rotated values that would be in use again.
func (d *draft) logins() {
	then, now := d.then.Document, d.now.Document
	settings, fix := then, "Pick the moment its data is from, so that the settings are from then too."
	if d.What == OnlyData {
		settings, fix = now, "Go back with everything, or pick a moment after that."
	}
	data := map[string]*choice{}
	for _, c := range d.picks {
		if c.src != nil {
			data[c.t.Resource] = c
		}
	}
	for _, x := range rotations(settings) {
		c := data[x.database]
		if c == nil {
			continue
		}
		at := c.src.at
		if c.src.point != nil {
			at = c.src.point.At // from before the first snapshot of it, not from after the last
		}
		if !x.at.After(at) {
			continue
		}
		if x.owner == x.database { // its own password, which the data gets, or which a server that is filled from a dump starts with
			if pg := c.t.Engine == "postgres"; pg && x.name == "POSTGRES_PASSWORD" && !x.second || !pg && c.src.from == FromBackup {
				continue
			}
		}
		why := "Kild rotated the login " + x.label(settings) + " on " + x.at.Format(time.RFC3339) + ", and the data of " + c.t.Name + " is from before that: nothing could log in with it."
		d.block(&d.Back, c.t.Resource, c.t.Name, "data_does_not_fit", why, fix) // a copy leaves the value behind, which is sealed
	}
	if d.What == OnlyData {
		return
	}
	stay := map[string]string{}
	for _, r := range d.Rows {
		if r.Does == DoesStay {
			stay[r.Resource] = r.Name
		}
	}
	for _, x := range rotations(now) {
		switch name := stay[x.database]; {
		case !x.at.After(d.At) || stay[x.owner] != "" || !x.in(then):
		case name != "":
			d.block(&d.Back, x.database, name, "data_does_not_fit", name+" stays as it is, and Kild rotated its login "+x.label(now)+" on "+x.at.Format(time.RFC3339)+": it may not take the password of then any more.",
				"Go back with only the data, or pick a moment after that.")
		default:
			d.Rotated = append(d.Rotated, x.label(now))
		}
	}
}
