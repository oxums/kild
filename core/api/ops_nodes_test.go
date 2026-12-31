package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	"github.com/lu2000luk/kild/plugins/hostreq"
	nfake "github.com/lu2000luk/kild/plugins/network/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

type nodeJoin struct {
	ID, Token, Command, Rejoin, NodeID, Via string
	Servers                                 []string
	Ways                                    []nodeWay
	Listener                                struct {
		Address, Via, Warning, Error string
		Ways                         []nodeWay
		Own                          []struct{ Address, Kind string }
	}
}

type nodeWay struct {
	Via, Problem, Command, Rejoin string
	Servers                       []string
	Asks                          bool
}

type nodeView struct {
	ID, Name, State, Detail  string
	Via, Direct              string
	Server, Usable, Cordoned bool
	Stale                    bool
	Usage                    *struct{ CPUCores float64 }
	Checks                   []struct{ Name string }
	Drain                    *struct{ Done bool }
	Role                     string
	Builds                   struct{ OK bool }
	Work                     []struct {
		Kind, ID, Name string
		Running        bool
	}
}

// nodeHarness listens for nodes on a free loopback port and gives up on a silent one after half a second.
func nodeHarness(t *testing.T, opts ...func(*api.Options)) *harness {
	h := newHarness(t, opts...)
	free, err := net.Listen("tcp", "127.0.0.1:0") // a join command names the port, so it has to be known
	if err != nil {
		t.Fatal(err)
	}
	_ = free.Close()
	for k, v := range map[string]any{"cluster.listen.default": free.Addr().String(), "cluster.advertise": "127.0.0.1", "cluster.call.timeout": 500, "cluster.heartbeat.interval": 100, "cluster.join.refusal_delay": 0, "cluster.https.check_interval": 0} {
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	return h
}

// node adds a machine through the API's own command.
func (c *client) node(name string, change ...func(*nodetest.Machine)) *nodetest.Machine {
	c.h.t.Helper()
	var j nodeJoin
	c.ok("POST", "/v1/nodes/join-tokens", map[string]any{"name": name}, &j)
	m := nodetest.Join(c.h.t, j.Token, []string{j.Listener.Address}, name+".example", change...)
	c.waitNode(name, func(n nodeView) bool { return n.State != "joining" && n.Usage != nil })
	return m
}

func (c *client) waitNode(ref string, ok func(nodeView) bool) (n nodeView) {
	c.h.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n = nodeView{}
		if c.ok("GET", "/v1/nodes/"+ref, nil, &n); ok(n) {
			return n
		}
		if time.Now().After(end) {
			c.h.t.Fatalf("node %s stays %+v", ref, n)
		}
	}
}

// TestNodesAdminOnly: only instance admins see machines or change them, through
// every route, and a token without the instance's rights does not help an admin.
func TestNodesAdminOnly(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	m := owner.node("berlin")
	p := owner.project("shop")
	member := h.user(owner, "m@example.com", "user")
	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "ci", "projectId": p.Project.ID, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	project := h.bearer(tok.Secret)

	id := "/v1/nodes/" + m.ID
	routes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/nodes", nil}, {"GET", id, nil}, {"GET", "/v1/nodes/server", nil}, {"POST", "/v1/nodes/join-tokens", map[string]any{}},
		{"GET", "/v1/nodes/join-tokens/x", nil}, {"DELETE", "/v1/nodes/join-tokens/x", nil}, {"PATCH", "/v1/nodes/join-tokens/x", map[string]any{"via": "http"}},
		{"PATCH", id, map[string]any{"name": "mine", "via": "http"}}, {"DELETE", id + "?confirm=berlin", nil},
		{"PUT", id + "/role?confirm=true", map[string]any{"role": "services_and_builds"}},
		{"POST", id + "/cordon", nil}, {"POST", id + "/uncordon", nil}, {"POST", id + "/check", nil}, {"POST", id + "/update", nil},
		{"POST", id + "/drain?confirm=true&force=true", nil}, {"POST", id + "/drain?cancel=true", nil},
		{"GET", "/v1/nodes/mesh", nil}, {"POST", "/v1/nodes/mesh/test", map[string]any{"a": "server", "b": "berlin"}}, {"PUT", "/v1/nodes/mesh/relay", map[string]any{"a": "server", "b": "berlin", "relay": true}},
		{"GET", "/v1/nodes/emulation", nil}, {"POST", id + "/emulation/amd64", nil}, {"DELETE", id + "/emulation/amd64?confirm=true", nil},
		{"POST", "/v1/network/renumber?confirm=true", nil},
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	owner.ok("GET", "/v1/openapi.json", nil, &spec)
	documented := 0
	for path, ops := range spec.Paths {
		if strings.HasPrefix(path, "/v1/nodes") {
			documented += len(ops)
		}
	}
	if documented != len(routes)-3 { // server is a value of {id}, drain is in the list twice, and renumber is under /v1/network
		t.Fatalf("%d node operations are documented, %d are checked here: add the new one", documented, len(routes)-3)
	}
	anon := h.client()
	for _, r := range routes {
		member.fails(http.StatusForbidden, "admin_only", r.method, r.path, r.body)
		if res := project.do(r.method, r.path, r.body, nil); res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusNotFound { // 404: reads hide what a token cannot see
			t.Errorf("a project's token on %s %s: %d", r.method, r.path, res.StatusCode)
		}
		if res := anon.do(r.method, r.path, r.body, nil); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("signed out on %s %s: %d", r.method, r.path, res.StatusCode)
		}
	}
	// Refused means nothing happened.
	if n := owner.waitNode(m.ID, func(nodeView) bool { return true }); n.Name != "berlin" || n.Cordoned || n.Drain != nil || n.Role != "services" {
		t.Fatalf("after refusals: %+v", n)
	}
	for _, path := range []string{"/v1/capacity", "/v1/cache/images?node=" + m.ID} {
		member.fails(http.StatusForbidden, "", "GET", path, nil)
	}
}

