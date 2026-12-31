package api_test

import (
	"net/http"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// What the projects of a workspace share (D471) belongs to the workspace: who may only
// deploy in one project clears that one's part and not everybody's, and nobody else
// hears that there is one.
func TestClearSharedNeedsTheWorkspace(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	path := "/v1/projects/" + p.Project.ID + "/tool-caches"
	for _, role := range []string{"deployer", "editor"} {
		who, _ := h.member(owner, p, role+"@example.com", domain.ProjectRole(role))
		var v struct {
			Tools        []struct{ ID string }
			SharedManage bool
		}
		who.ok("GET", path, nil, &v)
		if v.SharedManage || len(v.Tools) != 28 {
			t.Errorf("%s: manages %v, %d tools", role, v.SharedManage, len(v.Tools))
		}
		who.fails(http.StatusForbidden, "shared_cache", "DELETE", path+"/npm?confirm=npm&shared=true", nil)
	}
	stranger, _ := h.member(owner, p, "stranger@example.com", "")
	stranger.fails(http.StatusNotFound, "", "DELETE", path+"/npm?confirm=npm&shared=true", nil)
	var v struct{ SharedManage bool }
	owner.ok("GET", path, nil, &v)
	if !v.SharedManage {
		t.Error("the owner may not clear what is shared")
	}
	owner.fails(http.StatusUnprocessableEntity, "confirm_mismatch", "DELETE", path+"/npm?confirm=nx&shared=true", nil)
}
