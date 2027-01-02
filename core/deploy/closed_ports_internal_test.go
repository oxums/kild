package deploy

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/oxums/kild/core/domain"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

func TestClosedPorts(t *testing.T) {
	type dep struct {
		state  domain.DeploymentState
		config string
	}
	open, shut, gone := `[{"kind":"tcp","port":5432,"publicPort":23000}]`, `[{"kind":"tcp","port":5432,"publicPort":23000,"closed":true}]`, `[]`
	for _, c := range []struct {
		name string
		deps []dep
		want bool // still sent to the router
	}{
		{"open", []dep{{domain.DeployActive, open}}, true},
		{"closed", []dep{{domain.DeployActive, shut}}, false},
		{"closed and asleep", []dep{{domain.DeploySleeping, shut}}, false},
		{"the one that opened it drains", []dep{{domain.DeployDraining, open}, {domain.DeployActive, shut}}, false},
		{"the same, read the other way round", []dep{{domain.DeployActive, shut}, {domain.DeployDraining, open}}, false},
		{"opened again while the old one drains", []dep{{domain.DeployDraining, shut}, {domain.DeployActive, open}}, true},
		{"removed while closed: the old one's drain does not open it", []dep{{domain.DeployDraining, shut}, {domain.DeployActive, gone}}, false},
		{"a release with both", []dep{{domain.DeployActive, open}, {domain.DeployActive, shut}}, false},
	} {
		var say map[portID]portSay
		for _, d := range c.deps {
			snap := &Snapshot{Resource: &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":` + d.config + `}}`)}}
			say = sayPorts(say, &domain.Deployment{State: d.state}, snap)
		}
		tables := map[string]*ingressv1.RouteSnapshot{"n_caddy": {L4Routes: []*ingressv1.L4Route{
			{Id: "r:tcp:23000", Protocol: "tcp", Port: 23000, ResourceId: "r", Endpoints: []*ingressv1.Endpoint{{Address: "10.0.0.2:5432"}}},
			{Id: "r:udp:23000", Protocol: "udp", Port: 23000, ResourceId: "r"},
			{Id: "other:tcp:23001", Protocol: "tcp", Port: 23001, ResourceId: "other"},
		}}}
		infos, statuses := closeRoutes(tables, map[string]RouteMeta{"r": {EnvironmentID: "env", closed: say}})
		if got := len(tables["n_caddy"].L4Routes); (got == 3) != c.want || got < 2 {
			t.Errorf("%s: %d routes left", c.name, got)
		}
		if c.want {
			continue
		}
		if len(statuses) != 1 {
			t.Fatalf("%s: statuses %v", c.name, statuses)
		}
		p := portOf(infos["r:tcp:23000"], statuses[0], time.Now(), phaseStarting, time.Time{}) // closed, whatever the app says
		if p.State != PortClosed || p.Endpoints != 1 || len(p.Upstreams()) != 1 {
			t.Errorf("%s: port %+v", c.name, p)
		}
	}
}

// TestClosingAPortKeepsTheOtherOfItsNumber: a TCP and a UDP port may have the
// same number, and closing one is not closing the other.
func TestClosingAPortKeepsTheOtherOfItsNumber(t *testing.T) {
	for shut, open := range map[string]string{"udp": "tcp", "tcp": "udp"} {
		snap := &Snapshot{Resource: &domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"config":{"domains":[
			{"kind":"` + shut + `","port":53,"publicPort":23000,"closed":true},{"kind":"` + open + `","port":53,"publicPort":23000}]}}`)}}
		say := sayPorts(nil, &domain.Deployment{State: domain.DeployActive}, snap)
		tables := map[string]*ingressv1.RouteSnapshot{"n_caddy": {L4Routes: []*ingressv1.L4Route{
			{Id: "r:tcp:23000", Protocol: "tcp", Port: 23000, ResourceId: "r"},
			{Id: "r:udp:23000", Protocol: "udp", Port: 23000, ResourceId: "r"},
		}}}
		infos, statuses := closeRoutes(tables, map[string]RouteMeta{"r": {EnvironmentID: "env", closed: say}})
		if left := tables["n_caddy"].L4Routes; len(left) != 1 || left[0].Protocol != open {
			t.Errorf("closed %s: %v left", shut, left)
		}
		if len(statuses) != 1 {
			t.Fatalf("closed %s: statuses %v", shut, statuses)
		}
		if p := portOf(infos["r:"+shut+":23000"], statuses[0], time.Now(), phaseStarting, time.Time{}); p.State != PortClosed || p.Kind != shut {
			t.Errorf("closed %s: port %+v", shut, p)
		}
	}
}
