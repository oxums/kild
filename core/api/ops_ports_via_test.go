package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/portprobe"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	dnsfake "github.com/lu2000luk/kild/plugins/dns/fake"
	nfake "github.com/lu2000luk/kild/plugins/network/fake"
)

// Public ports through another server and who gets to them (D436, D437). The
// machines are fakes that joined for real; between them lies a model of the
// Internet, so nothing leaves this machine.

const (
	hereAddress   = "198.51.100.5" // this server's
	berlinAddress = "203.0.113.7"
	romeAddress   = "192.0.2.9"
)

// internet is who gets to which address and port.
type internet struct {
	mu    sync.Mutex
	waits map[string][2][]byte // "tcp 203.0.113.7:25565" → the question that is answered there, and its answer
	taken map[string]string    // "berlin tcp 25565" → the program that has it
	shut  map[string]bool      // "203.0.113.7:25565": a firewall in front of it drops everything
	other map[string]bool      // something in between takes every connection there
	lies  map[string]uint32    // machine → the port it says it opened
	hangs map[string]bool      // machines that never say whether they opened one
	asked []string             // "server tcp 203.0.113.7:25565", in order
}

func (n *internet) set(f func(*internet)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f(n)
}

// dial is what a machine with the address from meets at to.
func (n *internet) dial(who, from, proto, to string, question []byte) (met string, answer []byte) {
	n.mu.Lock()
	n.asked = append(n.asked, who+" "+proto+" "+to)
	at, there := n.waits[proto+" "+to]
	shut, other := n.shut[to], n.other[to]
	n.mu.Unlock()
	host, port, _ := net.SplitHostPort(to)
	switch {
	case shut:
		return portprobe.Silent, nil
	case other:
		return portprobe.Answered, []byte("220 mail.example.com ready, and enough bytes for an answer")
	case host == hereAddress: // the server opened a real port
		c, err := net.Dial(proto, net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			return portprobe.Refused, nil
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Write(question)
		b, _ := io.ReadAll(c)
		return portprobe.Answered, b
	case !there || !bytes.Equal(at[0], question):
		return portprobe.Refused, nil
	}
	return portprobe.Answered, append(bytes.Clone(at[1]), from...)
}

// machine is one on this Internet. Its first address is where its own connections come from.
func (n *internet) machine(name string, addresses ...string) func(*nodetest.Machine) {
	return func(m *nodetest.Machine) {
		m.Arch.Store(runtime.GOARCH)                              // it can run what the server runs
		if m.Addresses = addresses; addresses[0] == hereAddress { // behind the server's own router
			m.Addresses = []string{"192.168.1.7"}
		}
		m.OpenProbe = func(ctx context.Context, r *nodev1.OpenProbeRequest, send func(*nodev1.OpenProbeResponse) error) error {
			port := r.Port
			if port == 0 {
				port = r.Low
			}
			n.mu.Lock()
			if n.hangs[name] {
				n.mu.Unlock()
				<-ctx.Done()
				return ctx.Err()
			}
			by, taken := n.taken[fmt.Sprintf("%s %s %d", name, r.Protocol, port)]
			for _, a := range addresses {
				if !taken {
					n.waits[r.Protocol+" "+net.JoinHostPort(a, strconv.Itoa(int(port)))] = [2][]byte{r.Question, r.Answer}
				}
			}
			says := port
			if l := n.lies[name]; l != 0 {
				says = l
			}
			n.mu.Unlock()
			if taken {
				return send(&nodev1.OpenProbeResponse{Taken: true, Owner: by})
			}
			defer n.set(func(n *internet) {
				for _, a := range addresses {
					delete(n.waits, r.Protocol+" "+net.JoinHostPort(a, strconv.Itoa(int(port))))
				}
			})
			if err := send(&nodev1.OpenProbeResponse{Port: says}); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		}
		m.DialProbe = func(_ context.Context, r *nodev1.DialProbeRequest) *nodev1.DialProbeResponse {
			met, answer := n.dial(name, addresses[0], r.Protocol, r.Address, r.Question)
			return &nodev1.DialProbeResponse{Met: met, Answer: answer}
		}
	}
}

func (n *internet) questions(to string) (out []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, a := range n.asked {
		if strings.Contains(a, " "+to) {
			out = append(out, a)
		}
	}
	return out
}

// viaHarness is a Kild on hereAddress with fakes that can deploy. The checks of open ports run when a test says so.
func viaHarness(t *testing.T, opts ...func(*api.Options)) (*harness, *client, *internet) {
	h := nodeHarness(t, opts...)
	for k, v := range map[string]any{"mesh.check.interval": 200, "dns.address.ipv4": hereAddress, "net.ports.via.check_interval": 86_400_000, "net.ports.via.failures": 1, "net.ports.test_timeout": 200, "placement.recheck": 1000} {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	// What a node's check asks for: one that has it takes services once it is not cordoned.
	h.as("c/container", cfake.New, "netns", "volume.dir")
	h.as("c/gvisor", cfake.New, "netns", "volume.dir", "sandbox")
	h.as("net/bridge", nfake.New)
	h.fakes()
	if len(opts) > 0 { // withAgent
		for kind, id := range map[string]string{"c": "agent:container", "net": "agent:bridge", "v": "agent:dir"} {
			if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.instance."+kind, id, ""); err != nil {
				t.Fatal(kind, err)
			}
		}
	}
	n := &internet{waits: map[string][2][]byte{}, taken: map[string]string{}, shut: map[string]bool{}, other: map[string]bool{}, lies: map[string]uint32{}, hangs: map[string]bool{}}
	h.api.AskPorts(func(_ context.Context, proto string, to netip.AddrPort, question []byte) (string, []byte, error) {
		met, answer := n.dial("server", hereAddress, proto, to.String(), question)
		return met, answer, nil
	})
	return h, h.setupOwner(), n
}

// joins adds a machine that takes no services, so those stay on the server, and says at which addresses people reach it.
func (c *client) joins(n *internet, name string, addresses ...string) *nodetest.Machine {
	c.h.t.Helper()
	m := c.node(name, n.machine(name, addresses...))
	c.ok("POST", "/v1/nodes/"+name+"/cordon", nil, nil)
	c.ok("PATCH", "/v1/nodes/"+name, map[string]any{"publicAddresses": addresses}, nil)
	c.waitMesh(name+" is on the network", func(v meshView) bool {
		return v.On && !slices.ContainsFunc(v.Paths, func(p meshPathView) bool { return p.State != "direct" })
	})
	return m
}

type portServer struct {
	ID, Name, State, Address, Reason, Fix, Command, On string
	Usable, Current, RunsHere                          bool
}

// portServers asks where a port could open; again: nothing that is known already counts.
func (c *client) portServers(res string, port int, more string) map[string]portServer {
	c.h.t.Helper()
	var v struct{ Items []portServer }
	c.ok("GET", fmt.Sprintf("/v1/resources/%s/ports/servers?check=true&port=%d%s", res, port, more), nil, &v)
	out := map[string]portServer{}
	for _, s := range v.Items {
		out[s.Name] = s
	}
	if len(v.Items) == 0 || len(out) != len(v.Items) {
		c.h.t.Fatalf("the servers: %+v", v.Items)
	}
	return out
}

// game is a service with a public port that runs: tcp 25565 inside, port outside, open on via.
func (c *client) game(env string, port int, via string) string {
	c.h.t.Helper()
	id, _ := c.stageService(env, "game")
	c.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(port, via)), nil)
	c.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	c.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" })
	return id
}

