package dns

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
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

// server.public_url is registered by cmd/kild, which these tests do not import.
func init() {
	if _, ok := config.Lookup("server.public_url"); !ok {
		config.NewString("server.public_url", "")
	}
}

type lookup func() ([]string, error)

func (lookup) LookupCNAME(_ context.Context, h string) (string, error) { return h + ".", nil }
func (l lookup) LookupHost(context.Context, string) ([]string, error)  { return l() }

// The server's own address comes from a lookup unless it is set: one that fails must not take the address away.
func TestFailedLookupKeepsTheServersAddress(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("server.public_url", "https://kild.other.test")
	f.domains("shop.example.test")
	var fail error
	f.svc.Resolver = lookup(func() ([]string, error) { return []string{"192.0.2.1"}, fail })
	ms := []Machine{{Addresses: []string{"192.0.2.2"}}}
	f.svc.Machines = func() ([]Machine, bool) { return ms, true }
	f.mustPass()
	fail = &net.DNSError{Err: "i/o timeout", Name: "kild.other.test", IsTimeout: true}
	ms[0].Since = f.now.Add(-time.Hour)
	if err := f.pass(); err == nil || !strings.Contains(err.Error(), "dns.address.ipv4") {
		t.Fatalf("a failed lookup: %v", err)
	}
	if got := data(m, "example.test", "shop", "A"); got != "192.0.2.1 192.0.2.2" {
		t.Fatalf("A %s", got)
	}
	if f.svc.RetryAt("dns_a", "example.test").IsZero() {
		t.Fatal("no retry before the next full check")
	}
	fail = nil
	f.mustPass()
	if got := data(m, "example.test", "shop", "A"); got != "192.0.2.1" {
		t.Fatalf("A %s", got)
	}
}

// server.public_url can be a name under the wildcard Kild keeps, which then answers with the nodes' addresses too.
func TestOwnNameUnderTheWildcard(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "apps.test")
	f.set("server.public_url", "https://kild.apps.test")
	f.set("domains.auto.zone", "apps.test")
	f.set("ui.forms.domains.base", "apps.test")
	zone := []string{"192.0.2.1"}
	f.svc.Resolver = lookup(func() ([]string, error) { return zone, nil })
	ms := []Machine{{Addresses: []string{"192.0.2.2"}}, {Addresses: []string{"192.0.2.3"}}}
	f.svc.Machines = func() ([]Machine, bool) { return ms, true }
	f.mustPass()
	zone = strings.Fields(data(m, "apps.test", "*", "A"))
	if len(zone) != 3 {
		t.Fatalf("A %v", zone)
	}
	ms[0].Since = f.now.Add(-time.Hour) // dead
	ms[1].Since = time.Unix(0, 0)       // drained
	f.mustPass()
	if got := data(m, "apps.test", "*", "A"); got != "192.0.2.1" {
		t.Fatalf("A %s", got)
	}
}

// Whichever way a node stops serving, its address goes and the server's stays, although the lookup of the server's own name still answers with both.
func TestNodeStopsServingUnderTheWildcard(t *testing.T) {
	const server, node, other = "192.0.2.1", "192.0.2.2", "192.0.2.3"
	serves := func(a string) Machine { return Machine{Addresses: []string{a}} }
	silent := func(f *fx) Machine { return Machine{Addresses: []string{node}, Since: f.now.Add(-10 * time.Second)} }
	for _, c := range []struct {
		name  string
		steps func(f *fx) [][]Machine
		want  string
	}{
		{"drained", func(*fx) [][]Machine { return [][]Machine{{{Addresses: []string{node}, Since: time.Unix(0, 0)}}} }, server},
		{"drained, then removed", func(*fx) [][]Machine { return [][]Machine{{{Addresses: []string{node}, Since: time.Unix(0, 0)}}, nil} }, server},
		{"not public, or removed", func(*fx) [][]Machine { return [][]Machine{nil} }, server},
		{"removed while unreachable", func(f *fx) [][]Machine { return [][]Machine{{silent(f)}, nil} }, server},
		{"removed with another left", func(*fx) [][]Machine { return [][]Machine{{serves(other)}} }, server + " " + other},
		{"address changed", func(*fx) [][]Machine { return [][]Machine{{serves(other)}} }, server + " " + other},
		{"address changed, then removed", func(*fx) [][]Machine { return [][]Machine{{serves(other)}, nil} }, server},
		{"public again", func(*fx) [][]Machine { return [][]Machine{nil, {serves(node)}} }, server + " " + node},
		{"at the server's own address", func(*fx) [][]Machine {
			return [][]Machine{{serves(server)}, {serves(server), serves(node)}, {serves(node)}, nil}
		}, server},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			m := f.provider("dns_a", "apps.test")
			f.set("server.public_url", "https://kild.apps.test")
			f.set("domains.auto.zone", "apps.test")
			f.set("ui.forms.domains.base", "apps.test")
			zone := []string{server}
			f.svc.Resolver = lookup(func() ([]string, error) { return zone, nil })
			ms := []Machine{serves(node)}
			f.svc.Machines = func() ([]Machine, bool) { return ms, true }
			pass := func() {
				t.Helper()
				f.mustPass()
				zone = strings.Fields(data(m, "apps.test", "*", "A"))
				if !slices.Contains(zone, server) {
					t.Fatalf("the server's own address is gone: %v", zone)
				}
			}
			pass()
			if len(zone) != 2 {
				t.Fatalf("A %v", zone)
			}
			for _, ms = range c.steps(f) {
				pass()
				pass() // now with what the last pass wrote as the answer
			}
			if got := strings.Join(zone, " "); got != c.want {
				t.Fatalf("A %s, want %s", got, c.want)
			}
		})
	}
}

