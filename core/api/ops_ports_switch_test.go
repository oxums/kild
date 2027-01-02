package api_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Switch (D438): a service goes to the server its public port opens on, and the port follows it.

// withAgent runs the fakes a service needs as the components of the server's own agent. Only what an agent runs can go
// to another machine.
func withAgent(o *api.Options) { o.Agent = fakesAgent{o.Host} }

type fakesAgent struct{ host *component.Host }

func (a fakesAgent) Conn(name string) component.Conn {
	fake := map[string]string{"container": "c/fake", "bridge": "net/fake", "dir": "v/fake"}[name]
	return component.Conn{HTTPClient: fakesClient{a.host, fake}, BaseURL: "http://component"}
}

type fakesClient struct {
	host *component.Host
	fake string
}

// Do looks the fake up each time: the server connects to its agent before the test has started the fakes.
func (c fakesClient) Do(r *http.Request) (*http.Response, error) {
	for _, in := range c.host.List() {
		if in.Component == c.fake {
			conn, err := c.host.Conn(in.ID)
			if err != nil {
				return nil, err
			}
			return conn.HTTPClient.Do(r)
		}
	}
	return nil, fmt.Errorf("%s has not started", c.fake)
}

type portSwitch struct{ ID, State, Message, To, ToName, DeploymentID, MoveID, VolumeID string }

func switchURL(id, query string) string {
	return "/v1/resources/" + id + "/ports/tcp/25565/switch" + query
}

func (c *client) switched(id string) (sw portSwitch) {
	c.h.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if c.ok("GET", "/v1/resources/"+id+"/ports/switch", nil, &sw); sw.State != "moving" {
			return sw
		}
	}
	c.h.t.Fatalf("the switch never ended: %+v", sw)
	return sw
}

// settings are a service's config as it applies now, and its switch while there is one.
func (c *client) settings(env, id string) (cfg map[string]any, sw *portSwitch) {
	c.h.t.Helper()
	var view struct {
		Resources []struct {
			ID         string
			Config     map[string]any
			PortSwitch *portSwitch
		}
	}
	c.ok("GET", "/v1/environments/"+env+"/view", nil, &view)
	for _, r := range view.Resources {
		if r.ID == id {
			return r.Config, r.PortSwitch
		}
	}
	c.h.t.Fatalf("no resource %s", id)
	return nil, nil
}

// takes lets a machine take services. A check that a slow computer did not get done in time is run again.
func (c *client) takes(name string) {
	c.h.t.Helper()
	c.ok("POST", "/v1/nodes/"+name+"/uncordon", nil, nil)
	c.waitNode(name, func(n nodeView) bool {
		if n.State == "not_ready" {
			c.ok("POST", "/v1/nodes/"+name+"/check", nil, nil)
		}
		return n.Usable
	})
}

func configChange(id string, cfg map[string]any) map[string]any {
	return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": cfg}}
}

