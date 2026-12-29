package parity

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes/nodetest"
)

// P4 mesh (docs/33, D353) through the public API: the private network between
// machines. Real WireGuard and real packets are `just test-root mesh` and
// `just two-nodes --mesh`.

func TestNodesMesh(t *testing.T) {
	c := item(t, "nodes.mesh")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	opsSet(t, c, "cluster.listen.default", "127.0.0.1:"+strconv.Itoa(port))
	opsSet(t, c, "cluster.advertise", "127.0.0.1") // the second machine is this one (D426)
	opsSet(t, c, "images.platforms.warn", false)   // it says it is ARM64, and runs nothing for real
	opsSet(t, c, "mesh.check.interval", 500)
	opsSet(t, c, "mesh.refresh.interval", 1000)

	type path struct {
		AName, BName, State, On, Reason, Command string
		LatencyMs                                float64
	}
	var m struct {
		On      bool
		Problem string
		Members []struct {
			ID, Address, PublicKey string
			Port                   int
		}
		Paths []path
		Moves []struct{ NodeName, From, To string }
		Pool  struct{ Total, Used int }
	}
	if c.ok(t, "GET", "/v1/nodes/mesh", nil, &m); m.On || len(m.Members)+len(m.Paths) != 0 {
		t.Errorf("one machine has a network between machines: %s", toJSON(m))
	}
	c.fails(t, http.StatusConflict, "mesh_off", "POST", "/v1/nodes/mesh/test", map[string]any{"a": "server", "b": "server"})

	var join struct {
		Token    string
		Listener struct{ Address string }
	}
	c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": "berlin"}, &join)
	node := nodetest.Join(t, join.Token, []string{join.Listener.Address}, "berlin.example")
	eventually(t, func() string { return "the two never shared a network: " + toJSON(m) }, func() bool {
		m.Paths, m.Members = nil, nil
		c.ok(t, "GET", "/v1/nodes/mesh", nil, &m)
		return m.On && len(m.Paths) == 1 && m.Paths[0].State == "direct" && m.Paths[0].LatencyMs > 0
	})
	if len(m.Members) != 2 || m.Members[0].ID != "server" || m.Members[1].ID != node.ID || m.Members[0].Address == m.Members[1].Address || m.Members[1].PublicKey == "" || m.Members[1].Port == 0 {
		t.Errorf("the machines: %s", toJSON(m.Members))
	}

	// What needed a network between machines: a private one for a sandbox there, and the way to its port.
	var n nodeState
	eventually(t, func() string { return "the node never was ready: " + toJSON(n) }, func() bool {
		c.ok(t, "GET", "/v1/nodes/berlin", nil, &n)
		return n.State == "ready"
	})
	p := newProject(t, c)
	var sb struct{ ID string }
	c.ok(t, "POST", p.envPath()+"/sandboxes", map[string]any{"name": "there", "node": "berlin", "network": "private"}, &sb)
	waitSandbox(t, c, sb.ID, "running")
	used := m.Pool.Used
	if c.ok(t, "GET", "/v1/nodes/mesh", nil, &m); m.Pool.Used <= used {
		t.Errorf("its environment has no address range on the node: %s", toJSON(m.Pool))
	}
	c.ok(t, "POST", "/v1/sandboxes/"+sb.ID+"/ports", map[string]any{"port": 3000, "public": true}, nil)

	var tested path
	if c.ok(t, "POST", "/v1/nodes/mesh/test", map[string]any{"a": "berlin", "b": "server"}, &tested); tested.State != "direct" || tested.BName != "berlin" {
		t.Errorf("tested: %+v", tested)
	}
	c.fails(t, http.StatusNotFound, "node_not_found", "POST", "/v1/nodes/mesh/test", map[string]any{"a": "nowhere", "b": "server"})
	c.fails(t, http.StatusConflict, "conflict", "PUT", "/v1/nodes/mesh/relay", map[string]any{"a": "berlin", "b": "server", "relay": true}) // the server is the relay

	c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/network/renumber", nil)
	opsSet(t, c, "network.ipv4_pool", "10.210.0.0/16")
	type move struct{ NodeName, From, To string }
	var moved struct{ Moves []move }
	c.ok(t, "POST", "/v1/network/renumber?confirm=true", nil, &moved) // the environment has a range on the server too
	if !slices.ContainsFunc(moved.Moves, func(m move) bool { return m.NodeName == "berlin" && strings.HasPrefix(m.To, "10.210.") }) {
		t.Errorf("renumbered: %s", toJSON(moved))
	}
	waitSandbox(t, c, sb.ID, "running") // it kept running, with the address it has

	// Alone again: gone.
	c.ok(t, "DELETE", "/v1/nodes/berlin?confirm=berlin", nil, nil)
	eventually(t, func() string { return "the last node is gone and the network is not: " + toJSON(m) }, func() bool {
		c.ok(t, "GET", "/v1/nodes/mesh", nil, &m)
		return !m.On
	})
}