func viaPort(port int, via string) map[string]any {
	d := map[string]any{"kind": "tcp", "port": 25565, "publicPort": port}
	if via != "" {
		d["via"] = via
	}
	return d
}

func portChange(id string, domains ...map[string]any) map[string]any {
	return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"domains": domains}}}
}

type routePort struct {
	Kind, State, Message, Via, ViaName, Address, AppState string
	Port                                                  int
}

func (c *client) waitPort(res, what string, ok func(routePort) bool) (last routePort) {
	c.h.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		var v struct{ Items []routePort }
		if c.ok("GET", "/v1/resources/"+res+"/ports", nil, &v); len(v.Items) == 1 {
			if last = v.Items[0]; ok(last) {
				return last
			}
		}
	}
	c.h.t.Fatalf("never: %s, the port stays %+v", what, last)
	return last
}

// carries reports whether a machine's router has a public TCP port open, whatever Kild says of it.
func carries(t *testing.T, m *nodetest.Machine, port int) bool {
	t.Helper()
	c, ok := m.Conn(deploy.RouterInstance)
	if !ok {
		return false
	}
	res, err := ingressv1connect.NewIngressServiceClient(c.HTTPClient, c.BaseURL).GetStatus(t.Context(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if connect.CodeOf(err) == connect.CodeUnavailable { // the router is only just starting
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(res.Msg.Statuses, func(st *ingressv1.RouteStatus) bool {
		return strings.HasSuffix(st.RouteId, fmt.Sprintf(":tcp:%d", port))
	})
}

// waitCarries is much shorter than a machine keeps its router after its last port.
func waitCarries(t *testing.T, m *nodetest.Machine, port int, want bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); carries(t, m, port) != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("port %d is open on %s: %v, want %v", port, m.Name, !want, want)
		}
	}
}

type portTest struct {
	State, Message string
	Checks         []struct{ Name, Result, Detail string }
}

// tests runs the connection test of a public TCP port. step finds one of its steps, empty when there is none.
func (c *client) tests(res string, port int) (v portTest, step func(name string) (result, detail string)) {
	c.h.t.Helper()
	c.ok("POST", fmt.Sprintf("/v1/resources/%s/ports/tcp/%d/test", res, port), nil, &v)
	return v, func(name string) (string, string) {
		for _, s := range v.Checks {
			if strings.Contains(s.Name, name) {
				return s.Result, s.Detail
			}
		}
		return "", ""
	}
}

func says(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s says %q, without %q", what, got, w)
		}
	}
}

// TestViaPortTaken (edge 1): the port is free here and taken on the other server.
// By which program is told to admins; nothing about these servers to people who
// may not change the service.
func TestViaPortTaken(t *testing.T) {
	h, owner, n := viaHarness(t)
	n.taken["berlin tcp 25565"] = "nginx"
	owner.joins(n, "berlin", berlinAddress)
	p := owner.project("shop")
	id, _ := owner.stageService(p.Environment.ID, "game")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)

	got := owner.portServers(id, 25565, "")["berlin"]
	if got.State != "taken" || got.Usable {
		t.Errorf("berlin: %+v", got)
	}
	says(t, "berlin", got.Reason+". "+got.Fix, "Another program on berlin has TCP port 25565: nginx", "another number")
	if got = owner.portServers(id, 25566, "")["berlin"]; got.State != "reached" || !got.Usable || got.Address != berlinAddress+":25566" {
		t.Errorf("another number on berlin: %+v", got)
	}
	editor, _ := h.member(owner, p, "editor@example.com", "editor")
	if got = editor.portServers(id, 25565, "")["berlin"]; got.State != "taken" || strings.Contains(got.Reason, "nginx") {
		t.Errorf("an editor hears of the machine's programs: %+v", got)
	}
	viewer, _ := h.member(owner, p, "viewer@example.com", "viewer")
	viewer.fails(http.StatusForbidden, "", "GET", "/v1/resources/"+id+"/ports/servers?port=25565", nil)
	stranger, _ := h.member(owner, p, "stranger@example.com", "")
	stranger.fails(http.StatusNotFound, "", "GET", "/v1/resources/"+id+"/ports/servers?port=25565", nil)
}

// TestViaProbesTheWantedPort (edge 2): a hoster's firewall lets 443 in and drops
// the game's port. So that one is tried, and nothing else; with no port picked
// yet, a free one of the range.
func TestViaProbesTheWantedPort(t *testing.T) {
	h, owner, n := viaHarness(t)
	n.shut[berlinAddress+":25565"] = true
	owner.joins(n, "berlin", berlinAddress)
	id, _ := owner.stageService(owner.project("shop").Environment.ID, "game") // a service nobody applied yet works too

	got := owner.portServers(id, 25565, "")["berlin"]
	if got.State != "not_reached" || got.Usable {
		t.Errorf("berlin: %+v", got)
	}
	says(t, "berlin", got.Reason+". "+got.Fix, "Nobody outside gets to TCP port 25565 of berlin", "a connection from server to "+berlinAddress+" got no answer", "Let TCP port 25565 in at the firewall of berlin", "provider")
	if q := n.questions(berlinAddress); !slices.Equal(q, []string{"server tcp " + berlinAddress + ":25565"}) {
		t.Errorf("asked: %v", q)
	}
	if got = owner.portServers(id, 25565, "&kind=udp")["berlin"]; got.State != "not_reached" || !strings.Contains(got.Reason, "UDP port 25565") {
		t.Errorf("UDP: %+v", got)
	}
	low := config.UIDomainsTCPMin.Get(h.cfg, config.Instance)
	if got = owner.portServers(id, 0, "")["berlin"]; got.State != "reached" || got.Address != berlinAddress || len(n.questions(fmt.Sprintf("%s:%d", berlinAddress, low))) != 1 {
		t.Errorf("any port: %+v, asked %v", got, n.questions(berlinAddress))
	}
	n.set(func(n *internet) { delete(n.shut, berlinAddress+":25565"); n.other[berlinAddress+":25565"] = true })
	if got = owner.portServers(id, 25565, "")["berlin"]; got.State != "not_reached" || !strings.Contains(got.Reason, "was answered by something else") {
		t.Errorf("a proxy that takes every connection: %+v", got)
	}
}