// TestNodeJoinCommand: the command says everything the machine needs, once.
func TestNodeJoinCommand(t *testing.T) {
	h := nodeHarness(t, func(o *api.Options) { o.Version = "1.4.0" })
	owner := h.setupOwner()
	var a, b nodeJoin
	body := map[string]any{"name": "berlin"}
	res := owner.do("POST", "/v1/nodes/join-tokens", body, &a, "Idempotency-Key: same")
	if res.StatusCode != http.StatusCreated || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d, Cache-Control %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	// A repeated request makes a new command: the secret is stored nowhere, not even to answer again.
	owner.ok("POST", "/v1/nodes/join-tokens", body, &b, "Idempotency-Key: same")
	if a.Token == b.Token || a.ID == b.ID {
		t.Fatal("the first answer was kept and sent again")
	}
	want := "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | KILD_JOIN_TOKEN=" + a.Token + " sh -s -- --node --version 1.4.0 --via tcp --server '" + a.Servers[0] + "'"
	if a.Command != want {
		t.Errorf("command\n%s\nwant\n%s", a.Command, want)
	}
	if want := "echo " + a.Token + " | sudo kild agent join - --via tcp --server '" + a.Servers[0] + "'"; a.Rejoin != want {
		t.Errorf("rejoin %q", a.Rejoin)
	}
	// The secret is shown once.
	for _, path := range []string{"/v1/nodes", "/v1/nodes/join-tokens/" + a.ID, "/v1/audit"} {
		res := owner.do("GET", path, nil, nil)
		raw := make([]byte, 1<<20)
		n, _ := res.Body.Read(raw)
		if secret := a.Token[strings.LastIndex(a.Token, "_")+1:]; strings.Contains(string(raw[:n]), secret) {
			t.Errorf("GET %s holds the secret", path)
		}
	}
	nodetest.Join(t, a.Token, []string{a.Listener.Address}, "x")
	var used nodeJoin
	if owner.ok("GET", "/v1/nodes/join-tokens/"+a.ID, nil, &used); used.NodeID == "" {
		t.Fatalf("a used command: %+v", used)
	}
	owner.fails(http.StatusConflict, "", "DELETE", "/v1/nodes/join-tokens/"+a.ID, nil)
	if res := owner.do("DELETE", "/v1/nodes/join-tokens/"+b.ID, nil, nil); res.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d", res.StatusCode)
	}

	var again nodeJoin
	owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"replace": "berlin"}, &again)
	if !strings.HasSuffix(again.Command, " --replace") || !strings.HasSuffix(again.Rejoin, " --replace") {
		t.Errorf("replace: %q and %q", again.Command, again.Rejoin)
	}
	owner.fails(http.StatusConflict, "server_machine", "POST", "/v1/nodes/join-tokens", map[string]any{"replace": "server"})
	// A name ends up in a command people run as root.
	for _, name := range []string{"a; reboot", "$(id)", "a b", "-x", "server"} {
		if res := owner.do("POST", "/v1/nodes/join-tokens", map[string]any{"name": name}, nil); res.StatusCode < 400 {
			t.Errorf("the name %q was taken", name)
		}
	}
}

