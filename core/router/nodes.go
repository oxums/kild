package router

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Routers on other nodes (D356). Every node that accepts public traffic runs
// n/caddy under its agent and gets a copy of the server's own table, changed
// only where the machine makes a difference: endpoints next to it come first,
// what only the server can reach goes through the server, and certificates come
// from the server instead of being asked for a second time.
//
// It is pure, so what a node may know is something a test can read: only routes
// it serves, only certificates of their hosts, and never what a DNS provider or
// an exposure was given.

// FrontHeader names, on a request a node's router sends to the server, what it
// is for: a key of the map NodeTable returns. The server answers it only from
// the address of a node with a router.
const FrontHeader = "X-Kild-Front"

// Node is one machine's side of a table.
type Node struct {
	// Here reports an endpoint on this machine, Reaches one its router can open
	// a connection to: a service's container anywhere in the network between nodes.
	Here, Reaches func(*ingressv1.Endpoint) bool
	Front         string // where the server takes requests and TCP connections for what only it can reach, "10.89.255.1:5100"; "": it does not
	Challenge     string // where HTTP challenges go, the server's own router
	Failover      *ingressv1.Failover
	Prefer        uint32 // how many times more requests an endpoint on this machine gets than one elsewhere; 0 and 1: as many
}

// NodeTable is a node's table, and what the server has to answer for it: front
// key → the addresses on the server. The certificates are added by WithCertificates.
func NodeTable(own *ingressv1.RouteSnapshot, n Node) (*ingressv1.RouteSnapshot, map[string][]string) {
	out := &ingressv1.RouteSnapshot{ChallengeUpstream: n.Challenge}
	front := map[string][]string{}
	for _, r := range own.GetHttpRoutes() {
		if r.Exposure != "" {
			continue // its visitors come through a tunnel, which ends on the server
		}
		r = proto.CloneOf(r)
		if ofSandbox(r) {
			r.RulesJson = "" // it holds the port's access token: the server asks for it (Guards). With nothing behind it there is only the Offline page
		}
		if len(r.Endpoints) > 0 {
			var via bool
			if r.Endpoints, via = n.endpoints(r.Endpoints, r.Id, front); via {
				r.RequestHeaders = with(r.RequestHeaders, FrontHeader, r.Id)
			}
			r.Failover = n.Failover
			if !r.Sticky { // a visitor stays on one endpoint, whichever router answers
				n.prefer(r.Endpoints)
			}
		}
		for id, t := range r.RuleTargets {
			key, via := r.Id+">"+id, false
			if t.Endpoints, via = n.endpoints(t.Endpoints, key, front); via {
				t.RequestHeaders = with(t.RequestHeaders, FrontHeader, key)
			}
		}
		r.DnsTarget = "" // the server checks where a domain points
		if m := r.GetTls().GetMode(); m == ingressv1.TlsMode_TLS_MODE_PROVIDED && r.Tls.PrivateKeyPem != "" {
			out.Certificates = append(out.Certificates, &ingressv1.HostCertificate{Hosts: r.Hosts, CertificatePem: r.Tls.CertificatePem, PrivateKeyPem: r.Tls.PrivateKeyPem})
		}
		if r.GetTls().GetMode() != ingressv1.TlsMode_TLS_MODE_OFF {
			r.Tls = &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED} // nothing of a DNS provider's login leaves the server
		}
		out.HttpRoutes = append(out.HttpRoutes, r)
	}
	for _, r := range own.GetL4Routes() {
		// shortcut: a key-value store's public address answers on the server only. The stores share one port, which does not
		// say whose it is; pass it on once the relay is told the name in the TLS handshake too.
		if r = proto.CloneOf(r); n.port(r) {
			out.L4Routes = append(out.L4Routes, r)
		}
	}
	return out, front
}

// port gives a TCP or UDP port its endpoints on this machine: those it can reach. When
// that is none and the port is TCP, the server passes its connections on (deploy.Relay):
// they go to Front, and the PROXY protocol header they start with says who the visitor is
// and which port they came to. false: the server has endpoints for it, and this machine none.
func (n Node) port(r *ingressv1.L4Route) bool {
	all, live := r.Endpoints, false
	r.Endpoints = nil
	for _, e := range all {
		if n.Reaches(e) {
			r.Endpoints = append(r.Endpoints, e)
			live = live || e.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING
		}
	}
	if !live && n.Front != "" && r.Protocol == "tcp" && r.ServerName == "" {
		for _, e := range all {
			if n.Reaches(e) || e.State == ingressv1.EndpointState_ENDPOINT_STATE_DRAINING ||
				slices.ContainsFunc(r.Endpoints, func(o *ingressv1.Endpoint) bool { return o.Address == n.Front && o.DeploymentId == e.DeploymentId }) {
				continue
			}
			e.Address, r.ProxyProtocol = n.Front, true
			r.Endpoints = append(r.Endpoints, e)
		}
	}
	n.prefer(r.Endpoints)
	return len(r.Endpoints) > 0 || len(all) == 0
}

// PortsTable is what a machine gets that carries ports of services (D436): those
// ports, and nothing else. It is made from the ports, not cut out of the server's
// table, and copies only what a port needs, so no route of a website, certificate,
// key or rule can get into it.
func PortsTable(ports []*ingressv1.L4Route, n Node) *ingressv1.RouteSnapshot {
	out := &ingressv1.RouteSnapshot{ChallengeUpstream: n.Challenge} // so the router makes no certificate authority of its own
	for _, r := range ports {
		c := &ingressv1.L4Route{Id: r.Id, ResourceId: r.ResourceId, Protocol: r.Protocol, Port: r.Port, ProxyProtocol: r.ProxyProtocol}
		for _, e := range r.Endpoints {
			c.Endpoints = append(c.Endpoints, proto.CloneOf(e))
		}
		n.port(c) // without an endpoint it stays open, and says so
		out.L4Routes = append(out.L4Routes, c)
	}
	return out
}