// TestLeavingServerComesLast: people get to a server that is being emptied, but it
// is about to be switched off, so it is not the one to offer. One that only takes
// no new work is as good as any.
func TestLeavingServerComesLast(t *testing.T) {
	_, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	id, _ := owner.stageService(owner.project("shop").Environment.ID, "game")
	first := func() portServer {
		t.Helper()
		var v struct{ Items []portServer }
		owner.ok("GET", "/v1/resources/"+id+"/ports/servers?port=25565", nil, &v)
		for _, s := range v.Items {
			if !s.RunsHere {
				return s
			}
		}
		t.Fatal("no other server")
		return portServer{}
	}
	was := first() // the nearer one
	if was.State != "reached" || was.Reason != "" {
		t.Errorf("before: %+v", was)
	}
	owner.ok("POST", "/v1/nodes/"+was.Name+"/drain?confirm=true", nil, nil)
	if got := first(); got.Name == was.Name {
		t.Errorf("while %s is emptied: %+v", was.Name, got)
	}
	got := owner.portServers(id, 25565, "")[was.Name]
	if got.State != "reached" || !got.Usable || got.Command != "kild nodes uncordon "+was.Name {
		t.Errorf("%s: %+v", was.Name, got)
	}
	says(t, was.Name, got.Reason, was.Name+" is being emptied")
}

// TestNotCheckedFromSameAddress (edge 4): both machines stand behind one router,
// so what one finds at the other is about that router. A third one outside knows.
func TestNotCheckedFromSameAddress(t *testing.T) {
	_, owner, n := viaHarness(t)
	owner.joins(n, "berlin", hereAddress)
	n.set(func(n *internet) { n.other[hereAddress+":25565"] = true }) // the router's own page, say
	id, _ := owner.stageService(owner.project("shop").Environment.ID, "game")
	for name, got := range owner.portServers(id, 25565, "") {
		if got.State != "not_checked" || !got.Usable || !strings.Contains(got.Reason, "same network") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	owner.joins(n, "rome", romeAddress)
	got := owner.portServers(id, 25565, "")
	if got["berlin"].State != "not_reached" || !strings.Contains(got["berlin"].Reason, "a connection from rome") {
		t.Errorf("berlin, asked from rome: %+v", got["berlin"])
	}
	if got["rome"].State != "reached" {
		t.Errorf("rome: %+v", got["rome"])
	}
}

// TestViaNodeOverHTTP (edge 5): where people reach a node is not known when its
// connection does not tell, as over HTTP (D426) and Tailscale (D463). It is in the list, and says what is missing.
func TestViaNodeOverHTTP(t *testing.T) {
	_, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"publicAddresses": []string{}}, nil) // it connects from this machine
	id, _ := owner.stageService(owner.project("shop").Environment.ID, "game")
	got := owner.portServers(id, 25565, "")["berlin"]
	if got.State != "not_checked" || !got.Usable || got.Address != "" || got.Command != "kild nodes set berlin --address <its public IP>" {
		t.Errorf("berlin: %+v", got)
	}
	says(t, "berlin", got.Reason, "does not know at which address people reach berlin")
	if q := n.questions(berlinAddress); len(q) != 0 {
		t.Errorf("asked at an address that is not in the server's list: %v", q)
	}
	n2 := owner.portServers(id, 25565, "")["server"]
	if n2.State != "reached" || n2.Address == "" || !n2.RunsHere {
		t.Errorf("the server is a candidate too, tried by berlin: %+v", n2)
	}
}

// TestProbeStranger (edge 6): an address that is not the machine's own proves
// nothing, and what a machine says of its addresses sends nobody there.
func TestProbeStranger(t *testing.T) {
	_, owner, n := viaHarness(t)
	const stranger = "203.0.113.99"
	owner.joins(n, "berlin", berlinAddress)
	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"publicAddresses": []string{stranger}}, nil)
	id, _ := owner.stageService(owner.project("shop").Environment.ID, "game")
	if got := owner.portServers(id, 25565, "")["berlin"]; got.State != "not_reached" || got.Usable {
		t.Errorf("berlin by a stranger's address: %+v", got)
	}
	if q := n.questions(berlinAddress); len(q) != 0 { // its interfaces have that one, as it says itself
		t.Errorf("a machine had Kild ask at %v", q)
	}
	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"publicAddresses": []string{berlinAddress}}, nil)
	n.set(func(n *internet) { n.lies["berlin"] = 22; n.asked = nil })
	if got := owner.portServers(id, 25565, "")["berlin"]; got.State != "not_checked" || len(n.questions(berlinAddress)) != 0 {
		t.Errorf("it opened another port than it was asked for: %+v, asked %v", got, n.questions(berlinAddress))
	}
}

// TestViaIPv6Only (edge 25): of two addresses only one is reached, and that is the one people are told.
func TestViaIPv6Only(t *testing.T) {
	_, owner, n := viaHarness(t)
	const v6 = "2001:db8::7"
	n.shut[berlinAddress+":25565"] = true
	owner.joins(n, "berlin", berlinAddress, v6)
	id := owner.game(owner.project("shop").Environment.ID, 25565, "berlin")
	owner.waitPort(id, "open on berlin", func(p routePort) bool { return p.State == "listening" })
	if got := owner.portServers(id, 25565, "")["berlin"]; got.State != "reached" || got.Address != "["+v6+"]:25565" {
		t.Errorf("berlin: %+v", got)
	}
	owner.waitPort(id, "the address that works", func(p routePort) bool { return p.Address == "["+v6+"]:25565" })
}

