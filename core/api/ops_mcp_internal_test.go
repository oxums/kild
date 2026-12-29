package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sshgw"
	"github.com/lu2000luk/kild/core/store"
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

// TestMainMarkIsKept: what the assistant or an MCP connection does for somebody who came through the main instance,
// and what they do over SSH, is written down as that: after a cut-off an admin looks for all of it with one filter.
// And it needs the same password first.
func TestMainMarkIsKept(t *testing.T) {
	s, st := newInternal(t)
	ctx := t.Context()
	u := &domain.User{Email: "eve@example.com", Name: "Eve", Role: domain.InstanceUser}
	must(t, st.CreateUser(ctx, u))
	made := &auth.Principal{User: u, Token: &domain.Token{ID: "tok_x", Type: domain.TokenPersonal, UserID: u.ID, Device: &domain.TokenDevice{Via: domain.SSOMain}}}
	for name, x := range map[string]struct {
		p          *auth.Principal
		main, asks bool
	}{
		"in its session":          {&auth.Principal{User: u, Session: &domain.Session{Provider: domain.SSOMain}}, true, true},
		"there with the password": {&auth.Principal{User: u, Session: &domain.Session{Provider: domain.SSOMain}, ConfirmedAt: time.Now()}, true, false},
		"with a token made so":    {made, true, false},
		"in their own":            {&auth.Principal{User: u, Session: &domain.Session{}}, false, false},
	} {
		got := narrowed(narrowed(x.p, "mcp", false, time.Hour), "assistant:x", false, time.Hour)
		if asks := s.Auth.Lasting(got) != nil; got.ThroughMain() != x.main || asks != x.asks {
			t.Errorf("the assistant %s: %+v, asks for the password: %v", name, got.Token.Device, asks)
		}
	}
	(&sshBackend{s: s}).Audit(ctx, made, &sshgw.Target{ResourceID: "res_x", Name: "api"}, "terminal.opened", nil)
	l, err := st.Store.(audit.Store).ListAudit(ctx, audit.Filter{Action: "terminal.opened"}, store.Page{Limit: 5})
	if err != nil || len(l.Items) != 1 || l.Items[0].ActorKind != audit.KindMain {
		t.Errorf("over SSH: %+v %v", l, err)
	}
	// Only a token opens SSH: one of a session would go on after the session.
	if _, key, err := s.Auth.OpenSession(ctx, st, u, auth.Meta{}); err != nil {
		t.Fatal(err)
	} else if _, err := (&sshBackend{s: s}).LoginToken(ctx, key, "192.0.2.1:22"); err == nil {
		t.Error("the key of a session is a password for SSH")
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
	for _, id := range []string{"create-token", "list-shell-sessions", "create-terminal-share", "claim-terminal-guest", "join-terminal", "open-vm-display", "vm-display-socket", "get-vm-screenshot"} {
		if cat[id] != nil {
			t.Errorf("%s is a tool", id)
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
	if !assistantMay(s.opTools()["add-dashboard-panel"], "add-dashboard-panel") || !slices.Contains(assistantConfirm, "update-dashboard") {
		t.Fatal("add-dashboard-panel is the assistant's only dashboard write without a card")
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
		if !x.ReadOnly || x.Destructive {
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

// The address can only narrow what a token may do: whatever is unclear is
// refused or read as the narrower of the two.
func TestMCPOptions(t *testing.T) {
	for in, want := range map[string]mcpOptions{
		"": {},
		"project=prj_1&read_only=1&tools=operations&groups=Canvas": {project: "prj_1", readOnly: true, tools: "operations", groups: "Canvas"},
		"options=project:prj_1,read_only,operations":               {project: "prj_1", readOnly: true, tools: "operations"},
		"options=read_only,+curated,":                              {readOnly: true, tools: "curated"},
		"options=read_only&options=project:prj_1":                  {readOnly: true, project: "prj_1"},
		"options=read_only&read_only=false":                        {readOnly: true},
		"read_only=false&read_only=true":                           {readOnly: true},
		"read_only=yes":                                            {readOnly: true},
		"read_only=0":                                              {},
		"project=prj_1&options=project:prj_1":                      {project: "prj_1"},
	} {
		if got, err := parseMCPOptions(in); err != nil || got != want {
			t.Errorf("%s = %+v, %v, want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"options=project:", "options=readonly", "options=read_only,write", "options=project:a,project:b", "project=a&options=project:b",
		"project=a&project=b", "options=curated,operations", "options=read_only;project:a", "project=a&x=%zz",
		"project=", "project=&options=project:prj_1", "environment=env_1", "readOnly=true", "read-only=1", "Project=prj_1"} {
		if got, err := parseMCPOptions(in); err == nil {
			t.Errorf("%s must be refused, got %+v", in, got)
		}
	}
	if _, err := parseMCPOptions("readOnly=true"); !strings.Contains(err.Error(), "write it read_only=") {
		t.Error(err)
	}
}
