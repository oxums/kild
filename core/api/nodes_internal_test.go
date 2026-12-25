package api

import (
	"context"
	"maps"
	"strconv"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// TestNodeStartsWithServersRules: what the server blocks is blocked on a new
// node too; what it opens is not opened there.
func TestNodeStartsWithServersRules(t *testing.T) {
	node := `{"egress":true,"egressAllow":[],"egressDeny":["198.51.100.0/24"],"namePrefix":"k2-"}`
	for server, want := range map[string]string{
		`{"egress":true,"egressDeny":[],"egressAllow":["10.0.0.5/32"],"namePrefix":"kild-"}`: "",
		`{"egress":true,"egressDeny":["198.51.100.0/24"]}`:                                   "",
		`{"egress":false,"egressDeny":["203.0.113.0/24"],"egressAllow":["10.0.0.5/32"]}`:     `{"egress":false,"egressAllow":[],"egressDeny":["198.51.100.0/24","203.0.113.0/24"],"namePrefix":"k2-"}`,
		"": "", // an agent that does not report it
	} {
		got, err := stricter([]byte(node), []byte(server))
		if err != nil || string(got) != want {
			t.Errorf("server %s: %s %v, want %s", server, got, err, want)
		}
	}
	if _, err := stricter([]byte(node), []byte(`{"egressDeny":7}`)); err == nil {
		t.Error("rules that cannot be read have to stop the setup")
	}
}

// TestNodeFollowsTheServersRules: a later change on the server is made on the
// node too, and what somebody set on the node alone stays.
func TestNodeFollowsTheServersRules(t *testing.T) {
	off, on := false, true
	node := `{"egress":true,"egressDeny":["198.51.100.0/24","192.0.2.0/24"],"namePrefix":"k2-"}`
	for name, c := range map[string]struct {
		was, now internetRules
		want     string
	}{
		"nothing new":          {internetRules{Deny: []string{"192.0.2.0/24"}}, internetRules{Egress: &on, Deny: []string{"192.0.2.0/24"}}, ""},
		"switched off":         {internetRules{}, internetRules{Egress: &off}, `{"egress":false,"egressDeny":["198.51.100.0/24","192.0.2.0/24"],"namePrefix":"k2-"}`},
		"one more blocked":     {internetRules{}, internetRules{Deny: []string{"203.0.113.0/24"}}, `{"egress":true,"egressDeny":["198.51.100.0/24","192.0.2.0/24","203.0.113.0/24"],"namePrefix":"k2-"}`},
		"one not blocked more": {internetRules{Deny: []string{"192.0.2.0/24"}}, internetRules{}, `{"egress":true,"egressDeny":["198.51.100.0/24"],"namePrefix":"k2-"}`},
		"it has that already":  {internetRules{}, internetRules{Deny: []string{"192.0.2.0/24"}}, ""},
		"on again, as it is":   {internetRules{Egress: &off}, internetRules{Egress: &on}, ""},
	} {
		if got, err := follow([]byte(node), c.was, c.now); err != nil || string(got) != c.want {
			t.Errorf("%s: %s %v, want %s", name, got, err, c.want)
		}
	}
}

// TestNodeWritesOnlyItsOwnLogs: a node says whose logs and numbers it sends, and
// a stolen one would name somebody else's service. Only a sandbox this server
// put on that very node counts, with the environment the server knows.
func TestNodeWritesOnlyItsOwnLogs(t *testing.T) {
	s := &Server{}
	here, there := deploy.AgentID("nd_1", "gvisor"), deploy.AgentID("nd_2", "gvisor")
	claim := map[string]string{sandbox.LabelSandbox: "sb_1", sandbox.LabelEnv: "env_victim", "kild.resource": "svc_victim"}
	if got := s.workloadLabels(here, claim); got != nil {
		t.Fatalf("before the server knows what it placed: %v", got)
	}
	placed := map[string]map[string]string{here: {"sb_1": "env_1"}, there: {"sb_2": "env_2"}}
	s.nodePlaced.Store(&placed)
	if got, want := s.workloadLabels(here, claim), (map[string]string{sandbox.LabelSandbox: "sb_1", sandbox.LabelEnv: "env_1"}); !maps.Equal(got, want) {
		t.Fatalf("its own sandbox: %v, want %v", got, want)
	}
	for _, id := range []string{"sb_2", "sb_9", ""} {
		if got := s.workloadLabels(here, map[string]string{sandbox.LabelSandbox: id, "kild.resource": "svc_victim"}); got != nil {
			t.Errorf("node 1 writes as %q: %v", id, got)
		}
	}
	if got := s.workloadLabels(deploy.AgentID("", "container"), claim); !maps.Equal(got, claim) {
		t.Errorf("the server's own machine: %v", got)
	}
}

// rows is a database that knows where services run.
type rows struct {
	placement.Ops
	all []store.Placement
}

func (r rows) Placements(context.Context) ([]store.Placement, error)     { return r.all, nil }
func (r rows) VolumeLeases(context.Context) ([]store.VolumeLease, error) { return nil, nil }

// TestNodeServiceLogs: a service's replicas and its runs on a node have logs. Every
// run carries the label of replica 0, and is none.
func TestNodeServiceLogs(t *testing.T) {
	row := func(dep string, replica int, node string) store.Placement {
		return store.Placement{Workload: dep + strconv.Itoa(replica), DeploymentID: dep, EnvironmentID: "env_1", ResourceID: "svc_" + dep, Replica: replica, Node: node, Backend: "container"}
	}
	book := placement.NewBook(rows{all: []store.Placement{row("web", 0, "nd_1"), row("web", 1, "nd_2"), row("cron", -1, "nd_1")}})
	if err := book.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := &Server{fleet: &deploy.Fleet{Book: book}, obs: &obs{projects: map[string]string{"env_1": "prj_1"}}}
	for _, c := range []struct{ dep, replica, cron, want string }{
		{"web", "0", "", "svc_web 0 "}, {"web", "1", "", ""}, {"web", "0", "1", ""}, {"cron", "0", "1", "svc_cron  1"}, {"cron", "0", "", ""}, {"other", "0", "", ""},
	} {
		lb := map[string]string{deploy.LabelDeployment: c.dep, deploy.LabelReplica: c.replica, deploy.LabelResource: "svc_victim"}
		if c.cron != "" {
			lb[deploy.LabelCron] = c.cron
		}
		got := ""
		if x := s.workloadLabels(deploy.AgentID("nd_1", "container"), lb); x != nil {
			got = x[deploy.LabelResource] + " " + x[deploy.LabelReplica] + " " + x[deploy.LabelCron]
		}
		if got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