// TestViaServerNewAddress (edge 7): the address people are told follows the server.
func TestViaServerNewAddress(t *testing.T) {
	_, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	id := owner.game(owner.project("shop").Environment.ID, 25565, "berlin")
	p := owner.waitPort(id, "open on berlin", func(p routePort) bool { return p.State == "listening" })
	if p.ViaName != "berlin" || p.Address != berlinAddress+":25565" {
		t.Errorf("the port: %+v", p)
	}
	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"publicAddresses": []string{"203.0.113.8"}, "confirm": true}, nil)
	owner.waitPort(id, "its new address", func(p routePort) bool { return p.Address == "203.0.113.8:25565" })
	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"portName": "TCP.example.com.", "confirm": true}, nil)
	owner.waitPort(id, "the name an admin gave it", func(p routePort) bool { return p.Address == "tcp.example.com:25565" })
	if why := owner.fails(http.StatusConflict, "server_machine", "PATCH", "/v1/nodes/server", map[string]any{"portName": "tcp.example.com"}).Detail; !strings.Contains(why, "kild config set ui.forms.domains.tcp_host") {
		t.Errorf("the server's own name for ports is a setting: %s", why)
	}
}

// zone connects a DNS provider with a zone of its own, where Kild keeps the automatic domains.
func (h *harness) zone() string {
	h.t.Helper()
	zone := fmt.Sprintf("apps%d.test", time.Now().UnixNano()) // zones outlive a test
	snap, err := h.host.Create(store.WithActor(context.Background(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: dnsfake.ID, Name: "dns", Config: json.RawMessage(`{"zones":"` + zone + `"}`)})
	if err != nil {
		h.t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := h.host.Get(snap.ID); err == nil && s.State == component.StateServing {
			break
		} else if time.Now().After(end) {
			h.t.Fatalf("the DNS provider does not start: %+v %v", s, err)
		}
	}
	for _, k := range []string{"ui.forms.domains.base", "domains.auto.zone"} {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, zone, ""); err != nil {
			h.t.Fatal(k, err)
		}
	}
	return zone
}

// waitRecord waits until a name has a record in the zone, or none.
func (c *client) waitRecord(zone, name string, want bool) {
	c.h.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		var v struct{ Records []struct{ Name, Type string } }
		c.ok("GET", "/v1/dns/records?domain="+zone, nil, &v)
		if slices.ContainsFunc(v.Records, func(r struct{ Name, Type string }) bool { return r.Name == name }) == want {
			return
		} else if time.Now().After(end) {
			c.h.t.Fatalf("a record of %s: %v, want %v: %+v", name, !want, want, v)
		}
	}
}

// TestServersNameIsItsOwn (edge 28): everybody with the address of a port goes where
// that name leads, so no service gets it, of whatever project and however it asks.
// And a name that a service had first is never shown as a server's.
func TestServersNameIsItsOwn(t *testing.T) {
	h, owner, n := viaHarness(t)
	zone := h.zone()
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	owner.joins(n, "oslo", "192.0.2.77")
	other := owner.project("other")
	editor, _ := h.member(owner, other, "editor@example.com", "editor")
	web, _ := editor.stageService(other.Environment.ID, "web")
	env := "/v1/environments/" + other.Environment.ID
	wants := func(host string) map[string]any {
		return portChange(web, map[string]any{"kind": "generated", "host": "web." + zone}, map[string]any{"kind": "custom", "host": host})
	}

	editor.ok("POST", env+"/changeset/changes", wants("oslo."+zone), nil) // nothing of any server's yet
	editor.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.waitRecord(zone, "oslo", true)
	editor.ok("POST", env+"/changeset/changes", wants("rome."+zone), nil) // it waits in the draft

	open := func(address string) func(routePort) bool {
		return func(p routePort) bool { return p.State == "listening" && p.Address == address }
	}
	id := owner.game(owner.project("a").Environment.ID, 25565, "berlin")
	owner.waitPort(id, "open at berlin's name", open("berlin."+zone+":25565"))
	owner.ok("PATCH", "/v1/nodes/rome", map[string]any{"portName": "rome." + zone}, nil) // the name Kild would give it: Kild makes it all the same
	owner.waitPort(owner.game(owner.project("b").Environment.ID, 25566, "rome"), "open at rome's name", open("rome."+zone+":25566"))
	owner.waitRecord(zone, "rome", true)
	owner.waitPort(owner.game(owner.project("c").Environment.ID, 25567, "oslo"), "open at oslo's address: its name leads to a service", open("192.0.2.77:25567"))

	for what, err := range map[string]problem{
		"what waited in a draft": editor.fails(http.StatusConflict, "domain_taken", "POST", env+"/changeset/apply", map[string]any{"deploy": false}),
		"a new domain":           editor.fails(http.StatusConflict, "domain_taken", "POST", env+"/changeset/changes", wants("Berlin."+zone+".")),
	} {
		says(t, what, err.Detail, "the server ", "--port-name")
	}
	for name, want := range map[string]string{"berlin": "the server berlin", "oslo": ""} { // the second one is web's own
		var free struct {
			Available bool
			Message   string
		}
		editor.ok("GET", "/v1/domains/available?host="+name+"."+zone+"&environmentId="+other.Environment.ID+"&resourceId="+web, nil, &free)
		if free.Available != (want == "") || !strings.Contains(free.Message, want) {
			t.Errorf("%s's name for web: %+v", name, free)
		}
	}
	// The name it has already changes nothing. Another one does not give away the one people know.
	for _, name := range []string{"berlin." + zone, "tcp.example.com"} {
		owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"portName": name, "confirm": name == "tcp.example.com"}, nil)
		owner.waitPort(id, "the name an admin gave it", open(name+":25565"))
		if err := h.api.DNSPass(t.Context()); err != nil {
			t.Fatal(err)
		}
		owner.waitRecord(zone, "berlin", true)
		for _, taken := range []string{name, "berlin." + zone} {
			editor.fails(http.StatusConflict, "domain_taken", "POST", env+"/changeset/changes", wants(taken))
		}
	}
}