// TestNodesBehindCloudflare: a dashboard opened through a tunnel gives a command
// for HTTP that works as it is, with no setting and no warning, and so does the CLI
// on the server itself from then on. The tunnel's name never gets a port.
func TestNodesBehindCloudflare(t *testing.T) {
	h := nodeHarness(t)
	h.set("cluster.advertise", "")
	owner := h.setupOwner()
	command := func(headers ...string) (j nodeJoin) {
		t.Helper()
		owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{}, &j, headers...)
		return j
	}
	if p := owner.fails(http.StatusUnprocessableEntity, "address_needed", "POST", "/v1/nodes/join-tokens", map[string]any{}); !strings.Contains(p.Detail, "This Kild knows no address of this server that other machines reach. Name an address") {
		t.Errorf("on the server, with no address known: %+v", p)
	}
	if j := command("Host: 192.168.1.5:3000"); j.Via != "tcp" || len(j.Servers) != 1 || !strings.HasPrefix(j.Servers[0], "192.168.1.5:") || j.Listener.Warning != "" || j.Ways[1].Command != "" || !strings.Contains(j.Ways[1].Problem, "server.public_url") {
		t.Errorf("reached directly: %+v", j)
	}
	// Another proxy may be on this machine or on any other, so its name gets a port only from somebody who types it.
	proxy := []string{"Host: kild.example.com", "X-Forwarded-Proto: https"}
	if j := command(proxy...); j.Via != "http" || !slices.Equal(j.Servers, []string{"https://kild.example.com"}) || !j.Ways[0].Asks || j.Ways[0].Command != "" || j.Listener.Warning != "" {
		t.Errorf("behind a proxy: %+v", j)
	}
	var named nodeJoin
	if owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"server": "kild.example.com"}, &named, proxy...); named.Via != "tcp" || !strings.Contains(named.Command, " --via tcp --server 'kild.example.com:") {
		t.Errorf("behind a proxy, its name typed: %+v", named)
	}
	cloudflare := []string{"Host: kild.example.com", "Cf-Ray: 8c1f2d3e4f5a6b7c-AMS", `Cf-Visitor: {"scheme":"https"}`}
	// A token that only reads sees the same, and leaves no address behind for the others.
	var ro struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "ro", "scopes": []string{"read"}, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &ro)
	var list struct{ Listener struct{ Servers []string } }
	h.bearer(ro.Secret).ok("GET", "/v1/nodes", nil, &list, cloudflare...)
	if !slices.Equal(list.Listener.Servers, []string{"https://kild.example.com"}) {
		t.Errorf("a token that only reads: %+v", list)
	}
	owner.fails(http.StatusUnprocessableEntity, "address_needed", "POST", "/v1/nodes/join-tokens", map[string]any{}) // as before
	for _, headers := range [][]string{cloudflare, nil} {                                                            // the dashboard, then the CLI on the server
		j := command(headers...)
		if j.Via != "http" || !slices.Equal(j.Servers, []string{"https://kild.example.com"}) || !strings.HasSuffix(j.Command, " --via http --server 'https://kild.example.com'") || j.Listener.Warning+j.Listener.Error != "" {
			t.Errorf("behind Cloudflare, with %v: %+v", headers, j)
		}
		if tcp := j.Ways[0]; !tcp.Asks || tcp.Command+tcp.Rejoin != "" || len(tcp.Servers) != 0 || strings.Contains(tcp.Problem, "kild.example.com") {
			t.Errorf("TCP with the tunnel's name, with %v: %+v", headers, tcp)
		}
		if p := owner.fails(http.StatusUnprocessableEntity, "address_needed", "POST", "/v1/nodes/join-tokens", map[string]any{"via": "tcp"}, headers...); strings.Contains(p.Detail, "kild.example.com") || !strings.Contains(p.Detail, "kild nodes add --via tcp --at ") {
			t.Errorf("TCP without an address, with %v: %s", headers, p.Detail)
		}
		owner.fails(http.StatusUnprocessableEntity, "invalid", "POST", "/v1/nodes/join-tokens", map[string]any{"server": "kild.example.com"}, headers...)
	}
	// It is known after a restart too, with the public address set as the guide says,
	// until an admin comes by that name without Cloudflare.
	again := nodeHarness(t, func(o *api.Options) { o.Store, o.Keys = h.st, h.keys })
	again.set("cluster.advertise", "")
	again.set("server.public_url", "https://kild.example.com")
	later := again.client()
	later.ok("POST", "/v1/session", map[string]string{"email": "ada@example.com", "password": "correct horse battery"}, nil)
	for what, headers := range map[string][]string{"on the server": nil, "in the LAN": {"Host: 192.168.1.5:3000"}} {
		later.fails(http.StatusUnprocessableEntity, "address_needed", "POST", "/v1/nodes/join-tokens", map[string]any{"via": "tcp"}, headers...)
		if p := later.fails(http.StatusUnprocessableEntity, "invalid", "POST", "/v1/nodes/join-tokens", map[string]any{"server": "kild.example.com", "keep": true}, headers...); !strings.Contains(p.Detail, "leads to the tunnel or proxy") {
			t.Errorf("after a restart, %s: %s", what, p.Detail)
		}
	}
	later.ok("GET", "/v1/nodes", nil, nil, proxy...)
	if _, err := h.st.GetRecord(t.Context(), "node.name", "cloudflare"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the name leads here now, and Kild still thinks it is Cloudflare's: %v", err)
	}
	later.ok("POST", "/v1/nodes/join-tokens", map[string]any{"server": "kild.example.com"}, nil)

	// An address for this command only, which also names the dashboard's: there the
	// machine says that TCP does not get through.
	var j nodeJoin
	owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"via": "tcp", "server": "192.168.1.5:9000"}, &j, cloudflare...)
	if !strings.HasSuffix(j.Command, " --via tcp --server '192.168.1.5:9000' --server 'https://kild.example.com'") || j.Command != j.Ways[0].Command || !strings.HasSuffix(j.Ways[1].Command, " --via http --server 'https://kild.example.com'") {
		t.Errorf("an address for one command: %+v", j)
	}
	if j := command(cloudflare...); j.Via != "http" {
		t.Errorf("it changed the next one: %+v", j)
	}
	owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"via": "tcp", "server": "192.168.1.5:9000", "keep": true}, nil, cloudflare...)
	if j := command(cloudflare...); j.Via != "tcp" || !slices.Equal(j.Servers, []string{"192.168.1.5:9000"}) || link.SetAdvertise.Get(h.cfg, config.Instance) != "192.168.1.5:9000" {
		t.Errorf("a kept address: %+v", j)
	}
	// The path nodes come in at takes no browser and says what it is to everybody else.
	anon := h.client()
	anon.fails(http.StatusUpgradeRequired, "upgrade_required", "GET", link.Path, nil)
	if res := anon.do("GET", link.Path, nil, nil, "Origin: https://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a page of another origin: %d", res.StatusCode)
	}
}

