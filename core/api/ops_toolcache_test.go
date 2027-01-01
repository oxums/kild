package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/toolcache"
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
		if v.SharedManage || len(v.Tools) != len(toolcache.Tools) {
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

// With toolcache.shared_write protected only builds write what is shared, whoever asks
// for a token, and the answer says what to do. Reading it stays as it was.
func TestProtectedSharedCacheGivesNoWriter(t *testing.T) {
	h := newHarness(t)
	h.fakes("c", "b", "net", "n", "g", "v")
	owner := h.setupOwner()
	p := owner.project("shop")
	ask := func(readOnly bool) map[string]any {
		return map[string]any{"projectId": p.Project.ID, "tools": []string{"npm"}, "writeShared": true, "readOnly": readOnly}
	}
	owner.ok("POST", "/v1/cache/token", ask(false), nil)
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: p.Project.ID}, toolcache.SetSharedWrite.Key, "protected", ""); err != nil {
		t.Fatal(err)
	}
	owner.fails(http.StatusConflict, "shared_cache_protected", "POST", "/v1/cache/token", ask(false))
	owner.ok("POST", "/v1/cache/token", ask(true), nil)
}

// How much the projects share says something of the others: who only reads one of them
// sees none of it.
func TestSharedSizesAreForWhoDeploys(t *testing.T) {
	h := newHarness(t)
	h.fakes("c", "b", "net", "n", "g", "v")
	owner := h.setupOwner()
	p := owner.project("shop")
	var tok struct{ Token string }
	owner.ok("POST", "/v1/cache/token", map[string]any{"projectId": p.Project.ID, "writeShared": true}, &tok)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, h.srv.URL+"/v1/cache/gradle/aa", strings.NewReader("12345678"))
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode >= 300 {
		t.Fatalf("the upload: %s", res.Status)
	}
	size := func(c *client) int64 {
		var v struct{ SharedBytes int64 }
		c.ok("GET", "/v1/projects/"+p.Project.ID+"/tool-caches", nil, &v)
		return v.SharedBytes
	}
	viewer, _ := h.member(owner, p, "viewer@example.com", domain.ProjectRole("viewer"))
	deployer, _ := h.member(owner, p, "deployer@example.com", domain.ProjectRole("deployer"))
	if size(deployer) == 0 || size(viewer) != 0 {
		t.Errorf("the deployer sees %d, the viewer %d", size(deployer), size(viewer))
	}
}
