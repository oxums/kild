package api_test

import (
	"testing"
	"time"
)

// wait=false answers at once with state creating, however long the start takes.
func TestCreateSandboxNoWait(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	cfg := map[string]any{"pullSeconds": 5, "startSeconds": 0.01, "stopSeconds": 0.01, "healthSeconds": 0.01, "tickMillis": 20}
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Fake", "isDefault": true, "config": cfg}, nil)
	p := owner.project("sb")
	var sb struct{ State string }
	start := time.Now()
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes?wait=false", map[string]any{}, &sb)
	if d := time.Since(start); d > 2*time.Second || sb.State != "creating" {
		t.Fatalf("wait=false took %s, state %q", d, sb.State)
	}
}