// TestNodeOverTailscale: the machines of the tailnet are for admins only, the command
// names this server's address there, and the node says how it connects. The program is
// a stand-in for this server's own Tailscale.
func TestNodeOverTailscale(t *testing.T) {
	st := tailscaletest.Running()
	st.Status.Self.TailscaleIPs = []string{"127.0.0.1"} // where the machine of a test reaches it
	st.Status.Peer = map[string]*tailscale.Peer{
		"nodekey:b": {HostName: "berlin", DNSName: "berlin.tail1234.ts.net.", OS: "linux", TailscaleIPs: []string{"100.64.0.5"}, Online: true},
		"nodekey:l": {HostName: "laptop", DNSName: "laptop.tail1234.ts.net.", OS: "windows", TailscaleIPs: []string{"100.64.0.6"}, Online: true}}
	own := tailscaletest.New(t, st)
	h := nodeHarness(t)
	h.set("cluster.advertise", "")
	owner := h.setupOwner()
	var list struct {
		Listener struct {
			Via       string
			Tailscale struct {
				State, Address, Name, Problem string
				Machines                      []struct {
					Name, Node, Address, System string
					Online                      bool
				}
			}
		}
	}
	owner.ok("GET", "/v1/nodes?fresh=true", nil, &list)
	if ts := list.Listener.Tailscale; list.Listener.Via != "tailscale" || ts.State != "up" || ts.Address != "127.0.0.1" || ts.Name != "kild-host.tail1234.ts.net" || ts.Problem != "" ||
		len(ts.Machines) != 1 || ts.Machines[0].Name != "berlin" || ts.Machines[0].Node != "berlin" || ts.Machines[0].Address != "100.64.0.5" || !ts.Machines[0].Online {
		t.Fatalf("%+v", list)
	}
	calls := len(own.Get(t).Calls)
	h.user(owner, "m@example.com", "user").fails(http.StatusForbidden, "admin_only", "GET", "/v1/nodes?fresh=true", nil)
	if n := len(own.Get(t).Calls); n != calls {
		t.Error("somebody who may not see nodes had Tailscale asked")
	}

	var j nodeJoin
	owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"name": "berlin"}, &j)
	port := j.Listener.Address[strings.LastIndex(j.Listener.Address, ":"):]
	args := " --via tailscale --server '127.0.0.1" + port + "' --server 'kild-host.tail1234.ts.net" + port + "'"
	if j.Via != "tailscale" || !strings.HasSuffix(j.Command, args) || !strings.HasSuffix(j.Rejoin, args) || len(j.Ways) != 3 || j.Ways[2].Command != j.Command {
		t.Fatalf("%+v", j)
	}
	nodetest.Join(t, j.Token, j.Servers[:1], "berlin.example", func(m *nodetest.Machine) { m.Via = "tailscale" })
	if n := owner.waitNode("berlin", func(n nodeView) bool { return n.State != "joining" }); n.Via != "tailscale" {
		t.Errorf("%+v", n)
	}
	var node struct{ Address, Via string }
	if owner.ok("PATCH", "/v1/nodes/berlin", map[string]any{"via": "tailscale"}, &node); node.Via != "tailscale" || node.Address != "" {
		t.Errorf("picked again: %+v", node)
	}
	own.Edit(t, func(s *tailscaletest.State) { s.Status.BackendState = "Stopped" })
	if owner.ok("GET", "/v1/nodes?fresh=true", nil, &list); list.Listener.Tailscale.State != "stopped" || !strings.Contains(list.Listener.Tailscale.Problem, "sudo tailscale up") {
		t.Errorf("%+v", list)
	}
}

