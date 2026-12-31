package dns

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/dns/fake"
)

const generated = "web-ab12.apps.test"

// comps are DNS provider instances over fake.Memory, each behind its own
// connect server as a real instance is.
type comps struct {
	mu      sync.Mutex
	ids     []string
	clients map[string]dnsv1connect.DNSServiceClient
	hook    func(method string) // runs before each write call
}

func (c *comps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*domain.ComponentInstance
	for _, id := range c.ids {
		out = append(out, &domain.ComponentInstance{ID: id, Kind: Kind, Component: "dns/fake", Name: "Fake " + id, Enabled: true})
	}
	return out, nil
}

func (c *comps) DNS(id string) (dnsv1connect.DNSServiceClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl, ok := c.clients[id]
	if !ok {
		return nil, errors.New("no instance " + id)
	}
	return hooked{cl, c}, nil
}

func (c *comps) Config(id string) (string, json.RawMessage, error) {
	return "dns/fake", json.RawMessage(`{"zones":"example.test"}`), nil
}

type hooked struct {
	dnsv1connect.DNSServiceClient
	c *comps
}

func (h hooked) UpsertRecords(ctx context.Context, r *connect.Request[dnsv1.UpsertRecordsRequest]) (*connect.Response[dnsv1.UpsertRecordsResponse], error) {
	if f := h.c.hook; f != nil {
		f("upsert")
	}
	return h.DNSServiceClient.UpsertRecords(ctx, r)
}

type sent struct {
	mu sync.Mutex
	ns []notify.Notification
}

func (s *sent) Send(_ context.Context, n notify.Notification) error {
	s.mu.Lock()
	s.ns = append(s.ns, n)
	s.mu.Unlock()
	return nil
}

func (s *sent) has(event string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.ns, func(n notify.Notification) bool { return n.Event == event })
}

type resolver struct{ hosts map[string][]string }

func (r resolver) LookupCNAME(_ context.Context, h string) (string, error) { return h + ".", nil }
func (r resolver) LookupHost(_ context.Context, h string) ([]string, error) {
	if a, ok := r.hosts[h]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

type fx struct {
	t     *testing.T
	ctx   context.Context
	st    store.Store
	cfg   *config.Resolver
	svc   *Service
	comps *comps
	sent  *sent
	now   time.Time
	pid   string
	env   string
	ports []string // names of public TCP ports the service has too
	shut  bool     // those are closed
	vias  []string // servers that more of its ports open on, closed just now
}

func newFx(t *testing.T) *fx {
	t.Helper()
	ctx := context.Background()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, pr); err != nil {
		t.Fatal(err)
	}
	f := &fx{t: t, ctx: ctx, st: st, cfg: cfg, comps: &comps{clients: map[string]dnsv1connect.DNSServiceClient{}}, sent: &sent{}, now: time.Unix(1_800_000_000, 0), pid: pr.ID}
	f.svc = New(&Service{Store: st, Config: cfg, Components: f.comps, Notify: f.sent, Resolver: resolver{},
		Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return f.now }})
	f.set("dns.zones.cache", 0)
	e := &domain.Environment{ProjectID: f.pid, Name: "production"}
	if err := st.CreateEnvironment(ctx, e, nil); err != nil {
		t.Fatal(err)
	}
	f.env = e.ID
	return f
}

func (f *fx) set(key string, v any) {
	f.t.Helper()
	if err := f.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		f.t.Fatal(err)
	}
}

// provider connects a fake instance holding zones.
func (f *fx) provider(id string, zones ...string) *fake.Memory {
	return f.attach(id, fake.NewMemory(zones...))
}

func (f *fx) attach(id string, m *fake.Memory) *fake.Memory {
	_, h := dnsv1connect.NewDNSServiceHandler(fake.Handler(m))
	srv := httptest.NewServer(h)
	f.t.Cleanup(srv.Close)
	f.comps.mu.Lock()
	f.comps.ids = append(f.comps.ids, id)
	f.comps.clients[id] = dnsv1connect.NewDNSServiceClient(http.DefaultClient, srv.URL)
	f.comps.mu.Unlock()
	return m
}

