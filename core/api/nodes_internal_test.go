package api

import (
	"maps"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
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