// TestNodeCommandSignsIn: the key that brings a machine onto the tailnet is in the command
// for Tailscale and nowhere else, only for who asked for it, and not once Kild has none.
func TestNodeCommandSignsIn(t *testing.T) {
	st := tailscaletest.Running()
	st.Status.Self.TailscaleIPs = []string{"127.0.0.1"}
	own := tailscaletest.New(t, st)
	keys := tailscaletest.NewAPI(t)
	h := nodeHarness(t)
	h.as("n/ts", cfake.New)
	h.set("cluster.advertise", "192.168.1.5")
	owner := h.setupOwner()
	type command struct {
		nodeJoin
		SignIn        bool
		SignInProblem string
	}
	ask := func(signIn bool) (j command) {
		t.Helper()
		owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"via": "tailscale", "signIn": signIn}, &j)
		return j
	}
	if j := ask(true); j.SignIn || !strings.Contains(j.SignInProblem, "auth_keys") || strings.Contains(j.Command, "KILD_TAILSCALE_KEY") || !strings.Contains(j.Command, "KILD_JOIN_TOKEN=") {
		t.Fatalf("without credentials: %+v", j)
	}
	creds, err := json.Marshal(keys.Credentials())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.host.Create(store.WithActor(context.Background(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "n/ts", Name: "Tailnet", Config: creds}); err != nil {
		t.Fatal(err)
	}
	if j := ask(false); j.SignIn || strings.Contains(j.Command, "KILD_TAILSCALE_KEY") || len(keys.Keys()) != 0 {
		t.Fatalf("nobody asked for a key: %+v", j)
	}
	j := ask(true)
	if len(keys.Keys()) != 1 {
		t.Fatalf("%+v", j)
	}
	key := keys.Keys()[0].Key
	if !j.SignIn || !strings.Contains(j.Command, " | KILD_TAILSCALE_KEY="+key+" KILD_JOIN_TOKEN="+j.Token+" sh -s -- --node") {
		t.Errorf("%+v", j)
	}
	for _, w := range j.Ways { // only the command that uses it has it
		if has := strings.Contains(w.Command, key); has != (w.Via == "tailscale") {
			t.Errorf("%s: %s", w.Via, w.Command)
		}
	}
	if strings.Contains(j.Rejoin, key) {
		t.Error(j.Rejoin)
	}
	for _, path := range []string{"/v1/nodes?fresh=true", "/v1/nodes/join-tokens/" + j.ID, "/v1/audit?limit=200", "/v1/admin/doctor?group=components"} {
		res := owner.do("GET", path, nil, nil)
		raw, err := io.ReadAll(res.Body)
		if err != nil || strings.Contains(string(raw), "FAKESECRET") || strings.Contains(string(raw), tailscaletest.Secret) {
			t.Errorf("GET %s holds a secret (%v)", path, err)
		}
	}
	h.user(owner, "m@example.com", "user").fails(http.StatusForbidden, "admin_only", "POST", "/v1/nodes/join-tokens", map[string]any{"via": "tailscale", "signIn": true})
	if len(keys.Keys()) != 1 {
		t.Error("somebody who may not add nodes had a key made")
	}

	// A tailnet of Headscale's: Tailscale's keys are for another one, and the command says where to sign in.
	own.Edit(t, func(s *tailscaletest.State) { s.Control = "https://headscale.example.com" })
	owner.ok("GET", "/v1/nodes?fresh=true", nil, nil)
	if j := ask(true); j.SignIn || !strings.Contains(j.Command, " --login-server 'https://headscale.example.com'") || strings.Contains(j.Ways[0].Command, "login-server") {
		t.Errorf("%+v", j)
	}
}

