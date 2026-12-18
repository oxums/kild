package api_test

import (
	"strings"
	"testing"
)

// A generated domain staged with no host gets one, as Generate domain does;
// one with a host keeps it.
func TestStageFillsGeneratedHost(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("dom")
	env := "/v1/environments/" + p.Environment.ID
	id, _ := owner.stageService(p.Environment.ID, "Web app")
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"domains": []map[string]any{{"kind": "generated"}, {"kind": "generated", "host": "keep.kild.localhost"}}}}}, nil)
	var view struct {
		Resources []struct {
			ID     string
			Config struct{ Domains []struct{ Kind, Host string } }
		}
	}
	owner.ok("GET", env+"/view", nil, &view)
	for _, r := range view.Resources {
		if r.ID != id {
			continue
		}
		d := r.Config.Domains
		if len(d) != 2 || !strings.HasPrefix(d[0].Host, "web-app-") || !strings.HasSuffix(d[0].Host, ".kild.localhost") || d[1].Host != "keep.kild.localhost" {
			t.Fatalf("domains %+v", d)
		}
		return
	}
	t.Fatalf("no %s in the view", id)
}
