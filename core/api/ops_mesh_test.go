package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

type meshView struct {
	On, Enabled, Listed bool
	Problem             string
	Members             []struct{ ID, Name, Address, Problem string }
	Total, Direct       int
	Paths               []meshPathView
	Moves               []struct{ EnvironmentID string }
	Pool                struct {
		Ranges []string
		Used   int
	}
}

type meshPathView struct{ ID, AName, BName, State, Reason, Command string }

// waitMesh reads the network between nodes until it is as wanted.
func (c *client) waitMesh(what string, ok func(meshView) bool) (m meshView) {
	c.h.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		m = meshView{}
		if c.ok("GET", "/v1/nodes/mesh", nil, &m); ok(m) {
			return m
		}
		if time.Now().After(end) {
			c.h.t.Fatalf("%s: the network between nodes stays %+v", what, m)
		}
	}
}

// TestMeshOverAPI: the second machine brings the network up, the last one to go takes it down, and what an
// admin can ask of it in between answers. The kernel's part is in core/mesh and scripts/two-nodes.sh.
func TestMeshOverAPI(t *testing.T) {
	h := nodeHarness(t)
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "mesh.check.interval", 200, ""); err != nil {
		t.Fatal(err)
	}
	h.fakes()
	owner := h.setupOwner()
	m := owner.node("berlin")
	up := owner.waitMesh("a node joined", func(v meshView) bool { return v.On && v.Direct == 1 })
	if up.Total != 1 || !up.Listed || len(up.Members) != 2 || up.Members[0].ID != "server" || up.Members[0].Address == "" || up.Members[0].Address == up.Members[1].Address {
		t.Fatalf("two machines: %+v", up)
	}
	if p := up.Paths[0]; p.ID != "server~"+m.ID || p.BName != "berlin" {
		t.Errorf("the path: %+v", p)
	}

	var p meshPathView
	owner.ok("POST", "/v1/nodes/mesh/test", map[string]any{"a": "berlin", "b": "server"}, &p)
	if p.State != "direct" {
		t.Errorf("tested: %+v", p)
	}
	owner.fails(http.StatusNotFound, "", "POST", "/v1/nodes/mesh/test", map[string]any{"a": "berlin", "b": "nobody"})
	owner.fails(http.StatusNotFound, "", "GET", "/v1/nodes/mesh?node=nobody", nil)
	if e := owner.fails(http.StatusConflict, "", "PUT", "/v1/nodes/mesh/relay", map[string]any{"a": "server", "b": "berlin", "relay": true}); !strings.Contains(e.Detail, "two nodes") {
		t.Errorf("relaying the relay's own path: %q", e.Detail)
	}
	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/network/renumber", nil)
	var r struct{ Moves []any }
	owner.ok("POST", "/v1/network/renumber?confirm=true", nil, &r)
	if len(r.Moves) != 0 {
		t.Errorf("nothing is in the way, and it moves %v", r.Moves)
	}

	owner.ok("DELETE", "/v1/nodes/berlin?confirm=berlin&work=delete", nil, nil)
	owner.waitMesh("the node is gone", func(v meshView) bool { return !v.On && len(v.Members) == 0 && len(v.Paths) == 0 })
}