// TestListenOnTailnetAsks: a port for the tailnet alone says which nodes it cuts off, before
// anything changes, whichever request makes it so.
func TestListenOnTailnetAsks(t *testing.T) {
	st := tailscaletest.Running()
	st.Status.Self.TailscaleIPs = []string{"100.64.0.2"}
	tailscaletest.New(t, st)
	h := nodeHarness(t)
	owner := h.setupOwner()
	const path = "/v1/config/instance/cluster.listen"
	listen := func() string { return link.SetListen.Get(h.cfg, config.Instance) }
	put := func(v string, confirm bool) (int, string) {
		t.Helper()
		var pr struct{ Code, Title, Detail string }
		res := owner.do("PUT", path, map[string]any{"value": v, "confirm": confirm}, &pr)
		return res.StatusCode, pr.Code + " " + pr.Title + " " + pr.Detail
	}
	if code, said := put("tailscale", false); code != http.StatusOK { // there is no node yet
		t.Fatal(code, said)
	}
	owner.ok("DELETE", path, nil, nil)
	var j nodeJoin
	owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"name": "berlin", "via": "tcp"}, &j)
	nodetest.Join(t, j.Token, []string{j.Listener.Address}, "berlin.example", func(m *nodetest.Machine) { m.Via = "tcp" })
	owner.waitNode("berlin", func(n nodeView) bool { return n.State != "joining" })
	code, said := put("tailscale", false)
	if code != http.StatusPreconditionRequired || !strings.Contains(said, "confirmation_required This cuts nodes off berlin connects over TCP") || !strings.Contains(said, "kild nodes set berlin --via tailscale") || !strings.HasSuffix(said, `Repeat the request with "confirm": true to confirm.`) {
		t.Fatal(code, said)
	}
	if listen() == link.ListenTailscale {
		t.Fatal("it was saved without the confirmation")
	}
	if code, said := put("tailscale", true); code != http.StatusOK || listen() != link.ListenTailscale {
		t.Fatal(code, said, listen())
	}
}

// TestDoctorOnNodeAddress: asked on the server itself, where Kild has no address
// for others, the doctor says nothing about a Kild whose nodes are fine, and names
// what is switched off once they need it.
func TestDoctorOnNodeAddress(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	owner.node("berlin-1")
	h.set("cluster.advertise", "")
	says := func() string {
		t.Helper()
		var r struct {
			Checks []struct{ ID, Status, Detail string }
		}
		owner.ok("GET", "/v1/admin/doctor?group=components", nil, &r)
		for _, c := range r.Checks {
			if c.ID == "node.address" {
				return c.Status + ": " + c.Detail
			}
		}
		return ""
	}
	if got := says(); got != "" {
		t.Errorf("a node is connected, and it says %s", got)
	}
	h.set("cluster.listen", "off")
	if got := says(); got != "warn: TCP is switched off for nodes. Turn it on: kild config set cluster.listen :7443" {
		t.Error(got)
	}
}

