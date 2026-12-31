package vars

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func TestParseRefs(t *testing.T) {
	type tok struct{ Func, NS, Key string }
	cases := []struct {
		in   string
		want []tok
		args []string // of the first token
	}{
		{"plain", nil, nil},
		{"redis://${{ Redis.KILD_PRIVATE_DOMAIN }}:6379/${{PORT}}", []tok{{NS: "Redis", Key: "KILD_PRIVATE_DOMAIN"}, {Key: "PORT"}}, nil},
		{"${{ secret(32, abc) }}", []tok{{Func: "secret"}}, []string{"32", "abc"}},
		{"${{ randomInt() }}", []tok{{Func: "randomInt"}}, nil},
		{"${{ Web app . URL }}", []tok{{NS: "Web app", Key: "URL"}}, nil},
		{"${{ shared.KEY }}", []tok{{NS: "shared", Key: "KEY"}}, nil},
		{"a ${{ X }} b ${{ unclosed", []tok{{Key: "X"}}, nil},
	}
	for _, c := range cases {
		got := Parse(c.in)
		var toks []tok
		for _, r := range got {
			toks = append(toks, tok{r.Func, r.NS, r.Key})
			if c.in[r.Start:r.End] != "${{"+c.in[r.Start+3:r.End-2]+"}}" {
				t.Errorf("%q: bad offsets %d..%d", c.in, r.Start, r.End)
			}
		}
		if !reflect.DeepEqual(toks, c.want) {
			t.Errorf("%q: got %+v, want %+v", c.in, toks, c.want)
		}
		if c.args != nil && !reflect.DeepEqual(got[0].Args, c.args) {
			t.Errorf("%q: args %q", c.in, got[0].Args)
		}
	}
}

// testDoc: API (DATABASE_URL → DB), Worker, DB (postgres image), a shared variable.
func testDoc() *domain.Document {
	d := domain.NewDocument()
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "API", Variables: map[string]domain.Variable{
		"DATABASE_URL": {Value: "${{ db.DATABASE_URL }}"},
		"HOST":         {Value: "${{ Web app.RAILWAY_PRIVATE_DOMAIN }}"},
	}}
	d.Resources["res_web"] = &domain.Resource{Kind: domain.KindService, Name: "Web app"}
	d.Resources["res_db"] = &domain.Resource{Kind: domain.KindDatabase, Name: "Postgres", Hostname: "db",
		Variables: map[string]domain.Variable{"POSTGRES_PASSWORD": {SecretRef: "s1", Value: "${{ API.HOST }}"}},
		Spec:      json.RawMessage(`{"source":{"image":"docker.io/library/postgres:16"}}`)}
	d.SharedVariables = map[string]domain.Variable{"REGION": {Value: "eu"}}
	return d
}

func TestResolve(t *testing.T) {
	v := NewResolver(testDoc())
	cases := []struct{ self, ref, node, kind string }{
		{"res_web", "${{ api.DATABASE_URL }}", "res_api/DATABASE_URL", "user"},
		{"res_api", "${{ db.DATABASE_URL }}", "res_db/DATABASE_URL", "export"},
		{"res_api", "${{ postgres.POSTGRES_PASSWORD }}", "res_db/POSTGRES_PASSWORD", "user"},
		{"res_api", "${{ web-app.KILD_SERVICE_ID }}", "res_web/KILD_SERVICE_ID", "platform"},
		{"res_api", "${{ RAILWAY_PRIVATE_DOMAIN }}", "res_api/KILD_PRIVATE_DOMAIN", "platform"},
		{"res_api", "${{ SHARED.REGION }}", "shared/REGION", "shared"},
		{"res_api", "${{ shared.NOPE }}", "", ""},
		{"res_api", "${{ ghost.X }}", "", ""},
		{"res_api", "${{ KILD_PUBLIC_DOMAIN }}", "", ""}, // no URL
		{"res_api", "${{ secret(8) }}", "", ""},
	}
	for _, c := range cases {
		node, kind := v.Resolve(c.self, Parse(c.ref)[0])
		if node != c.node || kind != c.kind {
			t.Errorf("%s from %s: got %q %q, want %q %q", c.ref, c.self, node, kind, c.node, c.kind)
		}
	}
}

func TestVarCycle(t *testing.T) {
	set := func(d *domain.Document, id, k, val string) {
		if d.Resources[id].Variables == nil {
			d.Resources[id].Variables = map[string]domain.Variable{}
		}
		d.Resources[id].Variables[k] = domain.Variable{Value: val}
	}
	if c := Cycle(testDoc()); c != nil {
		t.Fatalf("no cycle expected, got %v", c)
	}
	d := testDoc()
	set(d, "res_web", "A", "x${{ A }}")
	if c := Cycle(d); !reflect.DeepEqual(c, []string{"Web app.A", "Web app.A"}) {
		t.Errorf("self cycle: %v", c)
	}
	d = testDoc()
	set(d, "res_web", "X", "${{ API.Y }}")
	set(d, "res_api", "Y", "${{ Web app.X }}")
	if c := Cycle(d); !reflect.DeepEqual(c, []string{"API.Y", "Web app.X", "API.Y"}) {
		t.Errorf("two-node: %v", c)
	}
	d = testDoc()
	d.SharedVariables["S"] = domain.Variable{Value: "${{ API.Z }}"}
	set(d, "res_api", "Z", "${{ shared.S }}")
	if c := Cycle(d); !reflect.DeepEqual(c, []string{"API.Z", "shared.S", "API.Z"}) {
		t.Errorf("through shared: %v", c)
	}
	// An export's template references the resource's own user variable.
	d = testDoc()
	set(d, "res_db", "POSTGRES_USER", "${{ DATABASE_URL }}")
	if c := Cycle(d); !reflect.DeepEqual(c, []string{"Postgres.DATABASE_URL", "Postgres.POSTGRES_USER", "Postgres.DATABASE_URL"}) {
		t.Errorf("through export: %v", c)
	}
}