// The server was set up again on a machine that was a node before: that address is its own now, also beside other nodes.
func TestServerWhereANodeWas(t *testing.T) {
	met, serving := []string{"192.0.2.2", "192.0.2.3"}, []string{"192.0.2.3"}
	for answer, want := range map[string]string{
		"192.0.2.2":                     "192.0.2.2",
		"192.0.2.2 192.0.2.3":           "192.0.2.2",
		"192.0.2.1 192.0.2.2 192.0.2.3": "192.0.2.1",
		"192.0.2.3":                     "192.0.2.3",
	} {
		if got := strings.Join(ownOf(strings.Fields(answer), met, serving), " "); got != want {
			t.Errorf("%s: %s, want %s", answer, got, want)
		}
	}
}

// Addresses of both families go in two calls: when only the first works, the mix left behind is Kild's own.
func TestHalfWrittenAddressesAreNotDrift(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("dns.address.ipv4", "192.0.2.1")
	f.set("dns.address.ipv6", "2001:db8::1")
	f.domains("shop.example.test")
	ms := []Machine{{Addresses: []string{"192.0.2.2", "2001:db8::2"}}}
	f.svc.Machines = func() ([]Machine, bool) { return ms, true }
	f.mustPass()
	half := fake.Failure{Err: connect.NewError(connect.CodeUnavailable, errors.New("boom")), After: 1}

	ms[0].Since = f.now.Add(-time.Hour)
	m.FailNext(half)
	if f.pass() == nil || data(m, "example.test", "shop", "A") != "192.0.2.1" || data(m, "example.test", "shop", "AAAA") != "2001:db8::1 2001:db8::2" {
		t.Fatal("the write was to fail half way")
	}
	ms[0].Since = time.Time{} // it is back before the retry
	f.mustPass()
	if a, b := data(m, "example.test", "shop", "A"), data(m, "example.test", "shop", "AAAA"); a != "192.0.2.1 192.0.2.2" || b != "2001:db8::1 2001:db8::2" {
		t.Fatalf("A %s AAAA %s", a, b)
	}
	ms[0].Since = f.now.Add(-time.Hour)
	m.FailNext(half)
	_ = f.pass()
	f.mustPass()
	if a, b := data(m, "example.test", "shop", "A"), data(m, "example.test", "shop", "AAAA"); a != "192.0.2.1" || b != "2001:db8::1" {
		t.Fatalf("A %s AAAA %s", a, b)
	}
	if f.sent.has("dns.drift") {
		t.Fatal("Kild's own half-written records were reported as changed by hand")
	}
	// A hand that takes one away is still seen.
	m.Remove("example.test", &dnsv1.Record{Name: "shop", Type: "AAAA"})
	f.mustPass()
	if st := f.status("shop.example.test"); st.State != StateDrift {
		t.Fatalf("%+v", st)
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

// The automatic domains of every project are under one wildcard record, so no service gets it by asking for that name.
func TestNoServiceGetsTheWildcard(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "apps.test")
	f.set("dns.address.ipv4", "192.0.2.1")
	f.set("domains.auto.zone", "apps.test")
	f.set("ui.forms.domains.base", "apps.test")
	f.domains("*.apps.test")
	f.mustPass()
	none(t, m, "apps.test", "*", "CNAME")
	if got := data(m, "apps.test", "*", "A"); got != "192.0.2.1" {
		t.Errorf("the wildcard: A %q", got)
	}
}
