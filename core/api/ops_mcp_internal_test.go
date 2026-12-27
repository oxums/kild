package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

func TestNarrowScopes(t *testing.T) {
	cases := []struct {
		in       []string
		readOnly bool
		want     string
	}{
		{nil, false, "read,stage"},
		{[]string{"*"}, false, "read,stage"},
		{[]string{"read", "edit", "deploy", "manage"}, false, "read,stage"},
		{[]string{"environment:*"}, false, "environment:read,environment:stage"},
		{[]string{"environment:edit", "project:read"}, false, "environment:stage,project:read"},
		{[]string{"deploy"}, false, "none"},
		{[]string{"*"}, true, "read"},
	}
	for _, c := range cases {
		got := narrowScopes(c.in, c.readOnly)
		slices.Sort(got)
		if strings.Join(got, ",") != c.want {
			t.Errorf("narrowScopes(%v, %v) = %v, want %s", c.in, c.readOnly, got, c.want)
		}
	}
	// Whatever the caller could do, the narrowed credential can never apply.
	p := &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceOwner}}
	if n := narrowed(p, "assistant:x", false, 0); authz.CanApply(n) || n.Token.ID != "assistant:x" {
		t.Fatalf("narrowed %+v can apply", n.Token)
	}
}

func TestOpToolCatalog(t *testing.T) {
	s, _ := newInternal(t)
	cat := s.opTools()
	for _, id := range []string{"apply-changeset", "stage-change", "deploy-template", "create-coding-task", "get-ai-status"} {
		if cat[id] == nil {
			t.Errorf("%s is not a tool", id)
		}
	}
	for id, op := range cat {
		for _, tag := range op.tags {
			if slices.Contains(mcpNeverTags, tag) {
				t.Errorf("%s (%s) must never be a tool", id, tag)
			}
		}
		// Every $ref resolves inside the tool's own schema.
		var sch struct {
			Defs map[string]json.RawMessage `json:"$defs"`
		}
		if err := json.Unmarshal(op.tool.InputSchema, &sch); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		for _, m := range strings.Split(string(op.tool.InputSchema), `"#/$defs/`)[1:] {
			name, _, _ := strings.Cut(m, `"`)
			if sch.Defs[name] == nil {
				t.Errorf("%s: $ref %s has no $defs entry", id, name)
			}
		}
		if strings.Contains(string(op.tool.InputSchema), "#/components/") {
			t.Errorf("%s: a reference to the OpenAPI components is left", id)
		}
	}
	apply := cat["apply-changeset"]
	if apply.method != http.MethodPost || !apply.body || !strings.Contains(string(apply.tool.InputSchema), `"id"`) {
		t.Fatalf("apply-changeset tool %+v", apply)
	}
	if del := cat["delete-coding-task"]; del == nil || !del.tool.Annotations.DestructiveHint || !strings.Contains(string(del.tool.InputSchema), `"confirm"`) {
		t.Fatalf("a DELETE tool needs confirm and the destructive hint: %+v", del)
	}
	if !assistantMay(cat["deploy-template"], "deploy-template") || assistantMay(apply, "apply-changeset") {
		t.Fatal("the assistant stages with deploy-template and never calls apply-changeset")
	}
}

// The assistant adds dashboard panels itself with the user's own
// permissions, and stages everything else with a credential that cannot edit (D156).
func TestAssistantPrincipal(t *testing.T) {
	s, _ := newInternal(t)
	if !assistantMay(s.opTools()["add-dashboard-panel"], "add-dashboard-panel") || assistantMay(s.opTools()["update-dashboard"], "update-dashboard") {
		t.Fatal("add-dashboard-panel is the assistant's only dashboard write")
	}
	editor := domain.Roles{Project: domain.ProjectEditor}
	viewer := domain.Roles{Project: domain.ProjectViewer}
	proj := authz.Resource{Kind: authz.KindProject, ID: "prj_x"}
	user := &auth.Principal{User: &domain.User{ID: "usr_me", Role: domain.InstanceUser}}
	direct := assistantPrincipal(user, "c", "add-dashboard-panel")
	if !authz.Decide(editor, direct, authz.Edit, proj) || authz.Decide(viewer, direct, authz.Edit, proj) {
		t.Fatal("add-dashboard-panel must run with exactly the user's permissions")
	}
	if authz.Decide(editor, assistantPrincipal(user, "c", "stage-change"), authz.Edit, proj) {
		t.Fatal("other tools keep the stage-only credential")
	}
	readOnly := &auth.Principal{User: user.User, Token: &domain.Token{ID: "tok", Type: domain.TokenPersonal, Scopes: []string{"read"}}}
	if authz.Decide(editor, assistantPrincipal(readOnly, "c", "add-dashboard-panel"), authz.Edit, proj) {
		t.Fatal("a read-only token stays read-only")
	}
}

// GET /v1/mcp says exactly what a connection with the same choices lists.
func TestMCPInfo(t *testing.T) {
	s, p := mcpOwner(t)
	def, err := s.mcpInfo(t.Context(), p, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := toolNames(t, curated(s, p)); !def.Enabled || def.Mode != "curated" || len(def.Tools) != len(want) || def.Tools[0].Name != want[0] || def.Tools[0].Title == "" {
		t.Fatalf("default: %+v, want the tools %v", def, want)
	}
	if def.Operations <= len(def.Tools) {
		t.Fatalf("%d operations with %d tools: search-operations reaches more", def.Operations, len(def.Tools))
	}
	ro, _ := s.mcpInfo(t.Context(), p, "curated", true)
	if len(ro.Tools) >= len(def.Tools) || ro.Operations >= def.Operations {
		t.Fatalf("read only: %d tools and %d operations, no fewer than %d and %d", len(ro.Tools), ro.Operations, len(def.Tools), def.Operations)
	}
	for _, x := range ro.Tools {
		if !x.ReadOnly && x.Name != toolCall {
			t.Errorf("read only offers %s", x.Name)
		}
	}
	all, _ := s.mcpInfo(t.Context(), p, "operations", false)
	if all.Mode != "operations" || len(all.Tools) != all.Operations {
		t.Fatalf("operations: %s, %d tools for %d operations", all.Mode, len(all.Tools), all.Operations)
	}
	if err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "mcp.enabled", false, "test"); err != nil {
		t.Fatal(err)
	}
	if off, _ := s.mcpInfo(t.Context(), p, "", false); off.Enabled {
		t.Fatal("mcp.enabled off is not reported")
	}
}

func TestMCPOptions(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"options=project:prj_1,read_only,operations": "project=prj_1&read_only=true&tools=operations",
		"options=read_only,+curated,":                "read_only=true&tools=curated",
		"options=read_only&read_only=false":          "read_only=false", // an explicit parameter wins
	} {
		q, _ := url.ParseQuery(in)
		if bad := expandMCPOptions(q); bad != "" {
			t.Errorf("%s: refused %q", in, bad)
		}
		q.Del("options")
		if got := q.Encode(); got != want {
			t.Errorf("%s = %s, want %s", in, got, want)
		}
	}
	for _, in := range []string{"project:", "readonly", "read_only,write"} {
		if expandMCPOptions(url.Values{"options": {in}}) == "" {
			t.Errorf("%s: must be refused, or a typo silently widens what the agent may do", in)
		}
	}
}