func TestCheckVariableCycles(t *testing.T) {
	d := testDoc()
	val := "${{ API.HOST2 }}"
	d.Resources["res_web"].Variables = map[string]domain.Variable{"W": {Value: "1"}}
	if err := CheckCycles(d, "res_web", map[string]*string{"W": &val}); err != nil {
		t.Fatal(err)
	}
	d.Resources["res_api"].Variables["HOST2"] = domain.Variable{Value: "${{ Web app.W }}"}
	err := CheckCycles(d, "res_web", map[string]*string{"W": &val})
	if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "API.HOST2 → Web app.W → API.HOST2") {
		t.Fatalf("got %v", err)
	}
	if d.Resources["res_web"].Variables["W"].Value != "1" {
		t.Fatal("check changed the draft")
	}
	// Breaking it: the existing cycle, removed by the edit.
	d.Resources["res_web"].Variables["W"] = domain.Variable{Value: val}
	if err := CheckCycles(d, "res_api", map[string]*string{"HOST2": nil}); err != nil {
		t.Fatalf("delete should break the cycle: %v", err)
	}
	if err := CheckCycles(d, "res_api", nil); err != nil {
		t.Fatal("empty edits must pass")
	}
}

func TestReferencesOf(t *testing.T) {
	d := testDoc()
	if got := ReferencesOf(d, "res_api"); !reflect.DeepEqual(got, []string{"res_db", "res_web"}) {
		t.Errorf("api: %v", got)
	}
	// Sealed values have no edges; self references do not count.
	if got := ReferencesOf(d, "res_db"); len(got) != 0 {
		t.Errorf("db: %v", got)
	}
}

// L4 domains (tcp and udp) never set PORT or the public domain.
func TestHTTPPortSkipsL4Domains(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":[{"kind":"udp","host":"u.example.com","port":19132},{"kind":"tcp","host":"t.example.com","port":25565},{"kind":"generated","host":"app.example.com","port":3000}]}}`)}
	if got := HTTPPort(r, 0); got != 3000 {
		t.Fatalf("HTTPPort = %d, want 3000", got)
	}
	if got := PublicDomain(r); got != "app.example.com" {
		t.Fatalf("PublicDomain = %q", got)
	}
}

// TestL4Vars: TCP and UDP ports export where clients connect, IPv6 in brackets.
func TestL4Vars(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":[{"kind":"tcp","host":"tcp.mc.localhost","port":25565,"publicPort":28221},{"kind":"udp","host":"udp.example.com","port":19132,"publicPort":28222}]}}`)}
	get := func(p Platform) map[string]string {
		m := map[string]string{}
		for _, v := range PlatformVars(p) {
			m[v.Name] = v.Value
		}
		return m
	}
	m := get(Platform{Resource: r})
	for k, want := range map[string]string{"KILD_TCP_PROXY_DOMAIN": "localhost", "KILD_TCP_PROXY_PORT": "28221", "KILD_TCP_APPLICATION_PORT": "25565",
		"KILD_UDP_PROXY_DOMAIN": "udp.example.com", "KILD_UDP_PROXY_PORT": "28222", "KILD_UDP_APPLICATION_PORT": "19132"} {
		if m[k] != want {
			t.Errorf("%s = %q, want %q", k, m[k], want)
		}
	}
	if m := get(Platform{Resource: r, PublicHost: "2001:db8::1"}); m["KILD_TCP_PROXY_DOMAIN"] != "[2001:db8::1]" || m["KILD_UDP_PROXY_DOMAIN"] != "udp.example.com" {
		t.Errorf("public host: %v", m)
	}
	// The first port is open on another server (D436), whose address nobody knows: the second one's is not put for it.
	r = &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":[{"kind":"tcp","host":"tcp.example.com","port":25565,"publicPort":28221,"via":"nd_1"},{"kind":"tcp","host":"tcp.example.com","port":8123,"publicPort":28223}]}}`)}
	if m := get(Platform{Resource: r, Via: func(string) string { return "" }}); m["KILD_TCP_PROXY_DOMAIN"] != "" || m["KILD_TCP_PROXY_PORT"] != "28221" || m["KILD_TCP_APPLICATION_PORT"] != "25565" {
		t.Errorf("an address nobody knows: %v", m)
	}
	if m := get(Platform{Resource: r, Via: func(string) string { return "203.0.113.7" }}); m["KILD_TCP_PROXY_DOMAIN"] != "203.0.113.7" || m["KILD_TCP_PROXY_PORT"] != "28221" {
		t.Errorf("another server's address: %v", m)
	}
	if got := TCPHost("tcp.x.localhost", " 10.0.0.2 ", "pub"); got != "10.0.0.2" {
		t.Errorf("override: %q", got)
	}
}
