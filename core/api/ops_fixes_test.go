package api

import "testing"

// A problem whose text is a known failure carries its fix (D146); other problems none.
func TestProblemHint(t *testing.T) {
	p := problem(502, "deploy_failed", "Deploy failed", "pull nginx: write /var/lib/containerd/x: no space left on device")
	if p.Hint == nil || p.Hint.Code != "disk_full" || len(p.Hint.Steps) == 0 {
		t.Fatalf("hint = %+v, want disk_full with steps", p.Hint)
	}
	if p := problem(404, "not_found", "Not found", "No such project."); p.Hint != nil {
		t.Fatalf("a plain problem got hint %+v", p.Hint)
	}
}