// TestSlowNodeDoesNotBlockPages: one of five machines answers nothing, and every
// page still answers in time, with its last numbers marked as old (edge case 26).
func TestSlowNodeDoesNotBlockPages(t *testing.T) {
	h := nodeHarness(t)
	h.fakes()
	owner := h.setupOwner()
	names := []string{"n1", "n2", "n3", "n4", "n5"}
	var ms []*nodetest.Machine
	for _, n := range names {
		ms = append(ms, owner.node(n))
	}
	slow := ms[4]
	type comp struct {
		ID, Node string
		Stale    bool
	}
	count := func(list []comp, node string) (n, stale int) {
		for _, c := range list {
			if c.Node == node {
				n++
				if c.Stale {
					stale++
				}
			}
		}
		return n, stale
	}
	var comps []comp
	owner.ok("GET", "/v1/components", nil, &comps)
	if n, stale := count(comps, slow.ID); n == 0 || stale != 0 {
		t.Fatalf("while it answers: %d components, %d stale", n, stale)
	}
	images := "/v1/cache/images?node="
	var im struct {
		Stale  bool
		Images []struct{ Ref string }
	}
	owner.ok("GET", images+slow.ID, nil, &im)
	if im.Stale || len(im.Images) != 1 {
		t.Fatalf("while it answers: %+v", im)
	}

	slow.Hang.Store(true)
	quick := func(path string, out any) {
		t.Helper()
		start := time.Now()
		owner.ok("GET", path, nil, out)
		if took := time.Since(start); took > 3*time.Second { // cluster.call.timeout is half a second here
			t.Errorf("GET %s took %s", path, took)
		}
	}
	var list struct{ Nodes []nodeView }
	quick("/v1/nodes", &list)
	if len(list.Nodes) != 6 || !list.Nodes[0].Server {
		t.Fatalf("nodes: %+v", list.Nodes)
	}
	var capacity struct {
		Nodes []struct{ ID, Name string }
	}
	quick("/v1/capacity", &capacity)
	for _, m := range ms {
		if !slices.ContainsFunc(capacity.Nodes, func(n struct{ ID, Name string }) bool { return n.ID == m.ID }) {
			t.Errorf("%s is missing on the capacity page: %+v", m.Name, capacity.Nodes)
		}
	}
	comps = nil
	quick("/v1/components", &comps)
	for _, m := range ms {
		n, stale := count(comps, m.ID)
		if n == 0 || (stale == n) != (m == slow) {
			t.Errorf("%s: %d components, %d stale", m.Name, n, stale)
		}
	}
	quick(images+slow.ID, &im)
	if !im.Stale || len(im.Images) != 1 {
		t.Errorf("the images of a silent node: %+v", im)
	}
	quick("/v1/admin/doctor", nil)
}

// TestNodeWithoutGVisorIsReady: gVisor does not exist for riscv64, and such a
// node takes everything but sandboxes. It starts with what the server forbids its
// workloads to reach, and what is changed there later stays. Elsewhere a node
// without gVisor is not ready.
func TestNodeWithoutGVisorIsReady(t *testing.T) {
	rules := `{"egress":false,"egressDeny":["203.0.113.0/24"]}`
	ag := &fakeAgent{added: []*agentv1.ComponentInstance{{Name: "bridge", Component: "net/bridge", Kind: "net", State: "serving", Healthy: true, Config: []byte(rules)}}}
	h := nodeHarness(t, func(o *api.Options) { o.Agent = ag })
	h.as("c/container", cfake.New, "netns", "volume.dir")
	h.as("net/bridge", nfake.New)
	h.as("c/gvisor", func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := cfake.New(env)
		if err == nil {
			p.Info.Requirements = []require.Requirement{hostreq.Runsc}
		}
		return p, err
	}, "netns", "volume.dir", "sandbox")
	h.fakes()
	owner := h.setupOwner()
	lacks := func(m *nodetest.Machine) { m.Lacks.Store("runsc (gVisor)") }
	owner.node("arm", lacks)
	if n := owner.waitNode("arm", func(n nodeView) bool { return strings.Contains(n.Detail, "gVisor") }); n.Usable {
		t.Fatalf("an arm64 node without gVisor: %+v", n)
	}
	m := owner.node("board", lacks, func(m *nodetest.Machine) { m.Arch.Store("riscv64") })
	n := owner.waitNode("board", func(n nodeView) bool { return n.Usable })
	if !slices.ContainsFunc(n.Checks, func(c struct{ Name string }) bool { return c.Name == "Sandboxes run on other machines" }) {
		t.Fatalf("it does not say where its sandboxes are: %+v", n.Checks)
	}
	bridge := func() string {
		l, _ := m.ListComponents(t.Context(), nil)
		i := slices.IndexFunc(l.Msg.Components, func(ci *agentv1.ComponentInstance) bool { return ci.Name == "bridge" })
		return string(l.Msg.Components[i].Config)
	}
	if got := bridge(); got != rules {
		t.Fatalf("it took work with the rules %s, the server has %s", got, rules)
	}
	opened := `{"egress":true}`
	_, _ = m.PutComponent(t.Context(), connect.NewRequest(&agentv1.PutComponentRequest{Name: "bridge", Config: []byte(opened)}))
	owner.ok("POST", "/v1/nodes/board/check", nil, nil)
	if got := bridge(); got != opened {
		t.Fatalf("a check took back what was changed there: %s", got)
	}
}

