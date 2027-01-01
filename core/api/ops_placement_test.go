package api_test

import (
	"testing"
	"time"
)

// TestMoveVolumeRights: a deploy token may move a volume as it is. What changes
// or deletes data asks for the same right as a restore.
func TestMoveVolumeRights(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("rights")
	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "dep", "name": "ci", "environmentId": p.Environment.ID, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, &tok)
	ci, volume := h.bearer(tok.Secret), "/v1/environments/"+p.Environment.ID+"/volumes/res_none"
	ci.fails(404, "no_volume", "POST", volume+"/move?confirm=true", map[string]any{"to": "server"})
	for _, data := range []string{"there", "empty", "backup"} {
		ci.fails(403, "forbidden", "POST", volume+"/move?confirm=true", map[string]any{"to": "server", "data": data})
	}
	ci.fails(403, "forbidden", "DELETE", volume+"/copies/server?confirm=true", nil)
	owner.fails(404, "no_volume", "DELETE", volume+"/copies/server?confirm=true", nil)
}

// TestOneMachineAgain: what was placed while there was a node keeps its rows,
// and with the last node gone there is nothing left to choose or to show.
func TestOneMachineAgain(t *testing.T) {
	h := nodeHarness(t)
	h.fakes()
	owner := h.setupOwner()
	on := func() (o struct {
		On    bool
		Nodes []any
	}) {
		owner.ok("GET", "/v1/placement", nil, &o)
		return o
	}
	if on().On {
		t.Fatal("placement shows with one machine")
	}
	owner.node("berlin")
	owner.ok("POST", "/v1/nodes/berlin/cordon", nil, nil) // the service goes to the server
	p := owner.project("alone")
	id, _ := owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(p.Environment.ID, id, func(s statusOut) bool { return s.State == "active" })
	if o := on(); !o.On || len(o.Nodes) != 2 {
		t.Fatalf("with a node: %+v", o)
	}
	owner.ok("DELETE", "/v1/nodes/berlin?confirm=berlin&work=delete", nil, nil)
	if o := on(); o.On || len(o.Nodes) != 0 {
		t.Fatalf("placement still shows after the last node left: %+v", o)
	}
}
