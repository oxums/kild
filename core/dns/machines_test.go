package dns

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/plugins/dns/fake"
)

// TestNeverRemoveLastAddress (edge 14).
func TestNeverRemoveLastAddress(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	m := func(a string, since time.Time) Machine { return Machine{Addresses: []string{a}, Since: since} }
	for _, c := range []struct {
		name string
		own  []string
		ms   []Machine
		want string
	}{
		{"no machines", []string{"1.1.1.1"}, nil, "1.1.1.1"},
		{"all answer", []string{"1.1.1.1"}, []Machine{m("2.2.2.2", time.Time{}), m("3.3.3.3", time.Time{})}, "1.1.1.1 2.2.2.2 3.3.3.3"},
		{"silent, not for long", []string{"1.1.1.1"}, []Machine{m("2.2.2.2", ago(30*time.Second))}, "1.1.1.1 2.2.2.2"},
		{"silent for too long", []string{"1.1.1.1"}, []Machine{m("2.2.2.2", ago(time.Minute)), m("3.3.3.3", time.Time{})}, "1.1.1.1 3.3.3.3"},
		{"the server's stays", []string{"1.1.1.1"}, []Machine{m("2.2.2.2", ago(time.Hour))}, "1.1.1.1"},
		{"nothing answers: the last that did", nil, []Machine{m("2.2.2.2", ago(time.Hour)), m("3.3.3.3", ago(2*time.Minute))}, "3.3.3.3"},
		{"both went at once", nil, []Machine{m("2.2.2.2", ago(time.Hour)), m("3.3.3.3", ago(time.Hour))}, "2.2.2.2 3.3.3.3"},
		{"out of service on purpose", []string{"1.1.1.1"}, []Machine{{}}, "1.1.1.1"},
		{"a clock that jumped", []string{"1.1.1.1"}, []Machine{m("2.2.2.2", now.Add(time.Hour))}, "1.1.1.1 2.2.2.2"},
		{"the same address twice", []string{"1.1.1.1"}, []Machine{m("1.1.1.1", time.Time{})}, "1.1.1.1"},
	} {
		if got := strings.Join(Answering(now, time.Minute, c.own, c.ms), " "); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func data(m *fake.Memory, zone, name, typ string) string {
	var out []string
	for _, r := range m.Find(zone, name, typ) {
		out = append(out, r.Data)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestMachinesInRecords(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("dns.address.ipv4", "192.0.2.1")
	f.domains("shop.example.test")
	known, ms := true, []Machine(nil)
	f.svc.Machines = func() ([]Machine, bool) { return ms, known }
	f.mustPass()
	one(t, m, "example.test", "shop", "CNAME") // one machine: as ever

	ms = []Machine{{Addresses: []string{"192.0.2.2", "2001:db8::2"}}, {Addresses: []string{"192.0.2.3"}}}
	f.mustPass()
	none(t, m, "example.test", "shop", "CNAME")
	if got := data(m, "example.test", "shop", "A"); got != "192.0.2.1 192.0.2.2 192.0.2.3" {
		t.Fatalf("A %s", got)
	}
	if r := one(t, m, "example.test", "shop", "AAAA"); r.Data != "2001:db8::2" || r.TtlSeconds != 60 {
		t.Fatalf("AAAA %v", r)
	}
	// One goes silent: nothing changes until remove_after, then its addresses go, and the marker stays.
	ms[0].Since = f.now
	f.now = f.now.Add(59 * time.Second)
	writes := m.Writes
	f.mustPass()
	if m.Writes != writes {
		t.Fatal("a machine that was silent for less than remove_after changed records")
	}
	if d := f.svc.nextSilent(); d != time.Second {
		t.Fatalf("the next look is in %s", d)
	}
	f.now = f.now.Add(time.Second)
	f.mustPass()
	none(t, m, "example.test", "shop", "AAAA")
	if got := data(m, "example.test", "shop", "A"); got != "192.0.2.1 192.0.2.3" {
		t.Fatalf("A %s", got)
	}
	one(t, m, "example.test", "_kild.shop", "TXT")
	// The server restarted and does not know who answers: nobody's address goes.
	known, ms, writes = false, nil, m.Writes
	if err := f.pass(); !errors.Is(err, errMachines) || m.Writes != writes {
		t.Fatalf("%v, %d writes", err, m.Writes-writes)
	}
	// It is back, and then out of service on purpose: at once.
	known, ms = true, []Machine{{Addresses: []string{"192.0.2.2"}}, {}}
	f.mustPass()
	if got := data(m, "example.test", "shop", "A"); got != "192.0.2.1 192.0.2.2" {
		t.Fatalf("A %s", got)
	}
}

// With automatic domains in Kild's zone only their wildcard carries addresses: names that point at them follow.
func TestMachinesFollowTheWildcard(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test", "apps.test")
	f.set("dns.address.ipv4", "192.0.2.1")
	f.set("domains.auto.zone", "apps.test")
	f.set("ui.forms.domains.base", "apps.test")
	f.domains("shop.example.test")
	f.svc.Machines = func() ([]Machine, bool) { return []Machine{{Addresses: []string{"192.0.2.2"}}}, true }
	f.mustPass()
	one(t, m, "example.test", "shop", "CNAME")
	if got := data(m, "apps.test", "*", "A"); got != "192.0.2.1 192.0.2.2" {
		t.Fatalf("A %s", got)
	}
}

// A call replaces all records of a name and type, so those stay in one call.
func TestSetsKeepNamesTogether(t *testing.T) {
	rs := []Rec{{Name: "a", Type: "A", Data: "1"}, {Name: "a", Type: "A", Data: "2"}, {Name: "a", Type: "AAAA", Data: "3"}, {Name: "b", Type: "A", Data: "4"}, {Name: "b", Type: "A", Data: "5"}, {Name: "b", Type: "A", Data: "6"}}
	var got []int
	for _, c := range sets(rs, 2) {
		got = append(got, len(c))
	}
	if !slices.Equal(got, []int{2, 1, 3}) || len(sets(nil, 2)) != 0 {
		t.Fatalf("%v", got)
	}
}