// TestNodeConfirmations: what pauses or deletes work asks first, and the
// server's own machine cannot be changed like a node.
func TestNodeConfirmations(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	m := owner.node("berlin")
	id := "/v1/nodes/" + m.ID

	if p := owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", id+"/drain", nil); !strings.Contains(p.Detail, "berlin") {
		t.Errorf("drain asks %q", p.Detail)
	}
	for _, path := range []string{id, id + "?confirm=true", id + "?confirm=Berlin"} {
		if p := owner.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", path, nil); !strings.Contains(p.Detail, "confirm=berlin") {
			t.Errorf("remove asks %q", p.Detail)
		}
	}
	var n nodeView
	owner.ok("POST", id+"/drain?confirm=true", nil, &n)
	owner.waitNode("berlin", func(n nodeView) bool { return n.State == "drained" })
	n = nodeView{} // decoding keeps a field that is not sent
	owner.ok("POST", id+"/drain?cancel=true", nil, &n)
	if n.Drain != nil || n.Cordoned {
		t.Errorf("after cancelling: %+v", n)
	}
	owner.ok("PATCH", id, map[string]any{"name": "paris"}, &n)
	if n.ID != m.ID || n.Name != "paris" {
		t.Errorf("renamed: %+v", n)
	}

	for _, r := range [][2]string{{"POST", "/cordon"}, {"POST", "/uncordon"}, {"POST", "/check"}, {"POST", "/update"}, {"POST", "/drain?confirm=true"}, {"DELETE", "?confirm=server"}} {
		owner.fails(http.StatusConflict, "server_machine", r[0], "/v1/nodes/server"+r[1], nil)
	}
	owner.fails(http.StatusConflict, "server_machine", "PATCH", "/v1/nodes/server", map[string]any{"name": "x"})

	var gone struct{ Left string }
	owner.fails(http.StatusUnprocessableEntity, "", "DELETE", id+"?confirm=paris&work=maybe", nil)
	owner.ok("DELETE", id+"?confirm=paris&work=delete", nil, &gone)
	if gone.Left != "" {
		t.Errorf("a reachable machine leaves nothing behind: %q", gone.Left)
	}
	owner.fails(http.StatusNotFound, "node_not_found", "GET", id, nil)
	// A connected one can also go without waiting for it: it may not be ours any more.
	rome := owner.node("rome")
	owner.ok("DELETE", "/v1/nodes/rome?confirm=rome&work=leave", nil, &gone)
	if !strings.Contains(gone.Left, "sudo kild agent leave") {
		t.Errorf("left without a word about it: %q", gone.Left)
	}
	owner.fails(http.StatusNotFound, "node_not_found", "GET", "/v1/nodes/"+rome.ID, nil)
	var audit struct {
		Items []struct{ Action, EntityID string }
	}
	owner.ok("GET", "/v1/audit", nil, &audit)
	if !slices.ContainsFunc(audit.Items, func(e struct{ Action, EntityID string }) bool { return strings.Contains(e.Action, "node") }) {
		t.Errorf("the audit log does not say it: %+v", audit.Items)
	}
}

// Without a second machine nothing about nodes shows up anywhere (Q12: a single server stays simple).
func TestNoNodesNoNoise(t *testing.T) {
	h := nodeHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("solo")
	var sb struct{ Defaults map[string]any }
	owner.ok("GET", "/v1/environments/"+p.Environment.ID+"/sandboxes", nil, &sb)
	if sb.Defaults["image"] == nil || sb.Defaults["node"] != nil || sb.Defaults["nodes"] != nil {
		t.Errorf("a picker without machines to pick: %+v", sb.Defaults)
	}
	var comps []struct{ Node string }
	owner.ok("GET", "/v1/components", nil, &comps)
	for _, c := range comps {
		if c.Node != "" {
			t.Errorf("a component on node %q", c.Node)
		}
	}
	var list struct {
		Nodes    []nodeView
		Listener struct{ Open bool }
	}
	owner.ok("GET", "/v1/nodes", nil, &list)
	if list.Listener.Open || len(list.Nodes) != 1 {
		t.Errorf("no machine can use the node address, and it is open: %+v", list)
	}
	var m meshView
	owner.ok("GET", "/v1/nodes/mesh", nil, &m)
	if m.On || m.Problem != "" || len(m.Members)+len(m.Paths)+len(m.Moves) != 0 {
		t.Errorf("a network between one machine: %+v", m)
	}
	owner.fails(http.StatusConflict, "", "POST", "/v1/network/renumber?confirm=true", nil)
}