// ofSandbox reports a sandbox's exposed port, which only the server reaches.
func ofSandbox(r *ingressv1.HttpRoute) bool { return strings.HasPrefix(r.ResourceId, "sandbox_") }

// Guards are the rules the server applies itself to what a node's router sends
// it, by front key: those of private sandbox ports. The nodes do not get them,
// so one that is not to be trusted opens no port a visitor did not open (D371).
func Guards(own *ingressv1.RouteSnapshot) map[string][]Rule {
	out := map[string][]Rule{}
	for _, r := range own.GetHttpRoutes() {
		if r.RulesJson == "" || !ofSandbox(r) {
			continue
		}
		var rs []Rule
		if err := json.Unmarshal([]byte(r.RulesJson), &rs); err != nil || len(rs) == 0 {
			rs = []Rule{{ID: "unreadable", Then: Action{Type: "block", Body: "Kild: the rules of this port cannot be read, so it stays closed. Expose it again.\n"}}}
		}
		out[r.Id] = rs
	}
	return out
}

// endpoints replaces those the machine cannot reach by one: the server's front.
func (n Node) endpoints(list []*ingressv1.Endpoint, key string, front map[string][]string) (out []*ingressv1.Endpoint, via bool) {
	for _, e := range list {
		if n.Reaches(e) {
			out = append(out, e)
			continue
		}
		if n.Front == "" {
			continue
		}
		if e.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
			front[key] = append(front[key], e.Address)
		}
		if !slices.ContainsFunc(out, func(o *ingressv1.Endpoint) bool { return o.Address == n.Front && o.DeploymentId == e.DeploymentId }) {
			e = proto.CloneOf(e)
			e.Address, via = n.Front, true
			out = append(out, e)
		}
	}
	return out, via
}

// prefer gives endpoints on this machine more of each deployment's requests. The
// others stay in the pool: they take over at once when those here stop answering.
func (n Node) prefer(list []*ingressv1.Endpoint) {
	if n.Prefer < 2 {
		return
	}
	near := map[string]bool{} // deployment → it has an endpoint here
	for _, e := range list {
		if n.Here(e) && e.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
			near[e.DeploymentId] = true
		}
	}
	for _, e := range list {
		if near[e.DeploymentId] && n.Here(e) {
			e.Weight = max(1, e.Weight) * n.Prefer
		}
	}
}

func with(m map[string]string, k, v string) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	m[k] = v
	return m
}

// WantsCertificate are the hosts of a node's table that are served over HTTPS
// and have no certificate in it yet.
func WantsCertificate(t *ingressv1.RouteSnapshot) []string {
	var has []string
	for _, c := range t.GetCertificates() {
		has = append(has, c.Hosts...)
	}
	var out []string
	for _, r := range t.GetHttpRoutes() {
		if r.GetTls().GetMode() == ingressv1.TlsMode_TLS_MODE_OFF {
			continue
		}
		for _, h := range r.Hosts {
			if !slices.Contains(has, h) && !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	for _, r := range t.GetL4Routes() {
		if r.TlsTerminate && r.ServerName != "" && !slices.Contains(has, r.ServerName) && !slices.Contains(out, r.ServerName) {
			out = append(out, r.ServerName)
		}
	}
	slices.Sort(out)
	return out
}

// WithCertificates adds those of certs that are for a host of t. A node never
// gets the key of a name it does not serve.
func WithCertificates(t *ingressv1.RouteSnapshot, certs []*ingressv1.HostCertificate) {
	want := WantsCertificate(t)
	for _, c := range certs {
		if slices.ContainsFunc(want, func(h string) bool { return Covers(c.Hosts, h) }) {
			t.Certificates = append(t.Certificates, c)
		}
	}
}

// KeepCertificates is what a router does with keep_certificates: it adds to t
// what it had for t's hosts in the table before.
func KeepCertificates(t, last *ingressv1.RouteSnapshot) {
	WithCertificates(t, slices.DeleteFunc(slices.Clone(last.GetCertificates()), func(c *ingressv1.HostCertificate) bool {
		return slices.ContainsFunc(t.Certificates, func(o *ingressv1.HostCertificate) bool { return o.CertificatePem == c.CertificatePem })
	}))
}

// Span makes the server's own router fit for endpoints on several machines:
// one of them may vanish without a word. away reports an endpoint that is not
// on the server. several: other routers answer for the same hosts.
func Span(t *ingressv1.RouteSnapshot, away func(*ingressv1.Endpoint) bool, f *ingressv1.Failover, several bool) {
	for _, r := range t.GetHttpRoutes() {
		if slices.ContainsFunc(r.Endpoints, away) {
			r.Failover = f
		}
		if !several || r.Exposure != "" {
			continue
		}
		switch r.GetTls().GetMode() {
		case ingressv1.TlsMode_TLS_MODE_OFF, ingressv1.TlsMode_TLS_MODE_PROVIDED, ingressv1.TlsMode_TLS_MODE_DNS01:
		default:
			if r.Tls == nil {
				r.Tls = &ingressv1.TlsPolicy{}
			}
			r.Tls.NoTlsAlpn = true
		}
	}
}

// Loopback reports an address only this machine can open.
func Loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && ip.IsLoopback()
}
