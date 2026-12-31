package router

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func ep(addr, dep, replica string) *ingressv1.Endpoint {
	return &ingressv1.Endpoint{Address: addr, DeploymentId: dep, Replica: replica, Weight: 1, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}
}

// ownTable is the server's: a service on the server (10.1) and node a (10.2),
// a sleeping one behind the activator, an uploaded certificate, a tunnel's
// route, a DNS-01 name with the provider's login, and two TCP ports.
func ownTable() *ingressv1.RouteSnapshot {
	auto := &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO}
	return &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "web", Hosts: []string{"web.test"}, Tls: auto, DnsTarget: "web.apps.test", Endpoints: []*ingressv1.Endpoint{ep("10.1.0.2:80", "dep_1", "0"), ep("10.2.0.2:80", "dep_1", "1")}},
		{Id: "sticky", Hosts: []string{"sticky.test"}, Tls: auto, Sticky: true, Endpoints: []*ingressv1.Endpoint{ep("10.1.0.3:80", "dep_2", "0"), ep("10.2.0.3:80", "dep_2", "1")}},
		{Id: "asleep", Hosts: []string{"asleep.test"}, Tls: auto, Endpoints: []*ingressv1.Endpoint{ep("127.0.0.1:9000", "dep_3", "0"), ep("127.0.0.1:9001", "dep_3", "1")}},
		{Id: "own", Hosts: []string{"own.test"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED, CertificatePem: "CERT", PrivateKeyPem: "OWN KEY"}, Endpoints: []*ingressv1.Endpoint{ep("10.2.0.4:80", "dep_4", "0")}},
		{Id: "tunnel", Hosts: []string{"tunnel.test"}, Exposure: "exp_1", Endpoints: []*ingressv1.Endpoint{ep("10.1.0.5:80", "dep_5", "0")}},
		{Id: "wild", Hosts: []string{"*.apps.test"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_DNS01, DnsComponent: "dns/fake", DnsConfigJson: `{"token":"DNS TOKEN"}`}, Endpoints: []*ingressv1.Endpoint{ep("10.1.0.6:80", "dep_6", "0")}},
		{Id: "plain", Hosts: []string{"plain.localhost"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, Endpoints: []*ingressv1.Endpoint{ep("10.1.0.7:80", "dep_7", "0")}},
	}, L4Routes: []*ingressv1.L4Route{
		{Id: "pg", Protocol: "tcp", Port: 5432, Endpoints: []*ingressv1.Endpoint{ep("10.2.0.8:5432", "dep_8", "0")}},
		{Id: "kv", Protocol: "tcp", Port: 6379, ServerName: "kv.apps.test", Endpoints: []*ingressv1.Endpoint{ep("127.0.0.1:6379", "", "0")}},
	}}
}

func nodeA(front string) Node {
	return Node{Here: func(e *ingressv1.Endpoint) bool { return strings.HasPrefix(e.Address, "10.2.") }, Reaches: func(e *ingressv1.Endpoint) bool { return !Loopback(e.Address) },
		Front: front, Challenge: "10.89.255.1:5100", Failover: &ingressv1.Failover{DialTimeoutMs: 1000}, Prefer: 100}
}

func routeOf(t *testing.T, s *ingressv1.RouteSnapshot, id string) *ingressv1.HttpRoute {
	t.Helper()
	i := slices.IndexFunc(s.HttpRoutes, func(r *ingressv1.HttpRoute) bool { return r.Id == id })
	if i < 0 {
		t.Fatalf("no route %s", id)
	}
	return s.HttpRoutes[i]
}

// TestTwoRoutersSplit (edge 13): what decides about one visitor (sticky, a
// canary's weights between deployments) is the same on both routers; only which
// replica of one deployment is asked first differs.
func TestTwoRoutersSplit(t *testing.T) {
	own := ownTable()
	// A canary: 10 % of the requests go to the new deployment, which runs on the server.
	web := routeOf(t, own, "web")
	web.Endpoints = append(web.Endpoints, ep("10.1.0.9:80", "dep_9", "0"))
	web.Split = &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: "dep_1", Permille: 900}, {DeploymentId: "dep_9", Permille: 100}}}
	before := proto.CloneOf(own)
	got, _ := NodeTable(own, nodeA("10.89.255.1:5100"))
	if !proto.Equal(own, before) {
		t.Fatal("the server's own table was changed")
	}
	g := routeOf(t, got, "web")
	if !proto.Equal(g.Split, web.Split) {
		t.Fatalf("split %v", g.Split)
	}
	if g.Endpoints[0].Weight != 1 || g.Endpoints[1].Weight != 100 || g.Endpoints[2].Weight != 1 {
		t.Fatalf("the replica on this machine comes first, and the other stays: %v", g.Endpoints)
	}
	if g.Failover == nil {
		t.Fatal("a dead machine would keep requests waiting")
	}
	s := routeOf(t, got, "sticky")
	if !s.Sticky || !proto.Equal(s.Endpoints[0], routeOf(t, own, "sticky").Endpoints[0]) || !proto.Equal(s.Endpoints[1], routeOf(t, own, "sticky").Endpoints[1]) {
		t.Fatalf("a sticky visitor would change replicas with the router: %v", s.Endpoints)
	}
}

