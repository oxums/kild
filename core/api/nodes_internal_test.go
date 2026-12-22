package api

import (
	"maps"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
)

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
