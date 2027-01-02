package api_test

import (
	"testing"
)

// TestPortsStagingAndDeploy: staging refuses more ports than max_tcp and a
// PROXY header on UDP; applying refuses a port another environment applied
// first (two drafts staged the same one); a port no deployment serves tests
// as not running.
func TestPortsStagingAndDeploy(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a, b := owner.project("pa"), owner.project("pb")
	envA, envB := "/v1/environments/"+a.Environment.ID, "/v1/environments/"+b.Environment.ID
	svcA, _ := owner.stageService(a.Environment.ID, "game")
	svcB, _ := owner.stageService(b.Environment.ID, "game")
	change := func(id string, domains []map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"domains": domains}}}
	}

	var six []map[string]any
	for i := range 6 {
		six = append(six, map[string]any{"kind": "tcp", "port": 7000 + i})
	}
	owner.fails(422, "too_many_ports", "POST", envA+"/changeset/changes", change(svcA, six))
	owner.fails(422, "proxy_protocol_udp", "POST", envA+"/changeset/changes", change(svcA, []map[string]any{{"kind": "udp", "port": 7000, "proxyProtocol": true}}))

	owner.ok("POST", envA+"/changeset/changes", change(svcA, []map[string]any{{"kind": "udp", "port": 7000, "closed": true}}), nil) // its HTTP addresses carry UDP (D508)

	// Both drafts stage TCP 23456: neither is a head yet, so both stage.
	same := []map[string]any{{"kind": "tcp", "port": 25565, "publicPort": 23456, "proxyProtocol": true}}
	owner.ok("POST", envA+"/changeset/changes", change(svcA, same), nil)
	owner.ok("POST", envB+"/changeset/changes", change(svcB, same), nil)
	owner.ok("POST", envA+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.fails(409, "port_taken", "POST", envB+"/changeset/apply", map[string]any{"deploy": false})

	var ports struct {
		Synced bool             `json:"synced"`
		Items  []map[string]any `json:"items"`
	}
	owner.ok("GET", "/v1/resources/"+svcA+"/ports", nil, &ports)
	if ports.Items == nil || len(ports.Items) != 0 {
		t.Fatalf("no deployment serves the port, want an empty list: %+v", ports)
	}
	var test struct {
		State   string `json:"state"`
		Message string `json:"message"`
	}
	owner.ok("POST", "/v1/resources/"+svcA+"/ports/tcp/23456/test", nil, &test)
	if test.State != "not_running" || test.Message == "" {
		t.Fatalf("test of a port no deployment serves: %+v", test)
	}
}