// What a node may know: only what it serves, never a login, and nothing that is for a tunnel.
func TestNodeTableHoldsBack(t *testing.T) {
	got, front := NodeTable(ownTable(), nodeA("10.89.255.1:5100"))
	WithCertificates(got, []*ingressv1.HostCertificate{
		{Hosts: []string{"web.test"}, PrivateKeyPem: "WEB KEY"}, {Hosts: []string{"*.apps.test"}, PrivateKeyPem: "WILD KEY"},
		{Hosts: []string{"other.test"}, PrivateKeyPem: "OTHER KEY"}, {Hosts: []string{"plain.localhost"}, PrivateKeyPem: "PLAIN KEY"}, {Hosts: []string{"tunnel.test"}, PrivateKeyPem: "TUNNEL KEY"}})
	text := got.String()
	for _, no := range []string{"DNS TOKEN", "OTHER KEY", "PLAIN KEY", "TUNNEL KEY", "tunnel.test", "127.0.0.1", "web.apps.test"} {
		if strings.Contains(text, no) {
			t.Errorf("the node was told %q", no)
		}
	}
	for _, yes := range []string{"WEB KEY", "WILD KEY", "OWN KEY"} {
		if strings.Count(text, yes) != 1 {
			t.Errorf("%q is in the table %d times", yes, strings.Count(text, yes))
		}
	}
	for _, r := range got.HttpRoutes {
		if m := r.GetTls().GetMode(); m != ingressv1.TlsMode_TLS_MODE_PROVIDED && r.Id != "plain" {
			t.Errorf("%s would get its own certificate: %s", r.Id, m)
		}
	}
	// A sleeping service answers through the server: one address, and the server knows which two are behind it.
	a := routeOf(t, got, "asleep")
	if len(a.Endpoints) != 1 || a.Endpoints[0].Address != "10.89.255.1:5100" || a.RequestHeaders[FrontHeader] != "asleep" || !slices.Equal(front["asleep"], []string{"127.0.0.1:9000", "127.0.0.1:9001"}) {
		t.Fatalf("%v %v %v", a.Endpoints, a.RequestHeaders, front)
	}
	if len(front) != 1 {
		t.Fatalf("the server would answer for more than it has to: %v", front)
	}
	if len(got.L4Routes) != 1 || got.L4Routes[0].Id != "pg" {
		t.Fatalf("L4: %v", got.L4Routes)
	}
	if left := WantsCertificate(got); len(left) != 2 { // sticky.test and asleep.test, nobody has them yet
		t.Fatalf("missing: %v", left)
	}
	// Without a door to the server the service has no endpoint there, and the rest is unchanged.
	got, front = NodeTable(ownTable(), nodeA(""))
	if len(routeOf(t, got, "asleep").Endpoints) != 0 || len(front) != 0 || len(routeOf(t, got, "web").Endpoints) != 2 {
		t.Fatalf("%v %v", routeOf(t, got, "asleep"), front)
	}
}

// TestCarrierGetsNoKeys (D436, edge 16): a machine that carries a port of a service
// gets that port and nothing else, whatever else is in the port's route.
func TestCarrierGetsNoKeys(t *testing.T) {
	port := &ingressv1.L4Route{Id: "res_8:tcp:25565", ResourceId: "res_8", Protocol: "tcp", Port: 25565, ProxyProtocol: true,
		ServerName: "secret.test", TlsTerminate: true, // of a key-value store's address: no part of a port
		Endpoints: []*ingressv1.Endpoint{ep("10.1.0.8:5432", "dep_8", "0"), ep("10.2.0.8:5432", "dep_8", "1"), ep("127.0.0.1:9000", "dep_9", "0")}}
	before := proto.CloneOf(port)
	got := PortsTable([]*ingressv1.L4Route{port}, nodeA("10.89.255.1:5100"))
	if !proto.Equal(port, before) {
		t.Fatal("the server's own route was changed")
	}
	want := &ingressv1.RouteSnapshot{ChallengeUpstream: "10.89.255.1:5100", L4Routes: []*ingressv1.L4Route{{Id: "res_8:tcp:25565", ResourceId: "res_8", Protocol: "tcp", Port: 25565, ProxyProtocol: true,
		Endpoints: []*ingressv1.Endpoint{ep("10.1.0.8:5432", "dep_8", "0"), ep("10.2.0.8:5432", "dep_8", "1")}}}}
	want.L4Routes[0].Endpoints[1].Weight = 100 // the one on this machine first
	if !proto.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	WithCertificates(got, []*ingressv1.HostCertificate{{Hosts: []string{"secret.test", "*.test"}, PrivateKeyPem: "KEY"}})
	if len(WantsCertificate(got)) != 0 || len(got.Certificates) != 0 {
		t.Fatalf("the machine got a certificate: %v", got.Certificates)
	}
}

