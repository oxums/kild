package parity

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	_ "github.com/lu2000luk/kild/plugins/container/fake" // what the second machine runs
	_ "github.com/lu2000luk/kild/plugins/network/fake"
	_ "github.com/lu2000luk/kild/plugins/volume/fake"
)

// P4 nodes (docs/33, D350) through the public API: a machine joins with the
// command's token over the real connection, a sandbox runs there, the machine
// is emptied, goes away and is removed. Two real machines are `just two-nodes`.

type nodeState struct {
	ID, Name, State, Detail string
	Usable                  bool
	Work                    []struct{ ID, State string }
}

func TestNodesJoin(t *testing.T) {
	c := item(t, "nodes.join")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	opsSet(t, c, "cluster.listen.default", "127.0.0.1:"+strconv.Itoa(port))
	opsSet(t, c, "cluster.advertise", "127.0.0.1") // the second machine is this one (D426)
	opsSet(t, c, "images.platforms.warn", false)   // it says it is ARM64, and runs nothing for real
	opsSet(t, c, "cluster.heartbeat.interval", 1000)
	opsSet(t, c, "cluster.heartbeat.timeout", 3000)

	var join struct {
		ID, Token, Command, NodeID string
		Listener                   struct{ Address string }
	}
	c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": "berlin"}, &join)
	if !strings.Contains(join.Command, "--node") || !strings.Contains(join.Command, join.Token) {
		t.Errorf("the command: %q", join.Command)
	}
	m := nodetest.Join(t, join.Token, []string{join.Listener.Address}, "berlin.example")
	var n nodeState
	until := func(state string) {
		t.Helper()
		eventually(t, func() string { return "the node never was " + state + ": " + toJSON(n) }, func() bool {
			n = nodeState{}
			c.ok(t, "GET", "/v1/nodes/berlin", nil, &n)
			return n.State == state
		})
	}
	until("ready")
	if c.ok(t, "GET", "/v1/nodes/join-tokens/"+join.ID, nil, &join); join.NodeID != m.ID {
		t.Errorf("the command does not say who used it: %+v", join)
	}

	// A sandbox there: commands run on that machine, and nowhere else.
	p := newProject(t, c)
	var sb struct{ ID, State, Node, NodeName string }
	c.ok(t, "POST", p.envPath()+"/sandboxes", map[string]any{"name": "there", "node": "berlin"}, &sb)
	if sb.Node != m.ID || sb.NodeName != "berlin" {
		t.Errorf("the sandbox does not say where it is: %+v", sb)
	}
	waitSandbox(t, c, sb.ID, "running")
	if out, code := runIn(t, c, sb.ID, "echo hello"); out != "hello\n" || code != 0 {
		t.Errorf("exec there: %q exit %d", out, code)
	}
	if c.ok(t, "GET", "/v1/nodes/berlin", nil, &n); len(n.Work) != 1 || n.Work[0].ID != sb.ID {
		t.Errorf("the node does not list it: %s", toJSON(n))
	}

	// Emptied: asked first, then paused with everything kept, and nothing new starts.
	c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/nodes/berlin/drain", nil)
	c.ok(t, "POST", "/v1/nodes/berlin/drain?confirm=true&force=true", nil, nil)
	until("drained")
	waitSandbox(t, c, sb.ID, "paused")
	c.fails(t, http.StatusConflict, "node_not_usable", "POST", p.envPath()+"/sandboxes", map[string]any{"node": "berlin"})
	c.ok(t, "POST", "/v1/nodes/berlin/uncordon", nil, nil)
	until("ready")
	c.ok(t, "POST", "/v1/sandboxes/"+sb.ID+"/resume", map[string]any{}, nil)

	// The cable is pulled: said within the timeout, and what ran there stays listed as last seen.
	m.Cut()
	until("unreachable")
	var kept struct{ State, Message string }
	if c.ok(t, "GET", "/v1/sandboxes/"+sb.ID, nil, &kept); kept.State != "running" || !strings.Contains(kept.Message, "berlin") {
		t.Errorf("its sandbox: %+v", kept)
	}
	m.Connect()
	until("ready")

	c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/nodes/berlin", nil)
	c.ok(t, "DELETE", "/v1/nodes/berlin?confirm=berlin", nil, nil)
	c.fails(t, http.StatusNotFound, "", "GET", "/v1/sandboxes/"+sb.ID, nil)
	c.fails(t, http.StatusNotFound, "node_not_found", "GET", "/v1/nodes/berlin", nil)
}

// A node over Tailscale (D463). tailscaled is tailscaletest's fake CLI, and the server's
// address on that tailnet is loopback, where the second machine is.
func TestNodesTailscale(t *testing.T) {
	c := item(t, "nodes.tailscale")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	st := tailscaletest.Running()
	st.Status.Self.TailscaleIPs = []string{"127.0.0.1"}
	st.Status.Peer = map[string]*tailscale.Peer{"nodekey:rome": {HostName: "rome", DNSName: "rome.tail1234.ts.net.", OS: "linux", TailscaleIPs: []string{"100.64.0.5"}, Online: true}}
	cli, _ := fakeTailscale(t, st)
	opsSet(t, c, "doctor.tailscale.cli", cli)
	opsSet(t, c, "cluster.listen.default", "127.0.0.1:"+strconv.Itoa(port))
	opsSet(t, c, "images.platforms.warn", false) // it says it is ARM64, and runs nothing for real

	var list struct {
		Listener struct {
			Tailscale struct {
				State    string
				Machines []struct{ Node, Address string }
			}
		}
	}
	c.ok(t, "GET", "/v1/nodes?fresh=true", nil, &list)
	ts := list.Listener.Tailscale
	if ts.State != "up" || len(ts.Machines) != 1 || ts.Machines[0].Node != "rome" || ts.Machines[0].Address != "100.64.0.5" {
		t.Fatalf("the tailnet: %+v", ts)
	}
	var join struct {
		Token, Via, Command string
		Servers             []string
	}
	c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": "rome"}, &join)
	if at := "127.0.0.1:" + strconv.Itoa(port); join.Via != "tailscale" || join.Servers[0] != at || !strings.Contains(join.Command, " --via tailscale --server '"+at+"'") {
		t.Errorf("the command: %+v", join)
	}
	nodetest.Join(t, join.Token, join.Servers[:1], "rome.example", func(m *nodetest.Machine) { m.Via = "tailscale" })
	var n struct{ State, Via string }
	eventually(t, func() string { return "the node never was ready: " + toJSON(n) }, func() bool {
		c.ok(t, "GET", "/v1/nodes/rome", nil, &n)
		return n.State == "ready"
	})
	if n.Via != "tailscale" {
		t.Errorf("it connects over %q", n.Via)
	}
	c.ok(t, "DELETE", "/v1/nodes/rome?confirm=rome", nil, nil)
}
