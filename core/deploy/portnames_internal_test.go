package deploy

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func TestCheckPortName(t *testing.T) {
	ctx := context.Background()
	dns := map[string][]string{
		"proxied.example.com": {"104.21.3.4", "172.67.1.2", "2606:4700:3030::6815:304"},
		"direct.example.com":  {"203.0.113.7"},
		"mixed.example.com":   {"104.21.3.4", "203.0.113.7"},
		"mapped.example.com":  {"::ffff:104.21.3.4"},
		"empty.example.com":   {},
	}
	var broken error
	asked := 0
	cfg := config.NewResolver(config.NewMemStore(), nil)
	e := &Engine{cfg: cfg, lookupHost: func(_ context.Context, h string) ([]string, error) {
		asked++
		if a, ok := dns[h]; ok && broken == nil {
			return a, nil
		}
		return nil, errors.Join(broken, &net.DNSError{Err: "no such host", Name: h, IsNotFound: broken == nil})
	}}
	for _, c := range []struct {
		host             string
		proxied, checked bool
		err              error
	}{
		{"Proxied.example.com.", true, true, nil},
		{"mapped.example.com", true, true, nil},
		{"direct.example.com", false, true, nil},
		{"mixed.example.com", false, true, nil}, // some connections get through
		{"empty.example.com", false, true, nil},
		{"missing.example.com", false, true, ErrNoRecord},
		{"203.0.113.7", false, false, nil},
		{"2001:db8::1", false, false, nil},
		{"localhost", false, false, nil},
		{"tcp.kild.localhost", false, false, nil},
		{"nas.lan", false, false, nil},
		{"", false, false, nil},
	} {
		proxied, checked, err := e.CheckPortName(ctx, c.host)
		if proxied != c.proxied || checked != c.checked || !errors.Is(err, c.err) || e.NameProxied(c.host) != c.proxied {
			t.Errorf("%q: proxied %v, checked %v, %v", c.host, proxied, checked, err)
		}
	}
	// DNS is out of order: the last answer stays, and it is no proof that a record is gone.
	broken = errors.New("i/o timeout")
	if proxied, _, err := e.CheckPortName(ctx, "proxied.example.com"); !proxied || err == nil || errors.Is(err, ErrNoRecord) {
		t.Errorf("with a broken DNS server: %v %v", proxied, err)
	}
	broken = nil
	delete(dns, "proxied.example.com")
	if proxied, _, err := e.CheckPortName(ctx, "proxied.example.com"); proxied || !errors.Is(err, ErrNoRecord) {
		t.Errorf("a record that was deleted: %v %v", proxied, err)
	}
	// Both settings turn it off.
	inst := config.Ref{Scope: config.ScopeInstance}
	for key, v := range map[string]any{"net.ports.name_check": 0, "net.ports.cloudflare_ranges": ""} {
		was, _ := config.Lookup(key)
		if err := cfg.Set(inst, key, v, "test"); err != nil {
			t.Fatal(err)
		}
		n := asked
		if _, checked, _ := e.CheckPortName(ctx, "mapped.example.com"); checked || asked != n {
			t.Errorf("%s = %v still looks names up", key, v)
		}
		if err := cfg.Set(inst, key, was.Default, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Set(inst, "net.ports.cloudflare_ranges", "104.16.0.0/13, nonsense", "test"); err == nil || !strings.Contains(err.Error(), "nonsense") {
		t.Errorf("a range that is none: %v", err)
	}
}

// Every exposure hears the names of the ports, no router does.
func TestNameRawPorts(t *testing.T) {
	tables := map[string]*ingressv1.RouteSnapshot{"caddy": {L4Routes: []*ingressv1.L4Route{{Id: "compat:kv", ServerName: "kv.example.com", ResourceId: "kv"}}}, "cf": {}, "ts": {}}
	nameRawPorts(tables, map[string]bool{"caddy": false, "cf": true, "ts": true}, map[string]RouteMeta{
		"a": {PortHosts: map[string]string{"a:tcp:1": "TCP.example.com", "a:udp:2": "203.0.113.7"}},
		"b": {PortHosts: map[string]string{"b:tcp:3": "tcp.example.com", "b:tcp:4": "localhost"}},
	})
	for _, id := range []string{"cf", "ts"} {
		var got []string
		for _, r := range tables[id].L4Routes {
			if r.ResourceId != "" || r.Port != 0 || len(r.Endpoints) != 0 {
				t.Errorf("%s: %v", id, r)
			}
			got = append(got, r.ServerName)
		}
		if !slices.Equal(got, []string{"kv.example.com", "tcp.example.com"}) {
			t.Errorf("%s: %v", id, got)
		}
	}
	if len(tables["caddy"].L4Routes) != 1 {
		t.Error("the router got them too")
	}
}

func TestSayProxied(t *testing.T) {
	for _, c := range []struct {
		name      string
		port      RoutePort
		dashboard bool
		in        []string // in this order
		not       []string
	}{
		{"tcp", RoutePort{Kind: "tcp", Port: 16869, State: PortListening, Message: "Open", host: "tcp.example.com"}, false,
			[]string{"tcp.example.com:16869", "Cloudflare", "Make an HTTP address", "Kild TCP", "straight at this server", "DNS only"}, []string{"Besides", "tcp_host"}},
		{"udp has no HTTP address", RoutePort{Kind: "udp", Port: 9987, State: PortListening, host: "udp.example.com"}, false,
			[]string{"udp.example.com:9987", "Point the name straight", "DNS only"}, []string{"HTTP address"}},
		{"Kild's own name stays as it is", RoutePort{Kind: "tcp", Port: 5432, State: PortListening, host: "kild.example.com"}, true,
			[]string{"Make an HTTP address", "a name of their own", "ui.forms.domains.tcp_host"}, []string{"point the name"}},
		{"the app does not answer either", RoutePort{Kind: "tcp", Port: 1, State: PortRefusing, Message: "nothing listens on port 25565", host: "tcp.example.com"}, false,
			[]string{"DNS only", "Besides that: nothing listens on port 25565"}, nil},
	} {
		c.port.sayProxied(c.dashboard)
		at := 0
		for _, s := range c.in {
			i := strings.Index(c.port.Message[at:], s)
			if i < 0 {
				t.Errorf("%s: no %q in its place in %q", c.name, s, c.port.Message)
				continue
			}
			at += i
		}
		for _, s := range c.not {
			if strings.Contains(c.port.Message, s) {
				t.Errorf("%s: says %q: %q", c.name, s, c.port.Message)
			}
		}
		if c.port.State != PortProxied {
			t.Errorf("%s: %s", c.name, c.port.State)
		}
	}
}
