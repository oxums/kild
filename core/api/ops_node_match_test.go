package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
)

type matchOut struct {
	State   string
	Fit, Of int
	Order   []struct{ ID, Name, State, Reason string }
}

func needs(env string, required ...map[string]any) map[string]any {
	b := map[string]any{"required": required}
	if env != "" {
		b["environment"] = env
	}
	return b
}

// TestNodeMatchRights: which machines fit is for who may edit the environment that asks, and
// without one for admins. Nobody learns through it what there is in an environment of others.
func TestNodeMatchRights(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	owner.node("berlin")
	p := owner.project("shop")
	env := p.Environment.ID
	theirs := owner.project("theirs")
	secret, _ := owner.stageService(theirs.Environment.ID, "hush-model")
	owner.ok("POST", "/v1/environments/"+theirs.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	own, _ := owner.stageService(env, "web")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	editor, _ := h.member(owner, p, "ed@example.com", domain.ProjectEditor)
	viewer, _ := h.member(owner, p, "vera@example.com", domain.ProjectViewer)
	stranger, _ := h.member(owner, p, "sam@example.com", "")
	const path = "/v1/nodes/match"
	ram := map[string]any{"type": "ram", "amount": "1gb+"}

	for name, c := range map[string]*client{"an admin": owner, "an editor": editor} {
		var out matchOut
		if c.ok("POST", path, needs(env, ram), &out); out.Of != 2 || len(out.Order) != 2 {
			t.Errorf("%s sees %+v, and there are two machines", name, out)
		}
	}
	viewer.fails(http.StatusForbidden, "", "POST", path, needs(env, ram))
	stranger.fails(http.StatusNotFound, "", "POST", path, needs(env, ram))
	editor.fails(http.StatusNotFound, "", "POST", path, needs(theirs.Environment.ID, ram))
	for _, c := range []*client{editor, viewer, stranger} {
		c.fails(http.StatusForbidden, "admin_only", "POST", path, needs("", ram))
	}
	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "dep", "name": "ci", "environmentId": env, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	h.bearer(tok.Secret).fails(http.StatusForbidden, "", "POST", path, needs(env, ram)) // it deploys, and edits nothing

	// What others have is not there, by its id as little as by its name.
	for _, ref := range []string{secret, "hush-model"} {
		body := needs(env, ram)
		body["service"] = ref
		editor.fails(http.StatusNotFound, "", "POST", path, body)
		got := editor.fails(http.StatusUnprocessableEntity, "needs_invalid", "POST", path, needs(env, map[string]any{"type": "near", "service": ref}))
		if ref == secret && strings.Contains(got.Detail, "hush-model") {
			t.Errorf("an id of somebody else's service is answered with its name: %s", got.Detail)
		}
	}
	editor.ok("POST", path, needs(env, map[string]any{"type": "near", "service": own}), nil)
}

// TestNodeMatchHidesGPUs: a project that may not use GPUs does not hear of them (TestGPUsOfOthers),
// so none fits it.
func TestNodeMatchHidesGPUs(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	h.oneCard()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "gpu.inventory.ttl", 1000, ""); err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	bob := h.user(owner, "bob@example.com", "user")
	his := bob.project("bob")
	card := needs(his.Environment.ID, map[string]any{"type": "gpu", "model": "RTX 4090"})
	owner.cardState() // the backend was asked
	var out matchOut
	res := bob.do("POST", "/v1/nodes/match", card, &out)
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusOK && out.Fit > 0 {
		t.Errorf("who may not use GPUs hears of one that is free: %d %s", res.StatusCode, raw)
	}
	owner.ok("PUT", "/v1/config/project/gpu.allowed?id="+his.Project.ID, map[string]any{"value": true, "confirm": true}, nil)
	if bob.ok("POST", "/v1/nodes/match", card, &out); out.Fit != 1 {
		t.Errorf("allowed, and the free card does not fit: %+v", out)
	}
}