// There and back: it asks first, the port opens where the service runs by then, and its settings say where that is.
func TestSwitch(t *testing.T) {
	h, owner, n := viaHarness(t, withAgent)
	berlin := owner.joins(n, "berlin", berlinAddress)
	p := owner.project("switch")
	env := p.Environment.ID
	id := owner.game(env, 25565, "")
	to := map[string]any{"to": "berlin"}

	owner.fails(http.StatusNotFound, "no_switch", "GET", "/v1/resources/"+id+"/ports/switch", nil)
	owner.fails(http.StatusUnprocessableEntity, "unknown_server", "POST", switchURL(id, ""), map[string]any{"to": "oslo"})
	owner.fails(http.StatusNotFound, "no_port", "POST", "/v1/resources/"+id+"/ports/udp/25565/switch", to)
	type server struct{ Name, CannotRun string }
	var list struct {
		Running bool
		Items   []server
	}
	look := func() (why string) {
		t.Helper()
		list.Items = nil
		owner.ok("GET", "/v1/resources/"+id+"/ports/servers?port=25565", nil, &list)
		for _, s := range list.Items {
			if s.Name == "berlin" {
				why = s.CannotRun
			} else if s.CannotRun != "" {
				t.Errorf("it runs on %s, which cannot run it: %q", s.Name, s.CannotRun)
			}
		}
		return why
	}
	if why := look(); why == "" || !list.Running { // it takes nothing new: it is cordoned
		t.Errorf("a cordoned server: %+v", list)
	}
	says(t, "a cordoned server", owner.fails(http.StatusConflict, "cannot_run_there", "POST", switchURL(id, "?confirm=true"), to).Detail, "game cannot run on berlin", "via at the port")
	owner.takes("berlin")
	if why := look(); why != "" {
		t.Errorf("berlin takes services again: %q", why)
	}

	n.set(func(n *internet) { n.taken["berlin tcp 25565"] = "nginx" })
	owner.portServers(id, 25565, "") // tried again
	says(t, "a taken port", owner.fails(http.StatusConflict, "port_taken", "POST", switchURL(id, "?confirm=true"), to).Detail, "Another program on berlin has TCP port 25565", "pick another server")
	n.set(func(n *internet) { delete(n.taken, "berlin tcp 25565"); n.shut[berlinAddress+":25565"] = true })
	owner.portServers(id, 25565, "")
	says(t, "a firewall there", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), to).Detail, "they do not get there yet", "firewall of berlin")
	n.set(func(n *internet) { delete(n.shut, berlinAddress+":25565") })
	owner.portServers(id, 25565, "")
	asks := owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), to).Detail
	if says(t, "the question", asks, "game starts on berlin", "cut off once", berlinAddress+":25565", "?confirm=true"); strings.Contains(asks, "get there") {
		t.Errorf("people get there, and it says otherwise: %q", asks)
	}
	viewer, _ := h.member(owner, p, "viewer@example.com", domain.ProjectViewer)
	viewer.fails(http.StatusForbidden, "", "POST", switchURL(id, "?confirm=true"), to)
	for _, scopes := range [][]string{{"read", "stage", "deploy"}, {"read", "edit"}} {
		var tok struct{ Secret string }
		owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "pat", "name": "t", "scopes": scopes, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
		h.bearer(tok.Secret).fails(http.StatusForbidden, "", "POST", switchURL(id, "?confirm=true"), to)
	}

	var sw portSwitch
	owner.ok("POST", switchURL(id, "?confirm=true"), to, &sw)
	if sw.State != "moving" || sw.DeploymentID == "" || sw.ToName != "berlin" {
		t.Fatalf("it starts: %+v", sw)
	}
	if sw = owner.switched(id); sw.State != "done" {
		t.Fatalf("%+v", sw)
	}
	says(t, "the end", sw.Message, "game runs on berlin now", "TCP port 25565 opens there")
	waitCarries(t, berlin, 25565, true)
	cfg, live := owner.settings(env, id)
	if fmt.Sprint(cfg["placement"]) != fmt.Sprintf("map[nodes:[%s]]", berlin.ID) || cfg["domains"].([]any)[0].(map[string]any)["via"] != berlin.ID || live != nil {
		t.Errorf("the settings: %v, still on its way: %+v", cfg, live)
	}

	// Back, while it sleeps: it slept on berlin, so it has to start here. Once it runs here, only the port is left to do.
	owner.ok("POST", "/v1/resources/"+id+"/sleep", nil, nil)
	owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "sleeping" })
	if at := owner.portServers(id, 25565, ""); !at["berlin"].RunsHere || at["server"].RunsHere {
		t.Errorf("it sleeps on berlin: %+v", at)
	}
	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), map[string]any{"to": "server"})
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "server"}, nil)
	if sw = owner.switched(id); sw.State != "done" {
		t.Fatalf("%+v", sw)
	}
	waitCarries(t, berlin, 25565, false)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, "berlin")), nil)
	waitCarries(t, berlin, 25565, true)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", configChange(id, map[string]any{"healthcheckPath": "/up"}), nil) // it waits in their draft
	sw = portSwitch{}
	says(t, "the question for the port alone", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), map[string]any{"to": "server"}).Detail,
		"game runs on server already, so only its port goes there", "?confirm=true")
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "server"}, &sw)
	if sw.State != "done" || sw.DeploymentID != "" {
		t.Errorf("it runs there already: %+v", sw)
	}
	waitCarries(t, berlin, 25565, false)
	if cfg, _ := owner.settings(env, id); cfg["domains"].([]any)[0].(map[string]any)["via"] != nil {
		t.Errorf("the port still opens elsewhere: %v", cfg)
	}
	owner.ok("POST", switchURL(id, ""), map[string]any{"to": "server"}, nil)                                      // nothing changes, so nothing is asked
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(id, viaPort(25565, "berlin")), nil) // on second thought
	waitCarries(t, berlin, 25565, true)

	// It goes there after all, and berlin is removed: it waits for a machine and runs nowhere, so Switch starts it.
	owner.ok("POST", switchURL(id, "?confirm=true"), to, nil)
	if sw = owner.switched(id); sw.State != "done" {
		t.Fatalf("%+v", sw)
	}
	owner.joins(n, "rome", romeAddress)
	owner.ok("DELETE", "/v1/nodes/berlin?confirm=berlin&work=leave", nil, nil)
	eventually(t, "the service to wait for a machine", func() bool {
		var at struct{ Replicas []struct{ State string } }
		owner.ok("GET", "/v1/deployments/"+sw.DeploymentID+"/placement", nil, &at)
		return len(at.Replicas) == 1 && at.Replicas[0].State == "waiting"
	})
	if at := owner.portServers(id, 25565, ""); at["server"].RunsHere {
		t.Errorf("it runs nowhere: %+v", at)
	}
	says(t, "the question for one that waits", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), map[string]any{"to": "server"}).Detail, "game starts on server")
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "server"}, nil)
	if sw = owner.switched(id); sw.State != "done" {
		t.Fatalf("%+v", sw)
	}
	owner.waitPort(id, "open here", func(p routePort) bool { return p.State == "listening" && p.ViaName == "" })
}

