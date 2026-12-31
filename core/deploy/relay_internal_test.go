package deploy

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// relayEngine relays to one server that sends back what it gets, line by line, and says when it hears the end.
func relayEngine(t *testing.T, proxy bool) (e *Engine, own *ingressv1.RouteSnapshot) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
				_, _ = io.WriteString(c, "end\n")
			}()
		}
	}()
	e = &Engine{log: slog.New(slog.DiscardHandler), cfg: config.NewResolver(config.NewMemStore(), nil)}
	port := func(n uint32, proto, server string, state ingressv1.EndpointState) *ingressv1.L4Route {
		return &ingressv1.L4Route{Id: "r" + ":" + proto, Port: n, Protocol: proto, ServerName: server, ProxyProtocol: proxy,
			Endpoints: []*ingressv1.Endpoint{{Address: ln.Addr().String(), DeploymentId: "dep_1", State: state}}}
	}
	return e, &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{
		port(25565, "tcp", "", ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR),
		port(25566, "udp", "", ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE),
		port(6379, "tcp", "kv.apps.test", ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE),
	}}
}

type visitor struct {
	*net.TCPConn
	r *bufio.Reader
	t *testing.T
}

// knock is a node's router with a visitor for a port, that starts with these bytes.
func knock(t *testing.T, e *Engine, node, start string) visitor {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	there, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = there.SetReadDeadline(time.Now().Add(time.Second)) // as the port for nodes does
	go e.Relay(node, there)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, start); err != nil {
		t.Fatal(err)
	}
	return visitor{c.(*net.TCPConn), bufio.NewReader(c), t}
}

func from(port int) string {
	return string(netx.ProxyHeader(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}, &net.TCPAddr{IP: net.IPv4(198, 51, 100, 7), Port: port}))
}

// passes reports whether the connection gets to the service: what it says comes back.
func (v visitor) passes() bool {
	v.t.Helper()
	if _, err := io.WriteString(v, "hello\n"); err != nil {
		return false
	}
	line, _ := v.r.ReadString('\n')
	return strings.HasSuffix(line, "hello\n")
}

func (v visitor) isClosed(what string) {
	v.t.Helper()
	if got, err := io.ReadAll(v.r); len(got) > 0 {
		v.t.Errorf("%s: %q", what, got)
	} else if e, ok := err.(net.Error); ok && e.Timeout() { //nolint:errorlint // as net returns it
		v.t.Errorf("%s: still open", what)
	}
}

// TestRelayRefusesOthers (edge 15): the server passes on what a machine has open, for
// that machine and with the header, and nothing else. What it may not any more ends.
func TestRelayRefusesOthers(t *testing.T) {
	e, own := relayEngine(t, false)
	list := []RouterNode{{ID: "fra", Carries: true}, {ID: "nyc", Carries: true}, {ID: "pub", Public: true}}
	carried := map[string][]*ingressv1.L4Route{"fra": own.L4Routes[:2]}
	knock(t, e, "fra", from(25565)).isClosed("before there is a table")
	e.nodeRoutes.relay.set(relayPorts(list, own, carried))

	v := knock(t, e, "fra", from(25565))
	if !v.passes() {
		t.Fatal("the machine that carries the port does not get through")
	}
	waits := knock(t, e, "fra", from(25565)) // for what the service says first, as with MySQL and SMTP
	time.Sleep(1200 * time.Millisecond)      // the time limit was for the header
	if !v.passes() || !waits.passes() {
		t.Fatal("closed while it was used")
	}
	_ = v.CloseWrite()
	if rest, _ := io.ReadAll(v.r); string(rest) != "end\n" {
		t.Errorf("the service did not hear the end, or its last words are lost: %q", rest)
	}
	if v := knock(t, e, "pub", from(25565)); !v.passes() {
		t.Error("a machine with public traffic has every open port, and does not get through")
	}
	for what, v := range map[string]visitor{
		"another machine":              knock(t, e, "nyc", from(25565)),
		"nobody we know":               knock(t, e, "", from(25565)),
		"a port nobody has":            knock(t, e, "fra", from(22)),
		"a UDP port":                   knock(t, e, "fra", from(25566)),
		"a store's address":            knock(t, e, "pub", from(6379)),
		"no header":                    knock(t, e, "fra", "hello\n"),
		"a header that is cut off":     knock(t, e, "fra", from(25565)[:20]),
		"a header that says no port":   knock(t, e, "fra", string(netx.ProxyHeader(&net.UnixAddr{}, &net.UnixAddr{}))),
		"a header of an older version": knock(t, e, "fra", "PROXY TCP4 203.0.113.9 198.51.100.7 40000 25565\r\n"),
	} {
		v.isClosed(what)
	}

	// The service woke up, or moved: whoever is connected stays, and so does who comes with an older table.
	stays, leaves := knock(t, e, "fra", from(25565)), knock(t, e, "pub", from(25565))
	if !stays.passes() || !leaves.passes() {
		t.Fatal("not let in")
	}
	own.L4Routes[0].Endpoints[0].State = ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE
	list[2].Public = false // and this one may serve nothing any more
	e.nodeRoutes.relay.set(relayPorts(list, own, carried))
	if !stays.passes() {
		t.Error("a new table ended a connection that may stay")
	}
	leaves.isClosed("the machine has the port no more")
	if v := knock(t, e, "fra", from(25565)); !v.passes() {
		t.Error("a machine with an older table does not get to a service that woke up")
	}
	e.nodeRoutes.relay.set(nil)
	stays.isClosed("no machine has a port any more")
}