// TestServersNamesWithoutTheList (edge 28): Kild starts and cannot read which servers there are. That is not the same as
// having none, so their names stay as they are.
func TestServersNamesWithoutTheList(t *testing.T) {
	h, owner, n := viaHarness(t)
	zone := h.zone()
	owner.joins(n, "berlin", berlinAddress)
	env := owner.project("shop").Environment.ID
	id := owner.game(env, 25565, "berlin")
	owner.waitPort(id, "open at berlin's name", func(p routePort) bool { return p.State == "listening" && p.Address == "berlin."+zone+":25565" })

	if err := h.st.PutRecord(t.Context(), &store.Record{Kind: "node", ID: "nd_unreadable", Scope: "instance", Data: json.RawMessage(`{"name":7}`)}); err != nil {
		t.Fatal(err)
	}
	if err := h.api.Shutdown(t.Context()); err != nil { // a restart: two that run in one process share what is one for the process
		t.Fatal(err)
	}
	again := newHarness(t, func(o *api.Options) { o.Store, o.Keys = h.st, h.keys })
	again.set("dns.address.ipv4", hereAddress)
	again.set("ui.forms.domains.base", zone)
	again.set("domains.auto.zone", zone)
	if err := again.api.DNSPass(t.Context()); err == nil || !strings.Contains(err.Error(), "kild nodes") {
		t.Errorf("it changes records without knowing the servers: %v", err)
	}
	later := again.client()
	later.ok("POST", "/v1/session", map[string]string{"email": "ada@example.com", "password": "correct horse battery"}, nil)
	var free struct{ Available bool }
	if later.ok("GET", "/v1/domains/available?host=berlin."+zone+"&environmentId="+env, nil, &free); free.Available {
		t.Error("berlin's name is free")
	}
}

// TestLastServerLeavesDNS (edge 28): the only other server is removed, and its name goes with it, not at some later look.
func TestLastServerLeavesDNS(t *testing.T) {
	h, owner, n := viaHarness(t)
	zone := h.zone()
	owner.joins(n, "berlin", berlinAddress)
	owner.game(owner.project("shop").Environment.ID, 25565, "berlin")
	owner.waitRecord(zone, "berlin", true)
	says(t, "a new name and no ports in one request", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "PATCH", "/v1/nodes/berlin", map[string]any{"name": "bonn", "carriesPorts": false}).Detail,
		"berlin."+zone, "somebody else can take that name", "Nobody can connect", "TCP 25565 of game")
	owner.ok("DELETE", "/v1/nodes/berlin?confirm=berlin&work=leave", nil, nil)
	owner.waitRecord(zone, "berlin", false)
}

// TestServersNameOutlivesItsPorts (edge 28): people come back to the name they know, so a server keeps it while nothing
// runs behind its ports. It is free once no port's settings name the server any more.
func TestServersNameOutlivesItsPorts(t *testing.T) {
	h, owner, n := viaHarness(t)
	h.set("placement.dns.ttl", 1000) // two times this after its last port a server has none
	h.set("deploy.routes.resync_interval", 1000)
	zone := h.zone()
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	a, b := owner.project("a").Environment.ID, owner.project("b").Environment.ID
	stops, moves := owner.game(a, 25565, "berlin"), owner.game(b, 25566, "rome")
	for id, address := range map[string]string{stops: "berlin." + zone + ":25565", moves: "rome." + zone + ":25566"} {
		owner.waitPort(id, "open at "+address, func(p routePort) bool { return p.State == "listening" && p.Address == address })
	}
	owner.ok("POST", "/v1/resources/"+stops+"/pause", nil, nil)
	owner.ok("POST", "/v1/environments/"+b+"/changeset/changes", portChange(moves, viaPort(25566, "")), nil) // it counts at once
	owner.waitRecord(zone, "rome", false)                                                                    // so berlin has had no port for as long

	says(t, "another name for berlin", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "PATCH", "/v1/nodes/berlin", map[string]any{"name": "bonn"}).Detail, "berlin."+zone, "somebody else can take that name")

	web, _ := owner.stageService(b, "web")
	takes := func(name string) map[string]any {
		return portChange(web, map[string]any{"kind": "custom", "host": name + "." + zone})
	}
	says(t, "a paused service's port", owner.fails(http.StatusConflict, "domain_taken", "POST", "/v1/environments/"+b+"/changeset/changes", takes("berlin")).Detail, "the server berlin")
	owner.ok("POST", "/v1/environments/"+b+"/changeset/changes", takes("rome"), nil)
	owner.waitRecord(zone, "berlin", true)
}

// TestPortNobodyGetsTo (D437): open ports are tried again and again, those that open here too, and one
// that nobody gets to says so once that happened often enough, also while another machine hangs.
// Failures close together are one: a bad moment, however often somebody tries it.
// Whoever is at the firewall then hears at once that it works. People who may only look start no check.
func TestPortNobodyGetsTo(t *testing.T) {
	h, owner, n := viaHarness(t)
	h.set("net.ports.via.failures", 2)
	h.set("net.ports.via.retry", 3_600_000)
	h.set("net.ports.via.check_interval", 200)
	h.set("ui.forms.domains.tcp_host", hereAddress)
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	const berlin, here = berlinAddress + ":25565", hereAddress + ":25566"
	n.set(func(n *internet) { n.hangs["rome"], n.shut[berlin], n.shut[here] = true, true, true })
	open := func(p routePort) bool { return p.State == "listening" }
	shut := func(p routePort) bool { return p.State == "unreachable" }

	rome := owner.game(owner.project("a").Environment.ID, 25567, "rome")
	owner.waitPort(rome, "open on rome", open) // and its check never ends
	shop := owner.project("shop")
	game := owner.game(shop.Environment.ID, 25565, "berlin")
	mine := owner.game(owner.project("b").Environment.ID, 25566, "")
	owner.waitPort(game, "open on berlin", open)
	questions := func() int { return len(n.questions(berlin)) }
	for end := time.Now().Add(15 * time.Second); questions() < 10; time.Sleep(20 * time.Millisecond) { // the server and rome, five times
		if time.Now().After(end) {
			t.Fatalf("%d questions at berlin", questions())
		}
	}
	if p := owner.waitPort(game, "", func(routePort) bool { return true }); p.State != "listening" {
		t.Errorf("five failures in a second count as more than one: %+v", p)
	}
	h.set("net.ports.via.retry", 1000)
	p := owner.waitPort(game, "nobody gets to berlin", shut)
	says(t, "the port", p.Message, "Nobody outside gets to TCP port 25565 of berlin", "Let TCP port 25565 in at the firewall of berlin", "only some addresses in on purpose")
	if p.AppState != "listening" {
		t.Errorf("how the app is behind it: %+v", p)
	}
	says(t, "the port here", owner.waitPort(mine, "nobody gets here", shut).Message, "Nobody outside gets to TCP port 25566 of server")
	owner.waitPort(rome, "nobody knows about rome", open)

	h.set("net.ports.via.check_interval", 86_400_000)
	for was := -1; was != questions(); time.Sleep(300 * time.Millisecond) { // the last check may be on its way
		was = questions()
	}
	asked := questions()
	viewer, _ := h.member(owner, shop, "viewer@example.com", "viewer")
	look := func(when string) {
		t.Helper()
		v, step := viewer.tests(game, 25565)
		result, detail := step("People outside get to TCP port 25565 of berlin")
		if v.State != "unreachable" || result != "failed" || questions() != asked {
			t.Errorf("%s: %+v, and %d questions, %d before", when, v, questions(), asked)
		}
		says(t, when, detail, "Let TCP port 25565 in at the firewall of berlin", " Tried on 20", " UTC.")
	}
	look("a viewer's test")
	n.set(func(n *internet) { delete(n.shut, berlin); delete(n.shut, here) })
	look("a viewer's test after the firewall was opened")
	v, step := owner.tests(game, 25565)
	if result, detail := step("People outside get to"); v.State != "listening" || result != "ok" || detail != "" {
		t.Errorf("the owner's test: %+v", v)
	}
	if result, _ := step("berlin gets to the app"); result != "ok" {
		t.Errorf("the way to the app: %+v", v)
	}
	owner.waitPort(game, "people get to berlin", open)
	if v, step = owner.tests(mine, 25566); len(v.Checks) == 0 {
		t.Errorf("the test here: %+v", v)
	} else if result, _ := step("People outside get to TCP port 25566 of server"); result != "ok" {
		t.Errorf("the test here: %+v", v)
	}
	owner.waitPort(mine, "people get here", open)
}

