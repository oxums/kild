package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestNounArgs(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"service web logs -f", "service logs --service=web -f"},
		{"services", "services"},
		{"svc web url --open", "svc url --service=web --open"},
		{"service web variables set A=1 B=2", "service variables set --service=web A=1 B=2"},
		{"service web domains generate", "service domains generate --service=web"},
		{"service shop/production/web deployments rollback", "service deployments rollback --service=shop/production/web"},
		{"project shop rename store", "project rename --project=shop store"},
		{"project shop production apply --yes", "project apply --project=shop --env=production --yes"},
		{"project shop envs", "project envs --project=shop"},
		{"project shop environment staging rename qa", "project environment rename --project=shop --env=staging qa"},
		{"project shop", "project shop"}, // a name alone: show it
		{"environment staging sleep", "environment sleep --env=staging"},
		{"sandbox scratch exec -- ls -la", "sandbox exec --sandbox=scratch -- ls -la"},
		{"--json service web status", "--json service status --service=web"},
		{"-y project shop delete", "-y project delete --project=shop"},
		{"logs web -f", "logs web -f"}, // flat commands are left alone
		{"service logs web", "service logs web"},
		{"service web nonsense", "service web nonsense"}, // no verb: the noun explains
		{"__complete service web lo", "__complete service web lo"},
		{"__complete service web logs ", "__complete service logs --service=web "},
	} {
		got := strings.Join(nounArgs(strings.Split(tc.in, " ")), " ")
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
}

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

func TestNounAliasesResolve(t *testing.T) {
	for in, want := range map[string]string{
		"projects": "project", "project list": "list", "project ls": "list", "projects envs": "environments",
		"services": "service", "service list": "list", "svc ls": "list", "resources": "service",
		"envs": "environment", "environments": "environment", "environment list": "list",
		"list": "list", "ls": "list", "tree": "list",
		"sandboxes": "sandbox", "functions": "function", "member": "members", "invite": "invites",
		"service vars set": "set", "service domain generate": "generate", "service deploys rollback": "rollback",
		"service generate_domain": "generate_domain", "project create_environment": "create_environment",
		"env": "variables", // kept: kild env is kild variables
	} {
		c, _, err := root.Find(strings.Fields(in))
		if err != nil || c.Name() != want {
			t.Errorf("%q: found %v (%v), want %s", in, c.Name(), err, want)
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

func TestFlagProblemSuggests(t *testing.T) {
	c, _, _ := root.Find([]string{"service", "metrics"})
	e := flagProblem(c, errors.New("unknown flag: --rang"))
	if e.What != "Unknown flag --rang" || !strings.Contains(e.Fix, "--range") {
		t.Fatalf("%+v", e)
	}
	c, _, _ = root.Find([]string{"conformance"})
	if e := flagProblem(c, errors.New("unknown shorthand flag: 'm' in -m")); !strings.Contains(e.Fix, "conformance -- python3") {
		t.Errorf("%+v", e)
	}
}

func TestParseAssignments(t *testing.T) {
	got, err := parseAssignments([]string{"A=1", "B=", "C=x=y", "S=-"}, strings.NewReader("secret\n"))
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"A": "1", "B": "", "C": "x=y", "S": "secret"} {
		if got[k] == nil || *got[k] != want {
			t.Errorf("%s = %v, want %q", k, got[k], want)
		}
	}
	for _, bad := range [][]string{{"A"}, {"=1"}, {"KILD_X=1"}, {"A=-", "B=-"}} {
		if _, err := parseAssignments(bad, strings.NewReader("")); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}

func TestTakeRefs(t *testing.T) {
	refs, rest := takeRefs([]string{"--service=web", "-e", "staging", "-f", "--", "-p", "x"})
	if refs["ref"] != "web" || refs["env"] != "staging" || refs["project"] != "" {
		t.Fatalf("refs %v", refs)
	}
	if !slices.Equal(rest, []string{"-f", "--", "-p", "x"}) {
		t.Fatalf("rest %v", rest)
	}
}

func TestPickFrom(t *testing.T) {
	flagYes = true // no prompts
	defer func() { flagYes = false }()
	type it struct{ id, name, path string }
	items := []it{{"1", "web", "shop/prod/web"}, {"2", "web", "shop/staging/web"}, {"3", "api", "shop/prod/api"}}
	id, name, label := func(i it) string { return i.id }, func(i it) string { return i.name }, func(i it) string { return i.path }
	hint := func(it) string { return "" }
	if got, err := pickFrom("service", "service", "API", items, id, name, label, hint); err != nil || got.id != "3" {
		t.Fatalf("by name: %v %v", got, err)
	}
	if got, err := pickFrom("service", "service", "shop/staging/web", items, id, name, label, hint); err != nil || got.id != "2" {
		t.Fatalf("by path: %v %v", got, err)
	}
	var ce *cliError
	if _, err := pickFrom("service", "service", "web", items, id, name, label, hint); !errors.As(err, &ce) || ce.Code != "ambiguous" {
		t.Fatalf("ambiguous: %v", err)
	}
	if _, err := pickFrom("service", "service", "wbe", items, id, name, label, hint); !errors.As(err, &ce) || ce.Code != "not_found" || !strings.Contains(ce.Fix, "shop/prod/web") {
		t.Fatalf("near miss: %+v", ce)
	}
}

func TestPolishRootGroupsEveryCommand(t *testing.T) {
	polishRoot()
	ids := map[string]bool{}
	for _, g := range root.Groups() {
		ids[g.ID] = true
	}
	for _, c := range root.Commands() {
		if !c.Hidden && !ids[c.GroupID] && c.Name() != "help" && c.Name() != "completion" {
			t.Errorf("%s: group %q", c.Name(), c.GroupID)
		}
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c != root && c.HasSubCommands() && !c.Runnable() {
			t.Errorf("%s: a group without a run function prints help for an unknown verb", c.CommandPath())
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(root)
}
