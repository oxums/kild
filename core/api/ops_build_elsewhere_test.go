package api_test

import (
	"context"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/nodes/nodetest"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Who may send a build where. A build takes the source code and the secrets of a service
// to a machine, and its processor from what runs there.
func TestWhoMaySendABuildWhere(t *testing.T) {
	h := buildHarness(t)
	owner := h.setupOwner()
	node := func(name string) (*nodetest.Machine, *atomic.Int32) {
		n := new(atomic.Int32)
		return owner.builderNode(name, runtime.GOARCH, "builds", func(ctx context.Context, m *nodetest.Machine, r *builderv1.BuildRequest) (string, error) {
			if n.Add(1); r.Cache.GetClear() != (name == "quiet") {
				t.Errorf("%s clears its cache: %v", name, r.Cache.GetClear())
			}
			return m.HandIn(ctx, r, runtime.GOARCH, "a layer")
		}), n
	}
	quiet, onQuiet := node("quiet")
	forge, onForge := node("forge")
	owner.ok("PUT", "/v1/nodes/quiet/role?confirm=true", map[string]any{"role": "services"}, nil)
	owner.ok("PUT", "/v1/nodes/server/role", map[string]any{"role": "services"}, nil)

	ws, web := owner.project("club").Project.WorkspaceID, owner.built("shop")
	live := func(id, on string) {
		t.Helper()
		if v := web.see(id, "it is built", func(v builtView) bool { return v.State == "active" || v.State == "failed" }); v.State != "active" || v.BuiltOn == nil || v.BuiltOn.Name != on {
			t.Fatalf("%s %s, built on %+v, want %s", v.State, v.Message, v.BuiltOn, on)
		}
	}
	live(web.deploy(), "forge")

	list, send := "/v1/services/"+web.id+"/build-machines", "/v1/resources/"+web.id+"/redeploy?buildOn="
	member := func(email, role string) *client {
		c := h.user(owner, email, "user")
		if role != "" {
			owner.ok("PUT", "/v1/workspaces/"+ws+"/members/"+memberID(t, owner, email), map[string]any{"role": role}, nil)
		}
		return c
	}
	token := func(body map[string]any) *client {
		var tok struct{ Secret string }
		body["name"], body["expiresAt"] = "ci", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		owner.ok("POST", "/v1/me/tokens", body, &tok)
		return h.bearer(tok.Secret)
	}
	for who, c := range map[string]*client{
		"a stranger": member("eve@example.com", ""), "a viewer": member("vic@example.com", "viewer"),
		"an admin's token that reads": token(map[string]any{"type": "pat", "scopes": []string{"read"}}),
	} {
		t.Log(who)
		c.mayNot("GET", list, nil)
		c.mayNot("POST", send+"forge", nil)
		c.mayNot("POST", send+"quiet&confirm=true", nil)
	}
	var built int32 = 1
	for who, c := range map[string]*client{
		"a deployer": member("dan@example.com", "deployer"), "an admin of the workspace": member("ann@example.com", "admin"),
		"an admin's token that deploys":  token(map[string]any{"type": "pat", "scopes": []string{"read", "deploy"}}),
		"an admin's token for a project": token(map[string]any{"type": "prj", "environmentId": web.env[len("/v1/environments/"):]}),
	} {
		t.Log(who)
		var all struct {
			Machines []struct {
				ID           string
				Usable, Asks bool
				MemoryTotal  int64
			}
		}
		c.ok("GET", list, nil, &all)
		for _, m := range all.Machines {
			if m.Usable != (m.ID == forge.ID) || m.Asks || m.ID != forge.ID && m.MemoryTotal >= 0 {
				t.Errorf("%s sees %+v", who, m)
			}
		}
		for _, to := range []string{"quiet", quiet.ID, "server", "QUIET"} {
			c.fails(http.StatusForbidden, "services_only", "POST", send+to, nil)
			c.fails(http.StatusForbidden, "services_only", "POST", send+to+"&confirm=true", nil)
		}
		var d struct{ ID string }
		c.ok("POST", send+"forge", nil, &d)
		live(d.ID, "forge")
		built++
	}

	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", send+"quiet", nil)
	owner.fails(http.StatusUnprocessableEntity, "unknown_machine", "POST", send+"nowhere&confirm=true", nil)
	if n := len(owner.audited("action=build.services_machine")); n != 0 || onQuiet.Load() != 0 || onForge.Load() != built {
		t.Fatalf("%d entries in the audit log, quiet built %d, forge %d of %d", n, onQuiet.Load(), onForge.Load(), built)
	}
	var d struct{ ID string }
	owner.ok("POST", send+"quiet&confirm=true", nil, &d)
	live(d.ID, "quiet")
	live(web.deploy(), "forge") // it was for that one build
	if got := owner.audited("action=build.services_machine"); len(got) != 1 || onQuiet.Load() != 1 {
		t.Errorf("the audit log has %+v, quiet built %d", got, onQuiet.Load())
	}
	// Going back to that version builds nothing.
	owner.ok("POST", "/v1/deployments/"+d.ID+"/rollback", nil, &d)
	web.see(d.ID, "it is back", func(v builtView) bool { return v.State == "active" })
	if onQuiet.Load() != 1 || onForge.Load() != built+1 {
		t.Errorf("going back built something: quiet %d, forge %d", onQuiet.Load(), onForge.Load())
	}
}
