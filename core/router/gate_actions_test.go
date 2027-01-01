package router

import (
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
