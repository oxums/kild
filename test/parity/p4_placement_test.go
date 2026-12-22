package parity

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes/nodetest"
)

// P4 placement (docs/33, D356) through the public API: replicas on two joined
// machines, one of which goes away. How a volume moves and what may not happen
// to its data is in core/deploy, on a simulated cluster; two real machines are
// `just two-nodes --placement`.

type placedReplicas struct {
	Replicas []struct {
		Replica                                     int
		Node, NodeName, Region, State, Reason, From string
		MovedFrom                                   string
		Looked                                      []struct{ Name, Why string }
	}
}

func (p placedReplicas) on(node string) (n int) {
	for _, r := range p.Replicas {
		if r.NodeName == node && r.State == "placed" {
			n++
		}
	}
	return n
}

func TestPlacement(t *testing.T) {
	c := item(t, "p4.replicas-multi-node")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{
		"cluster.listen.default": "127.0.0.1:" + strconv.Itoa(port), "cluster.heartbeat.interval": 500, "cluster.heartbeat.timeout": 2000,
		"mesh.check.interval": 500, "placement.lost_after": 10000, "placement.recheck": 1000,
		"deploy.instance.c": "agent:container", "deploy.instance.net": "agent:bridge", // as on a real server, whose components run in its agent
	} {
		opsSet(t, c, k, v)
	}

	var alone struct {
		On      bool
		Nodes   []struct{ Name string }
		Regions []struct{ Name string }
	}
	if c.ok(t, "GET", "/v1/placement", nil, &alone); alone.On || len(alone.Nodes) != 0 {
		t.Errorf("one machine has something to choose: %s", toJSON(alone))
	}
	machines := map[string]*nodetest.Machine{}
	for _, name := range []string{"berlin", "paris"} {
		var join struct {
			Token    string
			Listener struct{ Address string }
		}
		c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": name}, &join)
		machines[name] = nodetest.Join(t, join.Token, []string{join.Listener.Address}, name+".example")
		var n nodeState
		eventually(t, func() string { return name + " never was ready: " + toJSON(n) }, func() bool {
			c.ok(t, "GET", "/v1/nodes/"+name, nil, &n)
			return n.State == "ready"
		})
		c.ok(t, "PATCH", "/v1/nodes/"+name, map[string]any{"region": "eu-" + name}, nil)
	}

	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"replicas": 2, "architecture": "arm64", "placement": map[string]any{"nodes": []string{"berlin", "paris"}}}, nil)
	p.deployOne(t, id)
	d := p.deployments(t, id)[0]
	var at placedReplicas
	c.ok(t, "GET", "/v1/deployments/"+d.ID+"/placement", nil, &at)
	if at.on("berlin") != 1 || at.on("paris") != 1 || at.Replicas[0].Region == "" || at.Replicas[0].Reason == "" || len(at.Replicas[0].Looked) == 0 {
		t.Fatalf("two replicas on two nodes: %s", toJSON(at))
	}

	// One is powered off: what ran there starts on the other, and the service never stops being active.
	machines["paris"].Cut()
	eventually(t, func() string { return "the replica of the lost node never started elsewhere: " + toJSON(at) }, func() bool {
		at = placedReplicas{}
		c.ok(t, "GET", "/v1/deployments/"+d.ID+"/placement", nil, &at)
		return at.on("berlin") == 2
	})
	if st := p.waitActive(t, id); st.State != "active" {
		t.Errorf("after the loss: %+v", st)
	}
	machines["paris"].Connect()
	var n nodeState
	eventually(t, func() string { return "paris never came back: " + toJSON(n) }, func() bool {
		c.ok(t, "GET", "/v1/nodes/paris", nil, &n)
		return n.State == "ready" && len(n.Work) == 0 // its old copy was stopped
	})
	c.ok(t, "GET", "/v1/deployments/"+d.ID+"/placement", nil, &at)
	if at.on("berlin") != 2 {
		t.Errorf("a node that came back took a replica: %s", toJSON(at))
	}
	c.ok(t, "DELETE", "/v1/nodes/paris?confirm=paris", nil, nil)
}

// Regions with a single machine, whose own region is the one there is.
func TestPlacementRegions(t *testing.T) {
	c := item(t, "p4.multi-region")
	c.ok(t, "PATCH", "/v1/nodes/server", map[string]any{"region": "eu-west"}, nil)
	t.Cleanup(func() { c.ok(t, "PATCH", "/v1/nodes/server", map[string]any{"region": ""}, nil) })
	p := newProject(t, c)
	unknown := p.create(t, map[string]any{"name": "typo", "kind": "service", "source": map[string]string{"image": "nginx:1"}})
	e := c.fails(t, http.StatusUnprocessableEntity, "", "POST", p.envPath()+"/changeset/changes",
		map[string]any{"op": "update", "resourceId": unknown, "patch": map[string]any{"config": map[string]any{"placement": map[string]any{"regions": map[string]int{"us-west": 1}}}}})
	if !strings.Contains(e.Detail, "us-west") || !strings.Contains(e.Detail, "There are: eu-west") {
		t.Errorf("an unknown region: %q", e.Detail)
	}
	p.stage(t, map[string]any{"op": "delete", "resourceId": unknown})
	id := p.service(t, "web", map[string]any{"placement": map[string]any{"regions": map[string]int{"eu-west": 2}}}, nil)
	p.deployOne(t, id) // and with nothing to choose it is a deployment like any other
	var at placedReplicas
	if c.ok(t, "GET", "/v1/deployments/"+p.deployments(t, id)[0].ID+"/placement", nil, &at); len(at.Replicas) != 0 {
		t.Errorf("one machine has places to show: %s", toJSON(at))
	}
}