// TestSwitchKeepsTheOldWay (D438, edge 12): a switch whose deployment fails or is cancelled changes nothing for the
// people who are connected, and puts the settings back. What somebody else set meanwhile stays.
func TestSwitchKeepsTheOldWay(t *testing.T) {
	h, owner, n := viaHarness(t, withAgent)
	berlin := owner.joins(n, "berlin", berlinAddress)
	p := owner.project("old")
	env := p.Environment.ID
	id := owner.game(env, 25565, "")
	owner.takes("berlin")
	apply := func(cfg map[string]any) {
		t.Helper()
		owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", configChange(id, cfg), nil)
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	}
	first := owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	same := func(what string) {
		t.Helper()
		cfg, live := owner.settings(env, id)
		var was struct{ Deployment struct{ State string } }
		owner.ok("GET", "/v1/deployments/"+first, nil, &was)
		if cfg["placement"] != nil || cfg["replicas"] != float64(2) || cfg["domains"].([]any)[0].(map[string]any)["via"] != nil || live != nil || was.Deployment.State != "active" {
			t.Errorf("%s: %v, the version from before is %s, on its way: %+v", what, cfg, was.Deployment.State, live)
		}
		if carries(t, berlin, 25565) {
			t.Errorf("%s: the port opens on berlin", what)
		}
	}

	apply(map[string]any{"replicas": 2, "preDeployCommand": "bun run migrate; exit 3"}) // the next deployment fails
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, nil)
	sw := owner.switched(id)
	if sw.State != "failed" {
		t.Fatalf("%+v", sw)
	}
	says(t, "a failed one", sw.Message, "game stays where it was", "TCP port 25565 opens where it did", "It did not start on berlin")
	same("a failed one")

	// Until somebody approves its release, the version from before serves the port, so it is not there yet.
	apply(map[string]any{"preDeployCommand": "", "release": map[string]any{"strategy": "blue-green"}})
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, &sw)
	eventually(t, "the release to wait for somebody", func() bool {
		var r struct{ State string }
		return owner.do("GET", "/v1/deployments/"+sw.DeploymentID+"/rollout", nil, &r).StatusCode == http.StatusOK && r.State == "waiting"
	})
	time.Sleep(1500 * time.Millisecond) // longer than it takes to look
	if _, live := owner.settings(env, id); live == nil || live.State != "moving" || carries(t, berlin, 25565) {
		t.Errorf("its release waits, and the switch says %+v", live)
	}
	owner.ok("POST", "/v1/deployments/"+sw.DeploymentID+"/rollout/abort", nil, nil)
	if sw = owner.switched(id); sw.State != "failed" {
		t.Fatalf("%+v", sw)
	}
	says(t, "a release called off", sw.Message, "game stays where it was", "Its release was called off")
	same("a release called off")

	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.fake.task_runtime", 60_000, ""); err != nil { // the next one takes its time
		t.Fatal(err)
	}
	apply(map[string]any{"preDeployCommand": "bun run migrate", "release": nil})
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, &sw)
	says(t, "a second one", owner.fails(http.StatusConflict, "switch_running", "POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}).Detail, "on its way to berlin", "cancel its deployment")
	if _, live := owner.settings(env, id); live == nil || live.State != "moving" {
		t.Errorf("nobody sees that it is on its way: %+v", live)
	}
	eventually(t, "the deployment to be cancelled", func() bool { // 409 when it goes a step further at that moment
		return owner.do("POST", "/v1/deployments/"+sw.DeploymentID+"/abort", nil, nil).StatusCode < 300
	})
	if sw = owner.switched(id); sw.State != "failed" {
		t.Fatalf("%+v", sw)
	}
	says(t, "a cancelled one", sw.Message, "game stays where it was", "cancelled")
	same("a cancelled one")

	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, nil)
	apply(map[string]any{"placement": map[string]any{"nodes": []string{"server", "berlin"}}})
	owner.ok("POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	if sw = owner.switched(id); sw.State != "failed" {
		t.Fatalf("%+v", sw)
	}
	says(t, "one that somebody changed", sw.Message, "Where it runs was changed meanwhile")
	if cfg, _ := owner.settings(env, id); fmt.Sprint(cfg["placement"]) != "map[nodes:[server berlin]]" {
		t.Errorf("their settings are gone: %v", cfg["placement"])
	}
}

