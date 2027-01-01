package main

import (
	"errors"
	"testing"
)

// What an edit staged is told apart from what else waits in the draft, also the first setting of a service, or it
// would stay there while the command says that it was applied.
func TestEditFindsItsChange(t *testing.T) {
	domains := map[string]any{"patch": map[string]any{"config": map[string]any{"domains": []any{}}}}
	name := map[string]any{"patch": map[string]any{"name": "shop"}}
	for _, tc := range []struct {
		edit map[string]any
		path string
		want bool
	}{
		{domains, "config.domains", true}, {domains, "config", true}, {domains, "spec", true}, {domains, "", true},
		{domains, "config.replicas", false}, {domains, "variables.A", false}, {domains, "name", false},
		{name, "name", true}, {name, "", true}, {name, "config", false}, {name, "config.domains", false},
		{map[string]any{"patch": map[string]any{"variables": map[string]any{"A": "1"}}}, "variables.A", true},
		{map[string]any{"op": "delete"}, "", true},
	} {
		if got := (apiChange{Path: tc.path}).made(tc.edit); got != tc.want {
			t.Errorf("%v made %q: %v, want %v", tc.edit, tc.path, got, tc.want)
		}
	}
}

// People paste these lines, so a name is one word of them whatever is in it.
func TestQuoteArg(t *testing.T) {
	for in, want := range map[string]string{
		"web": "web", "shop/production/web": "shop/production/web", "a@example.com": "a@example.com", "": "''", "my web": "'my web'", "it's": `'it'\''s'`,
		"web;id": "'web;id'", "web&id": "'web&id'", "web|id": "'web|id'", "web>x": "'web>x'", "web\nid": "'web\nid'", "$(id)": "'$(id)'", "~web": "'~web'", "*": "'*'", "caf\u00e9": "'caf\u00e9'",
	} {
		if got := quoteArg(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestUnknownCommandSuggests(t *testing.T) {
	e := unknownCommand(root, "servics")
	if e.Code != "unknown_command" || e.Cmd != "kild service" {
		t.Fatalf("%+v", e)
	}
	svc, _, _ := root.Find([]string{"service"})
	if e := unknownCommand(svc, "redeplyo"); e.Cmd != "kild service redeploy" {
		t.Fatalf("%+v", e)
	}
	if e := unknownCommand(root, "zzzzzz"); e.Cmd != "kild --help" {
		t.Fatalf("%+v", e)
	}
	ce := usageProblem(root, errors.New(`unknown command "projcts" for "kild"`))
	var got *cliError
	if !errors.As(ce, &got) || got.Cmd != "kild project" {
		t.Fatalf("%+v", ce)
	}
}
