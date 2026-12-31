package parity

import (
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/nodes/nodetest"
)

// P4b ports through another server (docs/36, D436 to D438) through the public API. The second machine is a pretend one,
// so no traffic flows here. Who gets to which port is in core/api, on a model of the Internet, and real visitors get
// through real machines in scripts/two-nodes.sh --ports.
func TestPortThroughAnotherServer(t *testing.T) {
	c := item(t, "runtime.port-via")
	cluster, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	opsSet(t, c, "cluster.listen.default", "127.0.0.1:"+strconv.Itoa(cluster))
	opsSet(t, c, "cluster.advertise", "127.0.0.1") // the second machine is this one (D426)

	p := newProject(t, c)
	id := p.service(t, "game", map[string]any{"domains": []any{map[string]any{"kind": "tcp", "port": 25565}}}, nil)
	p.deployOne(t, id)
	type routePort struct {
		Port                                  int
		State, Message, Via, ViaName, Address string
	}
	port := func() routePort {
		t.Helper()
		var list struct{ Items []routePort }
		if c.ok(t, "GET", "/v1/resources/"+id+"/ports", nil, &list); len(list.Items) != 1 {
			t.Fatalf("one public port: %s", toJSON(list))
		}
		return list.Items[0]
	}
	here := port()
	type portServer struct {
		ID, Name, State, Reason, Fix, Command, Address string
		Usable, Current, RunsHere                      bool
	}
	servers := func() []portServer {
		t.Helper()
		var list struct{ Items []portServer }
		c.ok(t, "GET", fmt.Sprintf("/v1/resources/%s/ports/servers?port=%d", id, here.Port), nil, &list)
		return list.Items
	}
	if s := servers(); len(s) != 1 || s[0].ID != "server" || !s[0].Current || !s[0].RunsHere || s[0].State == "not_checked" && s[0].Reason == "" {
		t.Errorf("one machine, where the port is open: %s", toJSON(s))
	}
	on := func(server string) map[string]any {
		return map[string]any{"config": map[string]any{"domains": []any{map[string]any{"kind": "tcp", "port": 25565, "publicPort": here.Port, "via": server}}}}
	}
	change := func(server string) map[string]any {
		return map[string]any{"op": "update", "resourceId": id, "patch": on(server)}
	}
	if e := c.fails(t, http.StatusUnprocessableEntity, "unknown_server", "POST", p.envPath()+"/changeset/changes", change("berlin")); !strings.Contains(e.Detail, "There are: server") {
		t.Errorf("a server there is none of: %q", e.Detail)
	}

	var join struct {
		Token    string
		Listener struct{ Address string }
	}
	c.ok(t, "POST", "/v1/nodes/join-tokens", map[string]any{"name": "berlin"}, &join)
	nodetest.Join(t, join.Token, []string{join.Listener.Address}, "berlin.example", func(m *nodetest.Machine) { m.Arch.Store(runtime.GOARCH) })
	var n nodeState
	eventually(t, func() string { return "berlin never was ready: " + toJSON(n) }, func() bool {
		c.ok(t, "GET", "/v1/nodes/berlin", nil, &n)
		return n.State == "ready"
	})
	c.ok(t, "PATCH", "/v1/nodes/berlin", map[string]any{"portName": "tcp.example.com"}, nil)
	if s := servers(); len(s) != 2 {
		t.Errorf("both servers: %s", toJSON(s))
	}

	// It opens there at once, and nothing restarts.
	p.update(t, id, on("berlin"))
	eventually(t, func() string { return "the port never went to berlin: " + toJSON(port()) }, func() bool { return port().Via == n.ID })
	if got, want := port(), "tcp.example.com:"+strconv.Itoa(here.Port); got.ViaName != "berlin" || got.Address != want || got.Port != here.Port {
		t.Errorf("people connect to %s: %s", want, toJSON(got))
	}
	if d := p.deployments(t, id); len(d) != 1 {
		t.Errorf("it was deployed %d times", len(d))
	}

	// Switch: where it runs only the port is left to do, and kild dev's own components run services on this machine only,
	// which it says before it changes anything. That a service goes along is in core/api (TestSwitch).
	url := fmt.Sprintf("/v1/resources/%s/ports/tcp/%d/switch", id, here.Port)
	if e := c.fails(t, http.StatusConflict, "cannot_run_there", "POST", url+"?confirm=true", map[string]any{"to": "berlin"}); !strings.Contains(e.Detail, "only runs on the server's own machine") || !strings.Contains(e.Detail, "Proxy") {
		t.Errorf("why it cannot go to berlin: %q", e.Detail)
	}
	if got := port(); got.Via != n.ID {
		t.Errorf("a switch that cannot be moved the port: %s", toJSON(got))
	}
	if e := c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "POST", url, map[string]any{"to": "server"}); !strings.Contains(e.Detail, "only its port goes there") {
		t.Errorf("the question for the port alone: %q", e.Detail)
	}
	c.ok(t, "POST", url+"?confirm=true", map[string]any{"to": "server"}, nil)
	eventually(t, func() string { return "the port never came home: " + toJSON(port()) }, func() bool { return port().Via == "" })
	p.update(t, id, on("berlin"))
	eventually(t, func() string { return "the port never went to berlin again: " + toJSON(port()) }, func() bool { return port().Via == n.ID })

	// What would take the port from people asks first.
	named := "TCP " + strconv.Itoa(here.Port) + " of game"
	for what, e := range map[string]problem{
		"carries no ports": c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "PATCH", "/v1/nodes/berlin", map[string]any{"carriesPorts": false}),
		"is removed":       c.fails(t, http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/nodes/berlin", nil),
	} {
		if !strings.Contains(e.Detail, named) {
			t.Errorf("berlin %s, and the question does not name %s: %q", what, named, e.Detail)
		}
	}
	c.ok(t, "DELETE", "/v1/nodes/berlin?confirm=berlin", nil, nil)
	eventually(t, func() string { return "the port does not say that its server is gone: " + toJSON(port()) }, func() bool {
		got := port()
		return got.State == "unreachable" && strings.Contains(got.Message, "kild ports via game")
	})
	p.update(t, id, on("server"))
	eventually(t, func() string { return "the port never came back: " + toJSON(port()) }, func() bool {
		got := port()
		return got.Via == "" && got.State == here.State && got.Address == here.Address
	})
}