// TestSwitchOfWhatIsGone: a switch whose server is removed puts back where the service runs, its count of replicas too,
// and one whose environment is deleted leaves nothing that Kild looks after for ever.
func TestSwitchOfWhatIsGone(t *testing.T) {
	h, owner, n := viaHarness(t, withAgent)
	berlin := owner.joins(n, "berlin", berlinAddress)
	for k, v := range map[string]any{"placement.server_region": "eu", "deploy.fake.task_runtime": 60_000} { // a deployment takes its time
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	p := owner.project("gone")
	leaves := func(env string, more map[string]any) string {
		t.Helper()
		id := owner.game(env, 25565, "")
		owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", configChange(id, more), nil)
		owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
		return id
	}
	id := leaves(p.Environment.ID, map[string]any{"preDeployCommand": "bun run migrate", "placement": map[string]any{"regions": map[string]any{"eu": 2}}})
	owner.takes("berlin")
	starts := func(m *nodetest.Machine) { // from now on, for longer than this test
		t.Helper()
		eventually(t, "the command runs there", func() bool {
			c, ok := m.Conn("container")
			if !ok {
				return false
			}
			l, err := containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL).List(t.Context(), connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelTask: "predeploy"}}))
			return err == nil && len(l.Msg.Workloads) == 1 && l.Msg.Workloads[0].State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
		})
	}

	owner.ok("PATCH", "/v1/environments/"+p.Environment.ID, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"editor"}, "requireApproval": true}}, nil)
	editor, _ := h.member(owner, p, "editor@example.com", domain.ProjectEditor)
	editor.fails(http.StatusConflict, "approval_required", "POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"})
	owner.ok("PATCH", "/v1/environments/"+p.Environment.ID, map[string]any{"protected": false}, nil)

	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, nil)
	if cfg, _ := owner.settings(p.Environment.ID, id); cfg["replicas"] != float64(2) {
		t.Errorf("its region counted two, and on berlin it has %v", cfg["replicas"])
	}
	starts(berlin)
	// Only berlin can take it, and its command may be a migration: the removal neither stops it nor waits for it, and changes nothing.
	pb := owner.fails(http.StatusConflict, "node_deploying", "DELETE", "/v1/nodes/berlin?confirm=berlin", nil)
	says(t, "a removal during the command", pb.Title+" "+pb.Detail, "game is being deployed to berlin", "limited to berlin", "deployments abort dep_", "--leave-work")
	var still nodeView
	if owner.ok("GET", "/v1/nodes/berlin", nil, &still); still.Cordoned {
		t.Error("the refused removal closed berlin for new work")
	}
	starts(berlin)
	owner.ok("DELETE", "/v1/nodes/berlin?confirm=berlin&work=leave", nil, nil)
	sw := owner.switched(id)
	if sw.State != "failed" {
		t.Fatalf("%+v", sw)
	}
	says(t, "a removed server", sw.Message, "game stays where it was", "berlin was removed from this Kild")
	if cfg, _ := owner.settings(p.Environment.ID, id); fmt.Sprint(cfg["placement"]) != "map[regions:map[eu:2]]" || cfg["replicas"] != nil {
		t.Errorf("where it runs: %v, %v replicas", cfg["placement"], cfg["replicas"])
	}

	rome := owner.joins(n, "rome", romeAddress)
	owner.takes("rome")
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "rome"}, nil)
	starts(rome)
	owner.ok("DELETE", "/v1/environments/"+p.Environment.ID+"?confirm=production", nil, nil)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := h.st.GetRecord(t.Context(), "port.switch", id); errors.Is(err, store.ErrNotFound) {
			return
		} else if time.Now().After(end) {
			t.Fatalf("the switch of a deleted environment is still there: %v", err)
		}
	}
}