// TestOnlyBuildsCarriesNoPorts (edge 8): a machine that only builds carries no ports, so
// giving it that role asks. An admin may let it carry them all the same, and then it is
// part of the network between nodes, or nothing would get to the app.
func TestOnlyBuildsCarriesNoPorts(t *testing.T) {
	_, owner, n := viaHarness(t)
	m := owner.joins(n, "berlin", berlinAddress)
	id := owner.game(owner.project("shop").Environment.ID, 25565, "berlin")
	open := func(p routePort) bool { return p.State == "listening" }
	owner.waitPort(id, "open on berlin", open)
	waitCarries(t, m, 25565, true)

	const role = "/v1/nodes/berlin/role"
	builds := map[string]any{"role": "builds"}
	says(t, "the role", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "PUT", role, builds).Detail,
		"nobody can connect", "TCP 25565 of game", "kild nodes set berlin --carries-ports on")
	owner.ok("PUT", role+"?confirm=true", builds, nil)
	says(t, "the port", owner.waitPort(id, "berlin only builds", func(p routePort) bool { return p.State == "unreachable" }).Message, "berlin carries no ports")
	waitCarries(t, m, 25565, false)
	owner.waitMesh("nothing needs a way to berlin", func(v meshView) bool { return !v.On })

	owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"carriesPorts": true}, nil)
	owner.waitPort(id, "open again", open)
	waitCarries(t, m, 25565, true)
	owner.waitMesh("berlin has a way to the app", func(v meshView) bool { return v.On && len(v.Members) == 2 })
}

// TestRightTakenWhileAway (edge 8): a machine that is away when it loses the right to carry ports still has them open.
// They close as soon as it is back, however long it was away, also when it takes its time to say that it has them.
func TestRightTakenWhileAway(t *testing.T) {
	h, owner, n := viaHarness(t)
	m := owner.joins(n, "berlin", berlinAddress)
	id := owner.game(owner.project("shop").Environment.ID, 25565, "berlin")
	const berlin = "/v1/nodes/berlin"
	h.set("placement.recheck", 60_000)
	h.set("deploy.routes.resync_interval", 3_600_000) // nothing else sends berlin its table
	m.Slow.Store(1500)
	for _, away := range []time.Duration{0, 0, 2200 * time.Millisecond} { // the last time longer than two times placement.dns.ttl
		owner.ok("PATCH", berlin, map[string]any{"carriesPorts": true}, nil)
		owner.waitPort(id, "open on berlin", func(p routePort) bool { return p.State == "listening" })
		waitCarries(t, m, 25565, true)
		m.Cut()
		owner.waitNode("berlin", func(n nodeView) bool { return n.Stale })
		owner.ok("PATCH", berlin, map[string]any{"carriesPorts": false, "confirm": true}, nil)
		owner.waitPort(id, "berlin carries none", func(p routePort) bool { return strings.Contains(p.Message, "carries no ports") })
		if !carries(t, m, 25565) {
			t.Fatal("Kild closed a port on a machine it does not reach")
		}
		time.Sleep(away)
		m.Connect()
		waitCarries(t, m, 25565, false)
		if m.Slow.Swap(0) == 0 {
			h.set("placement.dns.ttl", 1000)
		}
	}
}

// cameFrom is a connection whose other end has this address.
type cameFrom struct {
	net.Conn
	addr netip.Addr
}

func (c cameFrom) RemoteAddr() net.Addr { return &net.TCPAddr{IP: c.addr.AsSlice(), Port: 40000} }

// TestRelayTellsNodesApart (edges 14 and 15): which machine asks is what the network between
// nodes says of its address, and only the one that carries the port wakes the service.
func TestRelayTellsNodesApart(t *testing.T) {
	h, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	env := owner.project("shop").Environment.ID
	id := owner.game(env, 25565, "berlin")
	owner.waitPort(id, "open on berlin", func(p routePort) bool { return p.State == "listening" })
	owner.ok("POST", "/v1/resources/"+id+"/sleep", nil, nil)
	owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "sleeping" })
	at := map[string]netip.Addr{"nobody": netip.MustParseAddr("127.0.0.1")}
	for _, m := range owner.waitMesh("three machines", func(v meshView) bool { return len(v.Members) == 3 }).Members {
		at[m.Name] = netip.MustParseAddr(m.Address)
		if m.ID == "server" {
			at["server"] = at[m.Name]
		}
	}
	knock := func(who string) net.Conn {
		here, there := net.Pipe()
		t.Cleanup(func() { _ = here.Close() })
		go h.api.Relay(cameFrom{there, at[who]})
		_ = here.SetDeadline(time.Now().Add(15 * time.Second))
		_, _ = here.Write(netx.ProxyHeader(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 44), Port: 5}, &net.TCPAddr{IP: net.ParseIP(berlinAddress), Port: 25565}))
		return here
	}
	for _, who := range []string{"nobody", "server", "rome"} {
		if !at[who].IsValid() {
			t.Fatalf("%s has no address: %v", who, at)
		}
		if _, err := knock(who).Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%s is not sent away: %v", who, err)
		}
	}
	owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "sleeping" })
	knock("berlin")
	owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" })
}

