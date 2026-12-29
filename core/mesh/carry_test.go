package mesh

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

func peer(r *networkv1.SetMeshRequest, id string) *networkv1.MeshPeer {
	for _, p := range r.GetPeers() {
		if p.NodeId == id {
			return p
		}
	}
	return &networkv1.MeshPeer{}
}

// No UDP between the server and a node: what runs there is reached all the same,
// the page says how and why, and when UDP works again it is as before.
func TestServerPathWithoutUDP(t *testing.T) {
	l := newLab(t)
	server, n1 := l.boxes[nodes.ServerID], l.add("nd_1")
	l.links["nd_1"] = true
	n1.at.Address, n1.at.Via = "", "http" // only a proxy says where it is
	l.ticks(2)
	a := l.run("nd_1", "env_a", "w1", "api")
	l.ticks(8)
	router := l.s.Address(nodes.ServerID).String()
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct || l.s.IsCarried("nd_1") {
		t.Fatalf("UDP works: %+v", p)
	}
	if c, d := peer(server.req, "nd_1").Carrier, peer(n1.req, nodes.ServerID).Carrier; c != "127.0.0.1:40001" || d != "127.0.0.1:40002" ||
		server.req.CarrierAfterSeconds != 10 || n1.req.CarrierRetrySeconds != 30 || n1.req.CarrierRetryMaxSeconds != 600 {
		t.Fatalf("told: %q on the server, %q on the node, %v", c, d, n1.req)
	}

	l.cut[pairOf(nodes.ServerID, "nd_1")] = true
	l.ticks(1)
	p := l.path(nodes.ServerID, "nd_1")
	if p.State != Carried || p.Via != "http" || p.LatencyMs != 1.2 || !strings.Contains(p.Reason, "get lost on the way") || !strings.Contains(p.Fix, "port 51871 in to the server or to name-nd_1") || p.Command != "" {
		t.Fatalf("no UDP: %+v", p)
	}
	if o := l.s.Overview(""); o.Carried != 1 || o.Direct != 0 || o.Down != 0 {
		t.Errorf("counted %d carried, %d direct, %d down", o.Carried, o.Direct, o.Down)
	}
	if err := l.s.Reaches("nd_1"); err != nil || l.s.Dead("nd_1") != nil || !l.s.IsCarried("nd_1") {
		t.Errorf("the server does not use the way there is: %v", err)
	}
	if !l.arrives(nodes.ServerID, router, "nd_1", a.Ipv4) {
		t.Error("the router does not reach the service")
	}

	delete(l.cut, pairOf(nodes.ServerID, "nd_1"))
	l.ticks(1)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Direct || p.Reason != "" || l.s.IsCarried("nd_1") {
		t.Errorf("UDP works again: %+v", p)
	}
	// An agent from before it, or the setting off: down, as it was.
	delete(l.links, "nd_1")
	l.cut[pairOf(nodes.ServerID, "nd_1")] = true
	l.ticks(40)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Down || peer(server.req, "nd_1").Carrier != "" || server.req.CarrierAfterSeconds != 0 {
		t.Errorf("nothing carries packets: %+v", p)
	}
}

// Two nodes without UDP talk to each other through the server, each over its own way.
func TestTwoNodesWithoutUDP(t *testing.T) {
	l := newLab(t)
	n1 := l.add("nd_1")
	l.add("nd_2")
	for _, p := range []pair{pairOf(nodes.ServerID, "nd_1"), pairOf(nodes.ServerID, "nd_2"), pairOf("nd_1", "nd_2")} {
		l.cut[p] = true
	}
	l.links["nd_1"], l.links["nd_2"] = true, true
	l.ticks(2)
	a, b := l.run("nd_1", "env_a", "w1", "api"), l.run("nd_2", "env_a", "w2", "web")
	other := l.run("nd_2", "env_b", "w3")
	l.ticks(8)
	if !l.arrives("nd_1", a.Ipv4, "nd_2", b.Ipv4) || !l.arrives("nd_2", b.Ipv4, "nd_1", a.Ipv4) {
		t.Error("the services do not reach each other")
	}
	if l.arrives("nd_1", a.Ipv4, "nd_2", other.Ipv4) {
		t.Error("another environment is reached")
	}
	if c := peer(n1.req, "nd_2").Carrier; c != "" {
		t.Errorf("a carrier between two nodes: %q", c)
	}
	l.boxes["nd_2"].at.Via = "http"
	l.ticks(1)
	p := l.path("nd_1", "nd_2")
	if p.State != Relayed || !strings.Contains(p.Reason, "The server talks to name-nd_1 over TCP and to name-nd_2 over HTTP, because UDP does not get through there either") {
		t.Errorf("the path: %+v", p)
	}
	if o := l.s.Overview(""); o.Carried != 2 || o.Relayed != 1 {
		t.Errorf("counted %d carried and %d relayed", o.Carried, o.Relayed)
	}
}

// What the page says to do about it is about the machine where it helps.
func TestWhyWithoutUDP(t *testing.T) {
	l := newLab(t)
	server, n1 := l.boxes[nodes.ServerID], l.add("nd_1")
	l.links["nd_1"] = true
	server.wall = true
	server.change = func(st *networkv1.MeshStatus) { st.Firewall = networkv1.HostFirewall_HOST_FIREWALL_UFW }
	l.ticks(2)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Carried || p.Fix != "" || !strings.Contains(p.Reason, "Its packets go over TCP while UDP is tried") {
		t.Errorf("just joined: %+v", p)
	}
	l.ticks(8)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Carried || p.Command != "sudo ufw allow 51871/udp" || p.On != nodes.ServerID || !strings.Contains(p.Reason, "arrive at the server and are dropped there") {
		t.Errorf("the server's own firewall: %+v", p)
	}
	server.wall, server.change = false, nil
	l.cut[pairOf(nodes.ServerID, "nd_1")] = true
	n1.change = func(st *networkv1.MeshStatus) {
		for _, p := range st.Peers {
			p.Narrow, p.Arriving = true, true
		}
	}
	l.ticks(1)
	if p := l.path(nodes.ServerID, "nd_1"); p.State != Carried || p.Command != "kild config set mesh.mtu 1280" || !strings.Contains(p.Reason, "only small UDP packets get through") {
		t.Errorf("large packets get lost: %+v", p)
	}
	l.set("mesh.mtu", 1280)
	l.ticks(1)
	if p := l.path(nodes.ServerID, "nd_1"); p.Fix != "" || p.Command != "" {
		t.Errorf("they cannot be smaller: %+v", p)
	}
}

// What carries the packets is the server's and a node's own loopback. It is never
// where another machine is told to look for either of them.
func TestCarrierIsNoAddress(t *testing.T) {
	l := newLab(t)
	server, n1, n2 := l.boxes[nodes.ServerID], l.add("nd_1"), l.add("nd_2")
	l.links["nd_1"], l.links["nd_2"] = true, true
	l.cut[pairOf(nodes.ServerID, "nd_1")] = true
	server.change = func(st *networkv1.MeshStatus) { // where its WireGuard hears the node from
		for _, p := range st.Peers {
			if p.NodeId == "nd_1" {
				p.Endpoint = "127.0.0.1:40001"
			}
		}
	}
	l.ticks(8)
	for _, b := range []*box{server, n1, n2} {
		for _, p := range b.req.Peers {
			for _, e := range p.Endpoints {
				if netip.MustParseAddrPort(e).Addr().IsLoopback() {
					t.Errorf("%s is told to reach %s at %s", b.id, p.NodeId, e)
				}
			}
		}
	}
}