// TestPortsThroughTheServer (D439): a machine sends a TCP connection to the server
// when it reaches no container of the service itself, and says whose it is. It never
// does that for what it reaches, or where the server would not know whose it is.
func TestPortsThroughTheServer(t *testing.T) {
	const front = "10.89.255.1:5100"
	state := func(e *ingressv1.Endpoint, s ingressv1.EndpointState) *ingressv1.Endpoint {
		e.State = s
		return e
	}
	draining := func(e *ingressv1.Endpoint) *ingressv1.Endpoint {
		return state(e, ingressv1.EndpointState_ENDPOINT_STATE_DRAINING)
	}
	wakes := state(ep("127.0.0.1:9000", "dep_1", ""), ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR)
	cases := []struct {
		name, proto, server string
		front               string
		has                 []*ingressv1.Endpoint
		want                []string // addresses
		header, gone        bool
	}{
		{name: "asleep", front: front, has: []*ingressv1.Endpoint{wakes}, want: []string{front}, header: true},
		{name: "two in a cluster", front: front, has: []*ingressv1.Endpoint{ep("127.0.0.1:9001", "dep_1", "0"), ep("127.0.0.1:9002", "dep_1", "1")}, want: []string{front}, header: true},
		{name: "awake", front: front, has: []*ingressv1.Endpoint{ep("10.2.0.8:1", "dep_1", "0")}, want: []string{"10.2.0.8:1"}},
		{name: "one here, one in a cluster", front: front, has: []*ingressv1.Endpoint{ep("10.2.0.8:1", "dep_1", "0"), ep("127.0.0.1:9001", "dep_2", "0")}, want: []string{"10.2.0.8:1"}},
		{name: "going to sleep", front: front, has: []*ingressv1.Endpoint{draining(ep("10.2.0.8:1", "dep_1", "0")), wakes}, want: []string{"10.2.0.8:1", front}, header: true},
		{name: "stopping", front: front, has: []*ingressv1.Endpoint{draining(ep("10.2.0.8:1", "dep_1", "0"))}, want: []string{"10.2.0.8:1"}},
		{name: "nothing runs", front: front},
		{name: "asleep without a door", has: []*ingressv1.Endpoint{wakes}, gone: true},
		{name: "udp", proto: "udp", front: front, has: []*ingressv1.Endpoint{wakes}, gone: true},
		{name: "a store's address", server: "kv.apps.test", front: front, has: []*ingressv1.Endpoint{wakes}, gone: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			port := &ingressv1.L4Route{Id: "r:tcp:1", Protocol: cmp.Or(c.proto, "tcp"), Port: 25565, ServerName: c.server}
			for _, e := range c.has {
				port.Endpoints = append(port.Endpoints, proto.CloneOf(e))
			}
			before := proto.CloneOf(port)
			look := func(what string, l []*ingressv1.L4Route, gone bool, want []string) {
				t.Helper()
				if gone && len(l) == 0 {
					return
				}
				if len(l) != 1 || gone {
					t.Fatalf("%s: %v", what, l)
				}
				var got []string
				for _, e := range l[0].Endpoints {
					got = append(got, e.Address)
				}
				if !slices.Equal(got, want) || l[0].ProxyProtocol != c.header {
					t.Errorf("%s: goes to %v, header %v", what, got, l[0].ProxyProtocol)
				}
			}
			table, _ := NodeTable(&ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{port}}, nodeA(c.front))
			look("with public traffic", table.L4Routes, c.gone, c.want)
			if c.server == "" { // no service's port
				look("only this port", PortsTable([]*ingressv1.L4Route{port}, nodeA(c.front)).L4Routes, false, c.want)
			}
			if !proto.Equal(port, before) {
				t.Error("the server's own route was changed")
			}
		})
	}
}

