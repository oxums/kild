package timetravel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// setVar is a person who changes a variable and deploys what has it.
func (r *rig) setVar(service, name, value string, rot *domain.VariableRotation) {
	r.t.Helper()
	r.edit(func(doc *domain.Document) {
		x := doc.Resources[r.id[service]]
		if x.Variables == nil {
			x.Variables = map[string]domain.Variable{}
		}
		x.Variables[name] = domain.Variable{Value: value, Rotation: rot}
	})
	r.deploy(service)
}

func (r *rig) moment() time.Time {
	time.Sleep(3 * time.Millisecond)
	at := r.m.now().UTC().Truncate(time.Millisecond)
	time.Sleep(3 * time.Millisecond)
	return at
}

// TestPasswordOfThen: a database keeps its password in its data. When that comes
// from another moment than the settings it gets theirs, and where Kild can't do
// that the data is not used.
func TestPasswordOfThen(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.setVar("db", "POSTGRES_PASSWORD", "a", nil)
	p := r.point()
	r.setVar("db", "POSTGRES_PASSWORD", "b", nil)
	later := r.moment()
	r.setVar("db", "POSTGRES_PASSWORD", "a", nil)
	for _, c := range []struct {
		at    time.Time
		what  string
		login bool
	}{
		{p.At, Everything, false}, // both of then
		{p.At, OnlyData, false},   // it is the same one again
		{later, Everything, true},
	} {
		x := r.drive(r.start(c.at, ModeBack, c.what).ID)
		r.is(x, Done)
		if k := r.bk.checked[len(r.bk.checked)-1]; k.Login != c.login {
			t.Fatalf("%s at %s: %+v", c.what, c.at, k)
		}
		r.is(r.undo(x.ID), Undone)
	}

	r.setVar("db", "POSTGRES_USER", "shop", nil)
	r.in(r.plan(p.At, OnlyData).Back, "data_does_not_fit", "POSTGRES_USER")
	pl := r.plan(r.moment(), Everything)
	r.in(pl.Back, "no_data", "another password")
	if pl.row("db").Does != DoesBlock {
		t.Fatalf("%+v", pl.row("db"))
	}
}

// TestRotatedLogin: a login that Kild rotated is in the settings of a service and
// in the data of its database. Going back never takes only one of the two along.
func TestRotatedLogin(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.setVar("api", "DB_PASSWORD", "old", nil)
	r.setVar("web", "KEY", "old", nil)
	p := r.point()
	now := r.moment()
	r.setVar("api", "DB_PASSWORD", "new", &domain.VariableRotation{Rotator: domain.RotatorDatabase, Database: r.id["db"], RotatedAt: &now})
	r.setVar("web", "KEY", "new", &domain.VariableRotation{Rotator: domain.RotatorRandom, RotatedAt: &now})
	after := r.moment()

	pl := r.plan(p.At, Everything) // both of then
	if !pl.Back.OK || !slices.Equal(sortedStrings(pl.Rotated), []string{"api.DB_PASSWORD", "web.KEY"}) {
		t.Fatalf("%+v %q", pl.Back, pl.Rotated)
	}
	r.in(r.plan(p.At, OnlyData).Back, "data_does_not_fit", "api.DB_PASSWORD", "Go back with everything")
	pl = r.plan(after, Everything) // the settings have the new one, the last data has not
	r.in(pl.Back, "data_does_not_fit", "api.DB_PASSWORD", "Pick the moment its data is from")
	if len(pl.Rotated) != 0 || !pl.Copy.OK { // a copy leaves sealed values behind, and says so
		t.Fatalf("%q %+v", pl.Rotated, pl.Copy)
	}
	q := r.point()
	if pl = r.plan(q.At, OnlyData); !pl.Back.OK || len(pl.Rotated) != 0 {
		t.Fatalf("%+v %q", pl.Back, pl.Rotated)
	}
	r.edit(func(doc *domain.Document) { r.mark(doc.Resources[r.id["db"]]) })
	r.in(r.plan(p.At, Everything).Back, "data_does_not_fit", "db stays as it is", "api.DB_PASSWORD")
	if pl = r.plan(p.At, OnlyData); !pl.Back.OK {
		t.Fatalf("%+v", pl.Back)
	}
}

func sortedStrings(list []string) []string {
	return slices.SortedFunc(slices.Values(list), strings.Compare)
}