// domains sets the web service's custom domains (beside its generated one).
func (f *fx) domains(hosts ...string) {
	f.t.Helper()
	list := []map[string]any{{"kind": "generated", "host": generated}}
	for _, h := range hosts {
		list = append(list, map[string]any{"kind": "custom", "host": h})
	}
	for _, h := range f.ports {
		list = append(list, map[string]any{"kind": "tcp", "host": h, "closed": f.shut})
	}
	for _, id := range f.vias {
		list = append(list, map[string]any{"kind": "tcp", "via": id, "closed": true})
	}
	spec, _ := json.Marshal(map[string]any{"config": map[string]any{"domains": list}})
	rev, err := f.st.GetRevision(f.ctx, f.env, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	doc := &domain.Document{SchemaVersion: domain.DocumentSchemaVersion, Resources: map[string]*domain.Resource{"res_web": {Kind: domain.KindService, Name: "Web", Spec: spec}}}
	if _, err := f.st.AppendRevision(f.ctx, f.env, rev.Number, doc, "domains"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) pass() error { return f.svc.ReconcileAll(f.ctx, true) }

func (f *fx) mustPass() {
	f.t.Helper()
	if err := f.pass(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) status(host string) *DomainStatus {
	f.t.Helper()
	st, err := f.svc.Status(f.ctx, host, "", false)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func one(t *testing.T, m *fake.Memory, zone, name, typ string) *dnsv1.Record {
	t.Helper()
	got := m.Find(zone, name, typ)
	if len(got) != 1 {
		t.Fatalf("%s %s in %s: want one record, have %v", name, typ, zone, got)
	}
	return got[0]
}

func none(t *testing.T, m *fake.Memory, zone, name, typ string) {
	t.Helper()
	if got := m.Find(zone, name, typ); len(got) != 0 {
		t.Fatalf("%s %s in %s: want none, have %v", name, typ, zone, got)
	}
}

func TestCreatesCNAMEAndMarker(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	f.mustPass()
	if r := one(t, m, "example.test", "shop", "CNAME"); !strings.EqualFold(strings.TrimSuffix(r.Data, "."), generated) {
		t.Fatalf("CNAME data %q", r.Data)
	}
	mk := one(t, m, "example.test", "_kild.shop", "TXT")
	if v, ok := parseMarker(mk.Data); !ok || v.Resource != "res_web" || v.Host != "shop.example.test" {
		t.Fatalf("marker %q", mk.Data)
	}
	st := f.status("shop.example.test")
	if st.State != StateCreated || !st.Created || st.Mode != "auto" || len(st.Records) != 2 {
		t.Fatalf("status %+v", st)
	}
	// A second pass changes nothing.
	w := m.Writes
	f.mustPass()
	if m.Writes != w {
		t.Fatalf("an idle pass wrote %d times", m.Writes-w)
	}
}

// Edge 1.
func TestNoZoneFallsBack(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.other.test")
	f.mustPass()
	st := f.status("shop.other.test")
	if st.Mode != "none" || st.Zone != nil {
		t.Fatalf("status %+v", st)
	}
	if len(st.Fallback) != 1 || st.Fallback[0] != (Rec{Name: "shop.other.test", Type: "CNAME", Data: generated}) {
		t.Fatalf("fallback %+v", st.Fallback)
	}
	if !strings.Contains(st.Message, "CNAME record shop.other.test → "+generated) {
		t.Fatalf("message %q", st.Message)
	}
	if m.Writes != 0 {
		t.Fatal("wrote to a zone that does not hold the domain")
	}
}

// Edge 2: the longest zone wins; two instances with the same zone ask.
func TestZoneMatch(t *testing.T) {
	f := newFx(t)
	a := f.provider("dns_a", "example.test")
	b := f.provider("dns_b", "sub.example.test")
	f.domains("x.sub.example.test")
	f.mustPass()
	one(t, b, "sub.example.test", "x", "CNAME")
	if a.Writes != 0 {
		t.Fatal("the shorter zone was written")
	}

	c := f.provider("dns_c", "example.test")
	f.domains("shop.example.test")
	f.mustPass()
	st := f.status("shop.example.test")
	if st.State != StateAmbiguous || !strings.Contains(st.Message, "kild dns use example.test") {
		t.Fatalf("status %+v", st)
	}
	if a.Writes+c.Writes != 0 {
		t.Fatal("an ambiguous zone was written")
	}
	if err := f.svc.Use(f.ctx, "example.test", "dns_c"); err != nil {
		t.Fatal(err)
	}
	f.mustPass()
	one(t, c, "example.test", "shop", "CNAME")
	none(t, a, "example.test", "shop", "CNAME")
	if err := f.svc.Use(f.ctx, "example.test", "dns_zz"); err == nil {
		t.Fatal("picked an instance that holds no such zone")
	}
}

// Edge 3.
func TestUnmanagedRecordConflict(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	m.Put("example.test", &dnsv1.Record{Name: "shop", Type: "A", Data: "203.0.113.9", TtlSeconds: 300})
	f.domains("shop.example.test")
	f.mustPass()
	st := f.status("shop.example.test")
	if st.State != StateConflict || !strings.Contains(st.Message, "shop.example.test A 203.0.113.9") || !strings.Contains(st.Message, "kild dns manual") {
		t.Fatalf("status %+v", st)
	}
	one(t, m, "example.test", "shop", "A")
	none(t, m, "example.test", "shop", "CNAME")
	none(t, m, "example.test", "_kild.shop", "TXT")
	if !f.sent.has("dns.conflict") {
		t.Fatal("no dns.conflict notification")
	}
	// Removing the domain leaves the record it never owned.
	f.domains()
	f.mustPass()
	one(t, m, "example.test", "shop", "A")

	// A record that already says what Kild wants is adopted.
	m.Put("example.test", &dnsv1.Record{Name: "api", Type: "CNAME", Data: generated + ".", TtlSeconds: 300})
	f.domains("api.example.test")
	f.mustPass()
	if st := f.status("api.example.test"); st.State != StateCreated {
		t.Fatalf("adopt: %+v", st)
	}
	one(t, m, "example.test", "_kild.api", "TXT")
}

// Edge 4: deleted by hand is recreated; changed by hand waits for Repair.
func TestDriftRecreate(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	f.mustPass()
	m.Remove("example.test", &dnsv1.Record{Name: "shop", Type: "CNAME"})
	f.mustPass()
	one(t, m, "example.test", "shop", "CNAME")
	if !f.sent.has("dns.drift") {
		t.Fatal("no dns.drift notification")
	}

	m.Remove("example.test", &dnsv1.Record{Name: "shop", Type: "CNAME"})
	m.Put("example.test", &dnsv1.Record{Name: "shop", Type: "CNAME", Data: "elsewhere.test.", TtlSeconds: 300})
	f.mustPass()
	st := f.status("shop.example.test")
	if st.State != StateDrift || len(st.Found) != 1 || !strings.Contains(st.Message, "kild dns repair shop.example.test") {
		t.Fatalf("status %+v", st)
	}
	if r := one(t, m, "example.test", "shop", "CNAME"); r.Data != "elsewhere.test." {
		t.Fatal("a hand change was overwritten without Repair")
	}
	st, err := f.svc.Repair(f.ctx, "shop.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateCreated {
		t.Fatalf("after repair %+v", st)
	}
	if r := one(t, m, "example.test", "shop", "CNAME"); strings.TrimSuffix(r.Data, ".") != generated {
		t.Fatalf("repair left %q", r.Data)
	}
}

// Edge 5.
func TestProviderDownOnAdd(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.mustPass() // zones listed while up
	f.domains("shop.example.test")
	m.Down(true)
	if err := f.pass(); err == nil {
		t.Fatal("a pass against a provider that is down succeeded")
	}
	if at := f.svc.RetryAt("dns_a", "example.test"); !at.After(f.now) {
		t.Fatalf("no backoff: %v", at)
	}
	m.Down(false)
	st := f.status("shop.example.test")
	if st.State != StatePending || st.RetryAt == nil {
		t.Fatalf("status %+v", st)
	}
	f.mustPass()
	one(t, m, "example.test", "shop", "CNAME")
	if !f.svc.RetryAt("dns_a", "example.test").IsZero() {
		t.Fatal("backoff kept after success")
	}
}

// Edge 6.
func TestPartialBatchConverges(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("a.example.test", "b.example.test")
	m.FailNext(fake.Failure{Err: connect.NewError(connect.CodeUnavailable, errors.New("boom")), After: 1})
	if err := f.pass(); err == nil {
		t.Fatal("want the partial failure")
	}
	f.mustPass()
	for _, n := range []string{"a", "b"} {
		one(t, m, "example.test", n, "CNAME")
		one(t, m, "example.test", "_kild."+n, "TXT")
	}
	// The record call fails half way too.
	f.domains("a.example.test", "b.example.test", "c.example.test", "d.example.test")
	m.FailNext(fake.Failure{After: 1000})                                                                  // markers go through
	m.FailNext(fake.Failure{Err: connect.NewError(connect.CodeUnavailable, errors.New("boom")), After: 1}) // one record does
	_ = f.pass()
	f.mustPass()
	for _, n := range []string{"c", "d"} {
		one(t, m, "example.test", n, "CNAME")
		if st := f.status(n + ".example.test"); st.State != StateCreated {
			t.Fatalf("%s: %+v", n, st)
		}
	}
	if f.sent.has("dns.drift") {
		t.Fatal("records never written were reported as deleted by hand")
	}
}

// Edge 7: a domain removed while a pass writes it is deleted by the same call.
func TestRemoveDuringReconcile(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	var once sync.Once
	f.comps.hook = func(string) { once.Do(func() { f.domains() }) }
	f.mustPass()
	f.comps.hook = nil
	none(t, m, "example.test", "shop", "CNAME")
	none(t, m, "example.test", "_kild.shop", "TXT")
}

// Edge 8.
func TestDeleteTombstone(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	f.mustPass()
	f.domains()
	m.Down(true)
	if err := f.pass(); err == nil {
		t.Fatal("want the outage")
	}
	d, err := f.svc.Drift(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(d) != 1 || d[0].State != "orphan" || d[0].Host != "shop.example.test" {
		t.Fatalf("drift %+v", d)
	}
	m.Down(false)
	f.mustPass()
	none(t, m, "example.test", "shop", "CNAME")
	none(t, m, "example.test", "_kild.shop", "TXT")
	if d, _ := f.svc.Drift(f.ctx); len(d) != 0 {
		t.Fatalf("tombstone kept: %+v", d)
	}
}

// Edge 9.
func TestTTLClamp(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("dns.record.ttl", 10)
	f.domains("shop.example.test")
	f.mustPass()
	if r := one(t, m, "example.test", "shop", "CNAME"); r.TtlSeconds != 60 {
		t.Fatalf("ttl %d", r.TtlSeconds)
	}
	st := f.status("shop.example.test")
	if len(st.Notes) != 1 || !strings.Contains(st.Notes[0], "raised") {
		t.Fatalf("notes %v", st.Notes)
	}
	w := m.Writes
	f.mustPass()
	if m.Writes != w {
		t.Fatal("a raised TTL was taken for drift")
	}
}

// Edge 10.
func TestProxiedDefault(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	m.Configure(60, "", true)
	f.domains("shop.example.test")
	f.mustPass()
	if one(t, m, "example.test", "shop", "CNAME").Proxied {
		t.Fatal("proxied by default")
	}
	f.set("dns.cloudflare.proxied", true)
	f.mustPass()
	if !one(t, m, "example.test", "shop", "CNAME").Proxied {
		t.Fatal("the setting did not proxy the record")
	}
	if e, ok := f.svc.tls["shop.example.test"]; !ok || e.instance != "dns_a" {
		t.Fatal("a proxied host does not get its certificate through DNS-01")
	}
	// Not the name of a public port, neither its own nor the one all ports go by: the proxy carries websites only.
	for _, c := range []struct{ port, override string }{{"shop.example.test", ""}, {"tcp.kild.localhost", "Shop.example.test"}} {
		f.set("ui.forms.domains.tcp_host", c.override)
		f.ports = []string{c.port}
		f.domains("shop.example.test", "www.example.test")
		f.mustPass()
		if one(t, m, "example.test", "shop", "CNAME").Proxied || !one(t, m, "example.test", "www", "CNAME").Proxied {
			t.Fatalf("%+v: the name of a TCP port is proxied, or another one is not", c)
		}
		f.shut = true // nobody connects by it now, so nothing is won by showing this server's address
		f.domains("shop.example.test", "www.example.test")
		f.mustPass()
		if !one(t, m, "example.test", "shop", "CNAME").Proxied {
			t.Fatalf("%+v: the name of a closed port lost the proxy", c)
		}
		f.shut = false
		f.ports = nil
		f.domains("shop.example.test")
		f.mustPass()
		if !one(t, m, "example.test", "shop", "CNAME").Proxied {
			t.Fatal("not proxied again without the port")
		}
	}
	// Where this server is known, by address: the generated domain it would point at is proxied too.
	f.set("ui.forms.domains.tcp_host", "")
	f.set("dns.address.ipv4", "203.0.113.7")
	f.ports = []string{"shop.example.test"}
	f.domains("shop.example.test", "www.example.test")
	f.mustPass()
	if r := one(t, m, "example.test", "shop", "A"); r.Data != "203.0.113.7" || r.Proxied || !one(t, m, "example.test", "www", "CNAME").Proxied {
		t.Fatalf("the name of a TCP port: %v", r)
	}
	// Its address comes from a lookup that fails for a while: the record stays.
	f.set("dns.address.ipv4", "")
	f.set("server.public_url", "https://kild.example.net")
	var fail error
	f.svc.Resolver = lookup(func() ([]string, error) { return []string{"203.0.113.7"}, fail })
	f.mustPass()
	fail = errors.New("i/o timeout")
	err := f.pass()
	if r := one(t, m, "example.test", "shop", "A"); err == nil || r.Data != "203.0.113.7" || r.Proxied {
		t.Fatalf("after a failed lookup: %v, %v", r, err)
	}
	f.svc.Resolver = resolver{}
	f.set("server.public_url", "")
	f.ports = nil
	f.domains("shop.example.test")
	f.mustPass()
	// A provider without a proxy writes it plain.
	m.Configure(60, "", false)
	f.mustPass()
	if one(t, m, "example.test", "shop", "CNAME").Proxied {
		t.Fatal("proxied at a provider without a proxy")
	}
}

// Edge 11.
func TestCAADetected(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	m.Put("example.test", &dnsv1.Record{Name: "@", Type: "CAA", Data: `0 issue "sectigo.com"`, TtlSeconds: 300})
	f.domains("shop.example.test")
	f.mustPass()
	st := f.status("shop.example.test")
	if !strings.Contains(st.CAA, `0 issue "letsencrypt.org"`) || !strings.Contains(st.CAA, "sectigo.com") {
		t.Fatalf("caa %q", st.CAA)
	}
	recs := []Rec{
		{Name: "@", Type: "CAA", Data: `0 issue "sectigo.com"`},
		{Name: "@", Type: "CAA", Data: `0 issuewild "letsencrypt.org; validationmethods=dns-01"`},
		{Name: "api", Type: "CAA", Data: `0 issue "letsencrypt.org"`},
	}
	for _, c := range []struct {
		name string
		bad  bool
	}{{"shop", true}, {"*.apps", false}, {"api", false}, {"v1.api", false}, {"@", true}} {
		if got := caaProblem(recs, c.name, "example.test", "letsencrypt.org"); (got != "") != c.bad {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if caaProblem(nil, "shop", "example.test", "letsencrypt.org") != "" {
		t.Error("no CAA records allow every authority")
	}
}

// Edge 12.
func TestApexNeedsAddress(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("example.test")
	f.mustPass()
	st := f.status("example.test")
	if st.State != StateError || !strings.Contains(st.Message, "dns.address.ipv4") {
		t.Fatalf("status %+v", st)
	}
	if m.Writes != 0 {
		t.Fatal("wrote an apex with no address")
	}
	m.Configure(60, "ALIAS", false)
	f.mustPass()
	one(t, m, "example.test", "@", "ALIAS")
	one(t, m, "example.test", "_kild", "TXT")

	m.Configure(60, "", false)
	f.set("dns.address.ipv4", "203.0.113.7")
	f.mustPass()
	one(t, m, "example.test", "@", "A")
	none(t, m, "example.test", "@", "ALIAS")
}

// Edge 13.
func TestNameNormalisation(t *testing.T) {
	for in, want := range map[string]string{
		"Shop.Example.TEST.":   "shop.example.test",
		" bücher.example.test": "xn--bcher-kva.example.test",
		"*.Apps.Example.test":  "*.apps.example.test",
		"bad..name":            "",
	} {
		if got := Canon(in); got != want {
			t.Errorf("Canon(%q) = %q, want %q", in, got, want)
		}
	}
	f := newFx(t)
	m := f.provider("dns_a", "Example.TEST.")
	f.domains("Shop.Example.TEST.", "bücher.example.test")
	f.mustPass()
	one(t, m, "example.test", "shop", "CNAME")
	one(t, m, "example.test", "xn--bcher-kva", "CNAME")
	one(t, m, "example.test", "_kild.xn--bcher-kva", "TXT")
}

// Edge 14.
func TestWildcardAndExplicit(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("*.app.example.test", "api.app.example.test")
	f.mustPass()
	one(t, m, "example.test", "*.app", "CNAME")
	one(t, m, "example.test", "api.app", "CNAME")
	one(t, m, "example.test", "_kild._wildcard.app", "TXT")
	one(t, m, "example.test", "_kild.api.app", "TXT")
	none(t, m, "example.test", "_kild.*.app", "TXT")

	tables := map[string]*ingressv1.RouteSnapshot{"n_1": {HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "w", Hosts: []string{"*.app.example.test"}},
		{Id: "x", Hosts: []string{"x.app.example.test"}},
		{Id: "p", Hosts: []string{"shop.example.test"}},
		{Id: "u", Hosts: []string{"y.app.example.test"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED}},
	}}}
	f.svc.Decorate(f.ctx, tables)
	rs := tables["n_1"].HttpRoutes
	for _, i := range []int{0, 1} {
		tp := rs[i].GetTls()
		if tp.GetMode() != ingressv1.TlsMode_TLS_MODE_DNS01 || tp.GetDnsComponent() != "dns/fake" || tp.GetDnsConfigJson() == "" ||
			!slices.Equal(tp.GetDnsWildcards(), []string{"*.app.example.test"}) || tp.GetDnsPropagationTimeoutMs() == 0 {
			t.Fatalf("route %s: %v", rs[i].Id, tp)
		}
	}
	if rs[2].GetTls() != nil {
		t.Fatal("a plain host got DNS-01")
	}
	if rs[3].GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_PROVIDED {
		t.Fatal("an uploaded certificate was replaced")
	}
}

// The automatic domains' wildcard in the owner's zone.
func TestAutoZone(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("ui.forms.domains.base", "apps.example.test")
	f.set("domains.auto.zone", "example.test")
	f.set("dns.address.ipv4", "203.0.113.7")
	f.set("dns.address.ipv6", "2001:db8::7")
	f.mustPass()
	one(t, m, "example.test", "*.apps", "A")
	one(t, m, "example.test", "*.apps", "AAAA")
	one(t, m, "example.test", "_kild._wildcard.apps", "TXT")
	if e := f.svc.tls["*.apps.example.test"]; e.wildcard != "*.apps.example.test" {
		t.Fatal("no wildcard certificate for the automatic domains")
	}
	f.set("domains.auto.zone", "")
	f.mustPass()
	none(t, m, "example.test", "*.apps", "A")
}

// Edge 16.
func TestProviderRateLimit(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	e := connect.NewError(connect.CodeResourceExhausted, errors.New("slow down"))
	e.Meta().Set("Retry-After", "120")
	m.FailNext(fake.Failure{Err: e})
	if err := f.pass(); err == nil {
		t.Fatal("want the rate limit")
	}
	if at := f.svc.RetryAt("dns_a", "example.test"); at.Before(f.now.Add(120 * time.Second)) {
		t.Fatalf("retry at %v, want at least 120 s after %v", at, f.now)
	}
	_ = f.svc.ReconcileAll(f.ctx, false)
	none(t, m, "example.test", "shop", "CNAME") // still waiting
	f.now = f.now.Add(121 * time.Second)
	if err := f.svc.ReconcileAll(f.ctx, false); err != nil {
		t.Fatal(err)
	}
	one(t, m, "example.test", "shop", "CNAME")
}

// Edge 18.
func TestAddressChange(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.set("dns.address.ipv4", "203.0.113.7")
	f.domains("example.test")
	f.mustPass()
	f.set("dns.address.ipv4", "203.0.113.8, 203.0.113.9")
	f.mustPass()
	got := m.Find("example.test", "@", "A")
	if len(got) != 2 || got[0].Data == "203.0.113.7" || got[1].Data == "203.0.113.7" {
		t.Fatalf("A records %v", got)
	}
	if st := f.status("example.test"); st.State != StateCreated {
		t.Fatalf("an address change was taken for drift: %+v", st)
	}
}

// Edge 19: two Kild servers share a zone and touch only their own names.
func TestInstanceIsolation(t *testing.T) {
	f1, f2 := newFx(t), newFx(t)
	m := f1.provider("dns_a", "example.test")
	f2.attach("dns_a", m)
	f1.domains("shop.example.test")
	f2.domains("api.example.test")
	f1.mustPass()
	f2.mustPass()
	f2.domains("api.example.test", "shop.example.test")
	f2.mustPass()
	if st := f2.status("shop.example.test"); st.State != StateConflict || !strings.Contains(st.Message, "Another Kild server") {
		t.Fatalf("status %+v", st)
	}
	f1.domains()
	f1.mustPass()
	none(t, m, "example.test", "_kild.shop", "TXT")
	one(t, m, "example.test", "api", "CNAME")
	one(t, m, "example.test", "_kild.api", "TXT")
}

func TestManualLeavesRecords(t *testing.T) {
	f := newFx(t)
	m := f.provider("dns_a", "example.test")
	f.domains("shop.example.test")
	f.mustPass()
	if err := f.svc.SetManual(f.ctx, "shop.example.test"); err != nil {
		t.Fatal(err)
	}
	m.Remove("example.test", &dnsv1.Record{Name: "shop", Type: "CNAME"})
	f.mustPass()
	none(t, m, "example.test", "shop", "CNAME")
	if st := f.status("shop.example.test"); st.Mode != "manual" || len(st.Fallback) != 1 {
		t.Fatalf("status %+v", st)
	}
	if _, err := f.svc.Apply(f.ctx, "shop.example.test"); err != nil {
		t.Fatal(err)
	}
	one(t, m, "example.test", "shop", "CNAME")
}

func TestOwnerKept(t *testing.T) {
	f := newFx(t)
	a, err := f.svc.Owner(f.ctx)
	if err != nil || a == "" {
		t.Fatal(a, err)
	}
	again := New(&Service{Store: f.st, Config: f.cfg, Components: f.comps})
	if b, _ := again.Owner(f.ctx); b != a {
		t.Fatalf("owner %q, then %q", a, b)
	}
}