// TestRemoveNodeWithPorts (edge 8): whatever takes a public port from the people who
// use it names the port and asks, and afterwards it is closed there and says what to do.
func TestRemoveNodeWithPorts(t *testing.T) {
	h, owner, n := viaHarness(t)
	m := owner.joins(n, "berlin", berlinAddress)
	env := owner.project("shop").Environment.ID
	id := owner.game(env, 25565, "berlin")
	open := func(p routePort) bool { return p.State == "listening" }
	owner.waitPort(id, "open on berlin", open)

	const berlin, confirm = "/v1/nodes/berlin", "confirmation_required"
	asks := func(what, method, path string, body any, want ...string) {
		t.Helper()
		says(t, what, owner.fails(http.StatusPreconditionRequired, confirm, method, path, body).Detail, append(want, "TCP 25565 of game")...)
	}
	asks("draining", "POST", berlin+"/drain", nil, "stay open there")
	asks("removing", "DELETE", berlin, nil, "nobody can connect")
	asks("no ports", "PATCH", berlin, map[string]any{"carriesPorts": false}, "Nobody can connect")
	asks("a name", "PATCH", berlin, map[string]any{"portName": "tcp.example.com"}, berlinAddress)
	owner.ok("PATCH", berlin, map[string]any{"region": "eu", "carriesPorts": true, "name": "berlin"}, nil) // nothing of that takes a port
	if p := owner.waitPort(id, "as before", open); p.Address != berlinAddress+":25565" || !carries(t, m, 25565) {
		t.Errorf("a question changed something: %+v", p)
	}

	owner.ok("PATCH", berlin, map[string]any{"carriesPorts": false, "confirm": true}, nil)
	p := owner.waitPort(id, "berlin carries none", func(p routePort) bool { return p.State == "unreachable" })
	says(t, "the port", p.Message, "berlin carries no ports", "kild nodes set berlin --carries-ports on", "kild ports via game 25565/tcp <server>")
	waitCarries(t, m, 25565, false)
	if v, step := owner.tests(id, 25565); v.State != "unreachable" {
		t.Errorf("a test while berlin carries none: %+v", v)
	} else if result, detail := step("berlin carries the port"); result != "failed" || !strings.Contains(detail, "--carries-ports on") {
		t.Errorf("a test while berlin carries none: %+v", v)
	} else if result, _ := step("gets to the app"); result != "" {
		t.Errorf("a test says something about the way to an app nobody asked for: %+v", v)
	}
	if got := owner.portServers(id, 25565, "")["berlin"]; got.State != "not_allowed" || got.Usable || got.Command != "kild nodes set berlin --carries-ports on" {
		t.Errorf("berlin among the servers: %+v", got)
	}
	owner.fails(http.StatusConflict, "server_carries_no_ports", "POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, "berlin"), viaPort(25566, "berlin")))
	owner.ok("PATCH", berlin, map[string]any{"carriesPorts": true}, nil)
	owner.waitPort(id, "open again", open)
	waitCarries(t, m, 25565, true)

	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.ports.via.enabled", false, ""); err != nil {
		t.Fatal(err)
	}
	p = owner.waitPort(id, "off for everybody", func(p routePort) bool { return p.State == "unreachable" })
	says(t, "the port", p.Message, "turned off", "kild config set net.ports.via.enabled true")
	waitCarries(t, m, 25565, false)
	owner.fails(http.StatusConflict, "ports_via_off", "POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, "berlin"), viaPort(25566, "berlin")))
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "net.ports.via.enabled", true, ""); err != nil {
		t.Fatal(err)
	}
	owner.waitPort(id, "on again", open)

	web := owner.game(owner.project("web").Environment.ID, 443, "berlin")
	owner.waitPort(web, "open on berlin", open)
	says(t, "public traffic", owner.fails(http.StatusConflict, "port_in_use", "PATCH", berlin, map[string]any{"public": true}).Detail, "80 and 443", "TCP 443 of game", "kild ports via")

	owner.ok("DELETE", berlin+"?confirm=berlin", nil, nil)
	p = owner.waitPort(id, "berlin is gone", func(p routePort) bool { return p.State == "unreachable" })
	says(t, "the port", p.Message, "not part of this Kild any more", "kild ports via game 25565/tcp <server>")
	// The list with the port can still be edited, and nothing new can go there.
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, p.Via), viaPort(25566, "")), nil)
	says(t, "a new port", owner.fails(http.StatusUnprocessableEntity, "unknown_server", "POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25567, "berlin"))).Detail, `no server "berlin"`, "There are: server")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, "server")), nil) // no `via` any more, which counts at once
	if p = owner.waitPort(id, "open here", open); p.Via != "" || p.ViaName != "" {
		t.Errorf("the port: %+v", p)
	}
}

// TestViaConflict (edge 13): two people open one port on two servers. Where it
// opens needs no restart, so the first one's choice counts at once; the second
// one's draft is older and gets the usual conflict instead of undoing it.
func TestViaConflict(t *testing.T) {
	h, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	owner.joins(n, "rome", romeAddress)
	p := owner.project("shop")
	env := p.Environment.ID
	id := owner.game(env, 25565, "")
	first := owner.waitPort(id, "open here", func(p routePort) bool { return p.State == "listening" })
	bob, _ := h.member(owner, p, "bob@example.com", "editor")
	changes, apply := "/v1/environments/"+env+"/changeset/changes", "/v1/environments/"+env+"/changeset/apply"
	bob.ok("POST", changes, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"healthcheckPath": "/up"}}}, nil) // he is in the middle of something

	var cs changeset
	if owner.ok("POST", changes, portChange(id, viaPort(25565, "berlin")), &cs); len(cs.Changes) != 0 {
		t.Fatalf("it waits for an apply: %+v", cs)
	}
	owner.waitPort(id, "open on berlin at once", func(p routePort) bool { return p.State == "listening" && p.ViaName == "berlin" })
	var deps []struct{ ID string }
	if owner.ok("GET", "/v1/resources/"+id+"/deployments", nil, &deps); len(deps) != 1 {
		t.Errorf("it was deployed again: %+v", deps)
	}
	if bob.ok("POST", changes, portChange(id, viaPort(25565, "rome")), &cs); !strings.Contains(fmt.Sprint(cs.Changes), "domains") {
		t.Fatalf("bob's choice is not in his draft: %+v", cs)
	}
	bob.fails(http.StatusConflict, "", "POST", apply, map[string]any{"deploy": true})
	if got := bob.waitPort(id, "where alice opened it", func(p routePort) bool { return p.ViaName == "berlin" }); got.Address == first.Address {
		t.Errorf("the port: %+v", got)
	}

	// Carol sends it home, and alice, who has nothing staged, to berlin again.
	carol, _ := h.member(owner, p, "carol@example.com", "editor")
	carol.ok("POST", changes, portChange(id, viaPort(25565, "")), nil)
	owner.waitPort(id, "home", func(p routePort) bool { return p.ViaName == "" })
	owner.ok("POST", changes, portChange(id, viaPort(25565, "berlin")), nil)
	owner.waitPort(id, "on berlin again", func(p routePort) bool { return p.ViaName == "berlin" })
}

