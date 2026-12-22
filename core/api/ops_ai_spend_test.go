package api_test

import (
	"net/http"
	"testing"
)

// The person in the path and the project in the query reach the handler: they
// once sat in an embedded struct, which huma leaves empty, and every call was a 404.
func TestAISpendUserLimit(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("spend")
	var me struct{ User struct{ ID string } }
	owner.ok("GET", "/v1/session", nil, &me)
	path := "/v1/ai/spend/users/" + me.User.ID + "?projectId=" + p.Project.ID
	var got struct{ Tokens, USDMicros uint64 }
	owner.ok("PUT", path, map[string]any{"tokens": 1000, "usdMicros": 0}, &got)
	if got.Tokens != 1000 {
		t.Fatalf("saved %+v", got)
	}
	owner.ok("DELETE", path, nil, nil)
	owner.fails(http.StatusNotFound, "", "PUT", "/v1/ai/spend/users/usr_none?projectId="+p.Project.ID, map[string]any{"tokens": 1000, "usdMicros": 0})
}
