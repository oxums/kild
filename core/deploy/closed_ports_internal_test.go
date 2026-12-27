package deploy

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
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
		var say map[int]portSay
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