// A private sandbox port is opened with a token, and a node that forwards for
// it never sees that: the server asks for it (D371). What a service's rules say
// stays with its route.
func TestNodeGetsNoAccessToken(t *testing.T) {
	const rules = `[{"id":"p","then":{"type":"block","status":401},"when":{"not":true,"any":[{"field":"header","key":"X-T","op":"equals","value":"THE TOKEN"}]}}]`
	own := ownTable()
	own.HttpRoutes = append(own.HttpRoutes,
		&ingressv1.HttpRoute{Id: "sandbox_1:3000", ResourceId: "sandbox_1", Hosts: []string{"a.test"}, RulesJson: rules, Endpoints: []*ingressv1.Endpoint{ep("10.2.0.9:3000", "", "0")}},
		&ingressv1.HttpRoute{Id: "sandbox_2:3000", ResourceId: "sandbox_2", Hosts: []string{"b.test"}, RulesJson: rules}, // paused, or out of reach
		&ingressv1.HttpRoute{Id: "sandbox_3:80", ResourceId: "sandbox_3", Hosts: []string{"c.test"}, Endpoints: []*ingressv1.Endpoint{ep("10.2.0.10:80", "", "0")}},
		&ingressv1.HttpRoute{Id: "sandbox_4:80", ResourceId: "sandbox_4", Hosts: []string{"d.test"}, RulesJson: `{`, Endpoints: []*ingressv1.Endpoint{ep("10.2.0.11:80", "", "0")}},
		&ingressv1.HttpRoute{Id: "res_1:80", ResourceId: "res_1", Hosts: []string{"e.test"}, RulesJson: `[{"id":"mine"}]`})
	n := nodeA("10.89.255.1:5100")
	n.Reaches = func(e *ingressv1.Endpoint) bool { return e.DeploymentId != "" && !Loopback(e.Address) } // as place_routes.go says it
	got, front := NodeTable(own, n)
	if strings.Contains(got.String(), "THE TOKEN") {
		t.Fatal("the node was told what opens a private port")
	}
	if routeOf(t, got, "res_1:80").RulesJson == "" {
		t.Fatal("a service lost its rules")
	}
	g := Guards(own)
	for id := range front {
		if private := id == "sandbox_1:3000" || id == "sandbox_4:80"; private != (len(g[id]) > 0) {
			t.Errorf("%s: guarded by %v", id, g[id])
		}
	}
	if len(front["sandbox_1:3000"]) != 1 || len(front["sandbox_4:80"]) != 1 {
		t.Fatalf("front: %v", front)
	}
	for id, h := range map[string]string{"sandbox_1:3000": "wrong", "sandbox_4:80": "THE TOKEN"} {
		if res, err := Evaluate(g[id], Request{Headers: map[string]string{"X-T": h}}); err != nil || res.Outcome != "block" {
			t.Errorf("%s let %q in: %+v %v", id, h, res, err)
		}
	}
	if res, err := Evaluate(g["sandbox_1:3000"], Request{Headers: map[string]string{"X-T": "THE TOKEN"}}); err != nil || res.Outcome != "service" {
		t.Errorf("the owner is kept out: %+v %v", res, err)
	}
}

func TestSpan(t *testing.T) {
	own, away := ownTable(), func(e *ingressv1.Endpoint) bool { return strings.HasPrefix(e.Address, "10.2.") }
	Span(own, away, &ingressv1.Failover{DownMs: 1}, false)
	for id, want := range map[string]bool{"web": true, "own": true, "asleep": false, "plain": false, "wild": false} {
		if r := routeOf(t, own, id); (r.Failover != nil) != want || r.GetTls().GetNoTlsAlpn() {
			t.Errorf("%s: failover %v, no ALPN %v", id, r.Failover, r.GetTls().GetNoTlsAlpn())
		}
	}
	own = ownTable()
	Span(own, away, nil, true) // other routers answer too: a challenge on 443 could reach one that knows nothing of it
	for id, want := range map[string]bool{"web": true, "own": false, "wild": false, "plain": false, "tunnel": false} {
		if r := routeOf(t, own, id); r.GetTls().GetNoTlsAlpn() != want {
			t.Errorf("%s: no ALPN %v", id, !want)
		}
	}
}

// TestKeepCertificates: a table that says "I could not get them all" costs a
// node nothing it serves, and brings back no key of a name it no longer does.
func TestKeepCertificates(t *testing.T) {
	cert := func(pem string, hosts ...string) *ingressv1.HostCertificate {
		return &ingressv1.HostCertificate{Hosts: hosts, CertificatePem: pem}
	}
	last := &ingressv1.RouteSnapshot{Certificates: []*ingressv1.HostCertificate{cert("web", "web.test"), cert("asleep old", "asleep.test"), cert("gone", "gone.test"), cert("wild", "*.apps.test")}}
	next, _ := NodeTable(ownTable(), nodeA(""))
	WithCertificates(next, []*ingressv1.HostCertificate{cert("asleep new", "asleep.test")})
	KeepCertificates(next, last)
	KeepCertificates(next, last) // twice changes nothing
	var got []string
	for _, c := range next.Certificates {
		got = append(got, c.CertificatePem)
	}
	if want := []string{"CERT", "asleep new", "web", "wild"}; !slices.Equal(got, want) {
		t.Errorf("certificates %v, want %v", got, want)
	}
	KeepCertificates(next, nil) // a router's first table
}