// TestPortTakenMeanwhile: a port that a service gave away does not come back with an older version of it, nor does
// a document give two services one. So a number leads to one service, whichever server it is open on.
func TestPortTakenMeanwhile(t *testing.T) {
	_, owner, n := viaHarness(t)
	berlin, rome := owner.joins(n, "berlin", berlinAddress), owner.joins(n, "rome", romeAddress)
	a, b := owner.project("pa").Environment.ID, owner.project("pb").Environment.ID
	id := owner.game(a, 25565, "berlin")
	old := owner.waitStatus(a, id, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	owner.ok("POST", "/v1/environments/"+a+"/changeset/changes", portChange(id), nil)
	owner.ok("POST", "/v1/environments/"+a+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(a, id, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != old })
	other := owner.game(b, 25565, "rome")
	waitCarries(t, rome, 25565, true)
	says(t, "the old version", owner.fails(http.StatusConflict, "port_taken", "POST", "/v1/deployments/"+old+"/rollback", nil).Detail,
		"“game”", "tcp port 25565", "a service in another project", "in the version you want back")
	waitCarries(t, berlin, 25565, false)

	second, _ := owner.stageService(b, "second")
	owner.ok("POST", "/v1/environments/"+b+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var doc struct{ Document map[string]any }
	res := owner.do("GET", "/v1/environments/"+b+"/document", nil, &doc)
	doc.Document["resources"].(map[string]any)[second].(map[string]any)["spec"].(map[string]any)["config"] = map[string]any{"domains": []any{viaPort(25565, "berlin")}}
	says(t, "one port twice", owner.fails(http.StatusConflict, "port_taken", "PUT", "/v1/environments/"+b+"/document", map[string]any{"document": doc.Document}, "If-Match: "+res.Header.Get("ETag")).Detail,
		"“second” and “game”", "tcp port 25565", "one service only")

	owner.ok("POST", "/v1/environments/"+b+"/changeset/changes", portChange(other, viaPort(25566, "rome")), nil)
	owner.ok("POST", "/v1/environments/"+b+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.ok("POST", "/v1/deployments/"+old+"/rollback", nil, nil) // nobody has it any more
	waitCarries(t, berlin, 25565, true)

	// Its settings do not have the port, and that version does. Then the service is deleted, and only the old version is left.
	again := portChange(other, viaPort(25565, "rome"))
	says(t, "a port of an older version", owner.fails(http.StatusConflict, "port_taken", "POST", "/v1/environments/"+b+"/changeset/changes", again).Detail,
		"a service in another project", "an older version of it runs")
	owner.ok("POST", "/v1/environments/"+a+"/changeset/changes", map[string]any{"op": "delete", "resourceId": id}, nil)
	owner.ok("POST", "/v1/environments/"+a+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	for end := time.Now().Add(15 * time.Second); owner.do("POST", "/v1/environments/"+b+"/changeset/changes", again, nil).StatusCode >= 300; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the port of a deleted service stays taken")
		}
	}
	owner.ok("POST", "/v1/environments/"+b+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.fails(http.StatusConflict, "port_taken", "POST", "/v1/deployments/"+old+"/rollback", nil)
}

// Project files name a server, the document has its id, and one there is none of is a problem of the plan that names
// those there are. What was opened where is in the audit log.
func TestViaInProjectFiles(t *testing.T) {
	_, owner, n := viaHarness(t)
	owner.joins(n, "berlin", berlinAddress)
	p := owner.project("shop")
	o := oneEnv{owner, p.Environment.ID}
	file := func(via string) iacMap {
		d := iacMap{"kind": "tcp", "port": 25565, "publicPort": 25565}
		if via != "" {
			d["via"] = via
		}
		return iacMap{"resource": iacMap{"kind": "service", "spec": iacMap{"source": iacMap{"image": "nginx:1"}, "config": iacMap{"domains": []iacMap{d}}}}}
	}
	via := func() (named, id string) {
		t.Helper()
		named = fmt.Sprint(o.state().Resources[0].Resource.Spec.Config["domains"].([]any)[0].(map[string]any)["via"])
		head, err := o.h.st.GetRevision(context.Background(), o.env, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range head.Document.Resources {
			id = string(r.Spec)
		}
		return named, id
	}
	var node nodeView
	owner.ok("GET", "/v1/nodes/berlin", nil, &node)
	o.put("game", file("Berlin"))
	if named, spec := via(); named != "berlin" || !strings.Contains(spec, `"via":"`+node.ID+`"`) {
		t.Errorf("the file says %s, the document %s", named, spec)
	}
	if again := o.put("game", file("berlin")); len(again.Fields) != 0 || len(again.Deployments) != 0 {
		t.Errorf("the same file changes something: %+v", again)
	}
	says(t, "a server there is none of", o.fails(http.StatusUnprocessableEntity, "iac_invalid", "PUT", o.at("game"), file("paris")).Detail, `no server "paris"`, "There are: server, berlin")
	o.put("game", file("server"))
	if named, spec := via(); named != "<nil>" || strings.Contains(spec, `"via"`) {
		t.Errorf("open here again: the file says %s, the document %s", named, spec)
	}
	var log struct {
		Items []struct {
			TargetName string
			Meta       struct {
				Environment string
				Ports       []struct {
					Kind     string
					Port     int
					From, To string
				}
			}
		}
	}
	owner.ok("GET", "/v1/audit?action=port.server&limit=10", nil, &log)
	if len(log.Items) != 2 || log.Items[0].TargetName != "game" || fmt.Sprint(log.Items[0].Meta.Ports) != "[{tcp 25565 berlin server}]" || fmt.Sprint(log.Items[1].Meta.Ports) != "[{tcp 25565  berlin}]" {
		t.Errorf("the audit log: %+v", log.Items)
	}
}
