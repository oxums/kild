package api_test

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// A service that is only staged can be set up before its first deploy: what
// its Settings tab reads is answered from the caller's draft.
func TestStagedServiceSettings(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("staged")
	svc, _ := owner.stageService(p.Environment.ID, "web")
	other, _ := h.member(owner, p, "other@example.com", domain.ProjectEditor)
	reads := []string{"/backends", "/access", "/waf", "/release"}
	for _, path := range reads {
		owner.ok("GET", "/v1/resources/"+svc+path, nil, nil)
		// Someone else's draft is theirs alone, and an id of nothing stays one.
		other.fails(404, "not_found", "GET", "/v1/resources/"+svc+path, nil)
		owner.fails(404, "not_found", "GET", "/v1/resources/res_nothing"+path, nil)
	}
	// What needs a deployed one says so.
	if pr := owner.fails(404, "not_found", "PUT", "/v1/resources/"+svc+"/access/password", map[string]any{"password": "a long password"}); !strings.Contains(pr.Detail, "staged but not deployed yet") {
		t.Errorf("detail %q", pr.Detail)
	}
	owner.ok("DELETE", "/v1/environments/"+p.Environment.ID+"/changeset", nil, nil)
	owner.fails(404, "not_found", "GET", "/v1/resources/"+svc+"/backends", nil)
}