// TestRelayOnePortTwoServices: a port number is one service's on one machine, and can be another's on
// another. Nobody gets into the other one, and where one machine has it twice nobody gets into any.
func TestRelayOnePortTwoServices(t *testing.T) {
	e, _ := relayEngine(t, false)
	says := func(who string) *ingressv1.L4Route {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, who+"\n")
				_ = c.Close()
			}
		}()
		return &ingressv1.L4Route{Id: who + ":tcp:25565", Port: 25565, Protocol: "tcp",
			Endpoints: []*ingressv1.Endpoint{{Address: ln.Addr().String(), DeploymentId: who, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR}}}
	}
	a, b, everywhere := says("a"), says("b"), says("everywhere")
	list := []RouterNode{{ID: "fra", Carries: true}, {ID: "nyc", Carries: true}, {ID: "pub", Carries: true, Public: true}}
	e.nodeRoutes.relay.set(relayPorts(list, &ingressv1.RouteSnapshot{L4Routes: []*ingressv1.L4Route{everywhere}}, map[string][]*ingressv1.L4Route{"fra": {a}, "nyc": {b}, "pub": {a}}))
	for node, want := range map[string]string{"fra": "a\n", "nyc": "b\n", "pub": ""} {
		if got, _ := knock(t, e, node, from(25565)).r.ReadString('\n'); got != want {
			t.Errorf("a visitor through %s got %q, want %q", node, got, want)
		}
	}
}