// A Kild that was restarted looks after the switches of its earlier run. This one's environment is gone meanwhile.
func TestSwitchAfterRestart(t *testing.T) {
	h := newHarness(t, func(o *api.Options) {
		if err := o.Store.PutRecord(t.Context(), &store.Record{Kind: "port.switch", ID: "res_game", Scope: "port.switch.live", ScopeID: "env_gone",
			Data: []byte(`{"id":"psw_1","environmentId":"env_gone","resourceId":"res_game","kind":"tcp","port":25565,"to":"server","state":"moving"}`)}); err != nil {
			t.Fatal(err)
		}
	})
	eventually(t, "the switch of the earlier run", func() bool {
		_, err := h.st.GetRecord(t.Context(), "port.switch", "res_game")
		return errors.Is(err, store.ErrNotFound)
	})
}

// TestSwitchTakesTheData: a service whose volume has data moves with it, and the port follows once it runs there. The
// volume is older than the second server, so no lease says yet where it is.
func TestSwitchTakesTheData(t *testing.T) {
	_, owner, n := viaHarness(t, withAgent)
	env := owner.project("data").Environment.ID
	id, _ := owner.stageService(env, "game")
	var cs changeset
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "world", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}}}, &cs)
	vol := ""
	for _, ch := range cs.Changes {
		if ch.ResourceID != id {
			vol = ch.ResourceID
		}
	}
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{
		"volumes": []map[string]any{{"volume": vol, "mountPath": "/data"}}, "config": map[string]any{"domains": []any{viaPort(25565, "")}}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(env, id, func(s statusOut) bool { return s.State == "active" })
	berlin := owner.joins(n, "berlin", berlinAddress)
	owner.takes("berlin")

	says(t, "the question", owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", switchURL(id, ""), map[string]any{"to": "berlin"}).Detail,
		"game moves to berlin with its data", "is stopped for about")
	var sw portSwitch
	owner.ok("POST", switchURL(id, "?confirm=true"), map[string]any{"to": "berlin"}, &sw)
	if sw.MoveID == "" || sw.VolumeID != vol {
		t.Fatalf("it starts: %+v", sw)
	}
	if sw = owner.switched(id); sw.State != "done" {
		t.Fatalf("%+v", sw)
	}
	waitCarries(t, berlin, 25565, true)
	if cfg, _ := owner.settings(env, id); cfg["placement"] != nil {
		t.Errorf("where its volume is decides, its settings need not say it: %v", cfg["placement"])
	}
}
