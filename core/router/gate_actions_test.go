package router

import (
	"encoding/json"
	"strings"
	"testing"
)

// Edge case 15: a router that lacks the action (no edge gate) refuses it at stage.
func TestActionNeedsCapability(t *testing.T) {
	rs := []Rule{{ID: "rl", Then: Action{Type: "rate_limit", Rate: 10}}, {ID: "ch", Then: Action{Type: "challenge"}}}
	if err := Validate(rs, Limits{}, Caps{}, nil); err != nil {
		t.Fatalf("a router with every action: %v", err)
	}
	noGate := Caps{Actions: []string{"block", "redirect", "respond"}}
	err := Validate(rs, Limits{}, noGate, nil)
	if err == nil || !strings.Contains(err.Error(), "no edge gate") || len(err.(Errors)) != 2 {
		t.Fatalf("want both refused with the reason, got %v", err)
	}
	for _, bad := range []Action{
		{Type: "rate_limit"},                         // no rate
		{Type: "rate_limit", Rate: 1, Per: "week"},   // bad period
		{Type: "rate_limit", Rate: 1, Key: "cookie"}, // bad key
		{Type: "rate_limit", Rate: 1, Key: "header:bad header"},
		{Type: "rate_limit", Rate: 1, Over: "drop"},
		{Type: "rate_limit", Rate: 1, Status: 302},
		{Type: "challenge", Mode: "puzzle"},
		{Type: "challenge", Clearance: -1},
	} {
		if Validate([]Rule{{ID: "x", Then: bad}}, Limits{}, Caps{}, nil) == nil {
			t.Errorf("%+v must be refused", bad)
		}
	}
	if !UsesGate(rs) || UsesGate([]Rule{{ID: "b", Then: Action{Type: "block"}}}) ||
		!UsesGate([]Rule{{ID: "c", When: &Cond{Any: []Cond{{Field: "country", Op: "equals", Value: "DE"}}}, Then: Action{Type: "block"}}}) {
		t.Fatal("UsesGate")
	}
}

// Edge case 20: documents from before are unchanged: old rules parse,
// validate and evaluate as they did, and rate_limit_rps stays unused (no
// code reads it: this test only pins that old rules need no gate).
func TestOldRulesUnchanged(t *testing.T) {
	old := `[{"id":"deny","when":{"field":"path","op":"prefix","value":"/admin"},"then":{"type":"block"}},
	         {"id":"hdr","then":{"type":"headers","headers":[{"name":"X-A","value":"1"}]}}]`
	rs, err := Parse([]byte(old))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(rs, Limits{}, Caps{Actions: []string{"block", "redirect", "respond", "rewrite", "headers", "cache", "route"}}, nil); err != nil {
		t.Fatalf("an old rule set against an old router's caps: %v", err)
	}
	if UsesGate(rs) {
		t.Fatal("old rules must not turn the gate on")
	}
	again, _ := json.Marshal(rs)
	var a, b any
	_ = json.Unmarshal([]byte(old), &a)
	_ = json.Unmarshal(again, &b)
	if ja, jb := mustJSON(a), mustJSON(b); ja != jb {
		t.Fatalf("a round trip changed the document:\n%s\n%s", ja, jb)
	}
	res, err := Evaluate(rs, Request{URL: "/admin/x"})
	if err != nil || res.Outcome != "block" || res.Status != 403 || res.Gate != "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// "Try a request" describes gate actions without counting.
func TestTryGateActions(t *testing.T) {
	rs := []Rule{
		{ID: "rl", Then: Action{Type: "rate_limit", Rate: 100, Burst: 20}},
		{ID: "ch", When: &Cond{Field: "path", Op: "prefix", Value: "/app"}, Then: Action{Type: "challenge"}},
	}
	browser := map[string]string{"Accept": "text/html", "User-Agent": "Mozilla/5.0 (Macintosh) Safari/605.1.15"}
	res, _ := Evaluate(rs, Request{URL: "/app/x?y=1", Headers: browser, IP: "2001:db8::1"})
	if res.Outcome != "challenge" || res.Status != 302 || res.Location != "/.kild/challenge?rd=%2Fapp%2Fx%3Fy%3D1" ||
		!strings.Contains(res.Steps[0].Effect, "2001:db8::/64") {
		t.Fatalf("%+v", res)
	}
	res, _ = Evaluate(rs, Request{URL: "/app/x", Headers: browser, Cleared: true})
	if res.Outcome != "service" || res.Gate != "cleared" {
		t.Fatalf("%+v", res)
	}
	res, _ = Evaluate(rs, Request{URL: "/app/x", Headers: map[string]string{"Accept": "application/json"}})
	if res.Status != 403 || res.ResponseHeaders[ChallengeHeader] != "required" || !strings.Contains(res.Body, "challenge_required") {
		t.Fatalf("%+v", res)
	}
}