// A service that stops for good gets no new connection.
func TestRelayLeavesDrainingOut(t *testing.T) {
	got := relayPorts([]RouterNode{{ID: "fra", Carries: true}}, &ingressv1.RouteSnapshot{}, map[string][]*ingressv1.L4Route{"fra": {{Id: "r", Port: 1, Protocol: "tcp", Endpoints: []*ingressv1.Endpoint{
		{Address: "10.1.0.1:1", State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING}, {Address: "10.1.0.2:1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}}}})
	if to := got[relayKey{"fra", 1}].to; len(to) != 1 || to[0] != "10.1.0.2:1" {
		t.Errorf("goes to %v", to)
	}
}

// TestRelayEndsWithTheApp: a visitor who neither talks nor hangs up does not keep the place of one, once the
// service is done with them. One who hangs up first can wait for the answer as long as the service needs.
func TestRelayEndsWithTheApp(t *testing.T) {
	e, _ := relayEngine(t, false)
	set := config.Ref{Scope: config.ScopeInstance}
	if err := e.cfg.Set(set, "net.ports.via.relay_linger", 1000, ""); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	heard := make(chan int64, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				switch line, _ := bufio.NewReader(c).ReadString('\n'); line {
				case "bye\n":
					_ = c.(*net.TCPConn).CloseWrite() // and stays, so nothing but the relay ends it
					n, _ := io.Copy(io.Discard, c)
					heard <- n
				default:
					time.Sleep(2500 * time.Millisecond)
					_, _ = io.WriteString(c, "late\n")
				}
			}()
		}
	}()
	e.nodeRoutes.relay.set(relayPorts([]RouterNode{{ID: "fra", Carries: true}}, &ingressv1.RouteSnapshot{}, map[string][]*ingressv1.L4Route{"fra": {{Id: "r", Port: 25565, Protocol: "tcp",
		Endpoints: []*ingressv1.Endpoint{{Address: ln.Addr().String()}}}}}))
	asks := knock(t, e, "fra", from(25565)+"question\n")
	_ = asks.CloseWrite()
	talks := knock(t, e, "fra", from(25565)+"bye\n") // who goes on has all the time in the world
	for range 10 {
		time.Sleep(250 * time.Millisecond)
		_, _ = io.WriteString(talks, "x")
	}
	_ = talks.CloseWrite()
	if n := <-heard; n != 10 {
		t.Errorf("the app got %d of 10 bytes that came after it was done", n)
	}
	silent := knock(t, e, "fra", from(25565)+"bye\n")
	if rest, err := io.ReadAll(silent.r); len(rest) != 0 || err != nil {
		t.Fatalf("the app's end did not arrive: %q %v", rest, err)
	}
	if rest, _ := io.ReadAll(asks.r); string(rest) != "late\n" {
		t.Errorf("who asked and hung up was not waited for: %q", rest)
	}
	r := &e.nodeRoutes.relay
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r.mu.Lock()
		conns, ports, nodes := len(r.conns), len(r.open), len(r.node)
		r.mu.Unlock()
		if conns+ports+nodes == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d connections, %d ports and %d machines still have a place", conns, ports, nodes)
		}
	}
}

// The app gets the visitor's address from the server as it would from the machine: only when the settings ask for it.
func TestRelayPassesTheHeaderOn(t *testing.T) {
	e, own := relayEngine(t, true)
	e.nodeRoutes.relay.set(relayPorts([]RouterNode{{ID: "fra", Carries: true}}, own, map[string][]*ingressv1.L4Route{"fra": own.L4Routes[:1]}))
	v := knock(t, e, "fra", from(25565)+"hello\n")
	src, dst, err := netx.ReadProxyHeader(v.r)
	if err != nil || src.String() != "203.0.113.9:40000" || dst.String() != "198.51.100.7:25565" {
		t.Fatalf("the app was told %v %v %v", src, dst, err)
	}
	if line, _ := v.r.ReadString('\n'); line != "hello\n" {
		t.Fatalf("after the header: %q", line)
	}
}

// TestRelayLimit (edge 27): one port may be busy to its limit, and the others go on.
func TestRelayLimit(t *testing.T) {
	e, own := relayEngine(t, false)
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.ports.via.relay_max", 2, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.ports.via.relay_max_server", 3, ""); err != nil {
		t.Fatal(err)
	}
	other := &ingressv1.L4Route{Id: "s:tcp", Port: 5432, Protocol: "tcp", Endpoints: own.L4Routes[0].Endpoints}
	e.nodeRoutes.relay.set(relayPorts([]RouterNode{{ID: "fra", Carries: true}, {ID: "pub", Public: true}}, own, map[string][]*ingressv1.L4Route{"fra": {own.L4Routes[0], other}}))
	one, two := knock(t, e, "fra", from(25565)), knock(t, e, "fra", from(25565))
	if !one.passes() || !two.passes() {
		t.Fatal("not let in")
	}
	knock(t, e, "fra", from(25565)).isClosed("one too many")
	third := knock(t, e, "fra", from(5432))
	if !third.passes() {
		t.Error("another port has to wait for this one")
	}
	knock(t, e, "fra", from(5432)).isClosed("one too many for this machine")
	if !knock(t, e, "pub", from(25565)).passes() {
		t.Error("another machine has to wait for this one")
	}
	_ = one.Close()
	for end := time.Now().Add(10 * time.Second); !knock(t, e, "fra", from(25565)).passes(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a connection that ended still counts")
		}
	}
	if !two.passes() {
		t.Error("the limit ended a connection that was in")
	}
}

// TestRelayForForeignBackend (edge 23): only this process gets into a cluster, through a listener of
// its own. The machines are told so whatever address that has, and the server passes on.
func TestRelayForForeignBackend(t *testing.T) {
	e, _ := foreignEngine(t)
	if err := e.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.cluster.forward_bind", "0.0.0.0", ""); err != nil {
		t.Fatal(err)
	}
	addr := e.address(&Snapshot{Foreign: true, Bindings: map[string]string{KindContainer: "k8s"}}, nil, workloadID("dep_1", 0), 8080)
	ep := &ingressv1.Endpoint{Address: addr, DeploymentId: "dep_1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}
	if e.nodesReach()(ep) {
		t.Errorf("a machine would connect to %s by itself", addr)
	}
	if !e.nodesReach()(&ingressv1.Endpoint{Address: "10.1.0.8:8080", DeploymentId: "dep_1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}) {
		t.Error("a container's address goes through the server too")
	}
	if e.nodesReach()(&ingressv1.Endpoint{Address: "10.1.0.1:9000", DeploymentId: "dep_1", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR}) {
		t.Error("a machine would connect to what wakes services, wherever that listens")
	}
	_, port, _ := net.SplitHostPort(addr)
	ep.Address = "127.0.0.1:" + port // 0.0.0.0 is no address to connect to everywhere
	r := &ingressv1.L4Route{Id: "r:tcp", Port: 25565, Protocol: "tcp", Endpoints: []*ingressv1.Endpoint{ep}}
	e.nodeRoutes.relay.set(relayPorts([]RouterNode{{ID: "fra", Carries: true}}, &ingressv1.RouteSnapshot{}, map[string][]*ingressv1.L4Route{"fra": {r}}))
	v := knock(t, e, "fra", from(25565)+"hello")
	_ = v.CloseWrite()
	if line, _ := v.r.ReadString('\n'); line != "kild-env-1.job-a got hello\n" {
		t.Fatalf("the cluster's answer: %q", line)
	}
}
