package api_test

import (
	"testing"
	"time"
)

// TestPauseAndResumeOps (D128): pause and resume through the API, with
// their conflicts, access check and audit entries.
func TestPauseAndResumeOps(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	resID, _ := owner.stageService(p.Environment.ID, "Web app")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "Add web", "deploy": true}, nil)
	var deps []struct{ ID, State, Message string }
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		owner.ok("GET", "/v1/resources/"+resID+"/deployments", nil, &deps)
		if len(deps) == 1 && deps[0].State == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deployments %+v", deps)
		}
	}

	owner.fails(409, "resume_failed", "POST", "/v1/resources/"+resID+"/resume", nil)
	eve := h.user(owner, "eve@example.com", "user")
	eve.fails(404, "not_found", "POST", "/v1/resources/"+resID+"/pause", nil)

	var d struct{ ID, State, Message string }
	owner.ok("POST", "/v1/resources/"+resID+"/pause", nil, &d)
	if d.ID != deps[0].ID || d.State != "paused" || d.Message == "" {
		t.Fatalf("pause: %+v", d)
	}
	owner.fails(409, "pause_failed", "POST", "/v1/resources/"+resID+"/pause", nil)

	owner.ok("POST", "/v1/resources/"+resID+"/resume", nil, &d)
	if d.ID != deps[0].ID || d.State != "active" {
		t.Fatalf("resume: %+v", d)
	}

	var a struct {
		Items []struct{ Action, TargetID string }
	}
	owner.ok("GET", "/v1/audit?action=deployment.", nil, &a)
	seen := map[string]bool{}
	for _, x := range a.Items {
		if x.TargetID == resID {
			seen[x.Action] = true
		}
	}
	if !seen["deployment.paused"] || !seen["deployment.resumed"] {
		t.Fatalf("audit: %+v", a.Items)
	}
}
