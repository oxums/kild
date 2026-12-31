package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/mcp"
	"github.com/lu2000luk/kild/core/store"
)

func mcpOwner(t *testing.T) (*Server, *auth.Principal) {
	t.Helper()
	s, st := newInternal(t)
	u := &domain.User{Email: "ada@example.com", Name: "Ada", Role: domain.InstanceOwner}
	if err := st.CreateUser(store.WithActor(t.Context(), "system"), u); err != nil {
		t.Fatal(err)
	}
	return s, &auth.Principal{User: u}
}

func curated(s *Server, p *auth.Principal) *mcpBackend {
	b := &mcpBackend{s: s, p: p, r: httptest.NewRequest(http.MethodPost, "/mcp", nil), mode: "curated"}
	for _, g := range strings.Split(setMCPGroups.Get(s.cfg, config.Instance), ",") {
		b.groups = append(b.groups, strings.TrimSpace(g))
	}
	return b
}

func toolNames(t *testing.T, b *mcpBackend) []string {
	t.Helper()
	tools, err := b.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range tools {
		out = append(out, x.Name)
	}
	return out
}

// No model runs a check on a machine or asks for fixes, over MCP or in the chat: both use this list.
func TestFixRunsAreNoTool(t *testing.T) {
	s, _ := mcpOwner(t)
	cat := s.opTools()
	if cat["list-fix-checks"] == nil || cat["explain-error"] == nil {
		t.Fatal("the list of tools is not what this test expects")
	}
	for _, id := range []string{"run-fix-check", "suggest-fixes", "get-fix-suggestions"} {
		if cat[id] != nil {
			t.Errorf("a model can call %s", id)
		}
	}
}

func TestMCPCuratedTools(t *testing.T) {
	s, p := mcpOwner(t)
	cat := s.opTools()
	b := curated(s, p)
	// Every default core id is a real operation: a typo would silently drop a tool.
	for _, id := range b.coreIDs() {
		if cat[id] == nil {
			t.Errorf("mcp.tools.core names %s, which is not an operation", id)
		}
	}
	for _, m := range metaTools() {
		if cat[m.Name] != nil {
			t.Errorf("%s collides with an operation id", m.Name)
		}
		if !json.Valid(m.InputSchema) || (m.OutputSchema != nil && !json.Valid(m.OutputSchema)) {
			t.Errorf("%s: a schema is not valid JSON", m.Name)
		}
	}
	names := toolNames(t, b)
	for _, want := range []string{"list-projects", "get-environment-view", "apply-changeset", "explain-error", toolSearch, toolCall, toolCheck} {
		if !slices.Contains(names, want) {
			t.Errorf("curated tools %v lack %s", names, want)
		}
	}
	if len(names) > 30 {
		t.Errorf("%d curated tools: the point is a short list", len(names))
	}
	ops := *b
	ops.mode = "operations"
	if n := len(toolNames(t, &ops)); n <= len(names) || slices.Contains(toolNames(t, &ops), toolSearch) {
		t.Errorf("operations mode: %d tools, want every operation and no meta tools", n)
	}
	// read_only drops every write, also from the curated list, and keeps the POSTs that only read.
	ro := curated(s, p)
	ro.readOnly = true
	left, _ := ro.Tools(t.Context())
	for _, x := range left {
		if op := cat[x.Name]; op != nil && op.method != http.MethodGet && !slices.Contains(readingPosts, x.Name) || !x.Annotations.ReadOnlyHint || x.Annotations.DestructiveHint {
			t.Errorf("read_only offers %s (%+v)", x.Name, x.Annotations)
		}
	}
	for _, want := range []string{"resource-logs", "query-telemetry", "explain-error", toolCall} {
		if !slices.Contains(toolNames(t, ro), want) {
			t.Errorf("read_only lacks %s", want)
		}
	}
	ro.groups = nil
	for _, want := range readingPosts {
		if ro.callable(want) == nil {
			t.Errorf("read_only with every group lacks %s, which only reads", want)
		}
	}
	// What a client must ask for first says so, whatever its method.
	for id, risky := range map[string]bool{"apply-changeset": true, "discard-change": true, "rollback-deployment": true, "empty-bucket": true, "delete-kv-keys": true, "cache-purge": true,
		"exec-resource": true, "delete-project": true, "stage-change": false, "redeploy-resource": false, "query-telemetry": false, "list-projects": false} {
		if cat[id] == nil || cat[id].tool.Annotations.DestructiveHint != risky {
			t.Errorf("%s: destructive is not %v (%+v)", id, risky, cat[id])
		}
	}
	// An explicit ?groups= narrows the curated list too.
	g := curated(s, p)
	g.groups, g.explicitGroups = []string{"Projects"}, true
	for _, n := range toolNames(t, g) {
		if op := cat[n]; op != nil && !slices.Contains(op.tags, "Projects") {
			t.Errorf("groups=Projects offers %s (%v)", n, op.tags)
		}
		if n == toolCheck {
			t.Error("check-deployment needs the Deployments group")
		}
	}
}

func searchResult(t *testing.T, b *mcpBackend, args string) searchOut {
	t.Helper()
	res, err := b.Call(t.Context(), toolSearch, json.RawMessage(args))
	if err != nil || res.IsError {
		t.Fatalf("search %s: %v %+v", args, err, res)
	}
	out, ok := res.Structured.(searchOut)
	if !ok {
		t.Fatalf("structured %T", res.Structured)
	}
	return out
}

func TestMCPSearchOperations(t *testing.T) {
	s, p := mcpOwner(t)
	b := curated(s, p)
	out := searchResult(t, b, `{}`)
	if len(out.Groups) == 0 || out.Matched == 0 || len(out.Operations) != 0 {
		t.Fatalf("empty query lists groups: %+v", out)
	}
	out = searchResult(t, b, `{"query":"rollback-deployment"}`)
	if len(out.Operations) == 0 || out.Operations[0].Name != "rollback-deployment" || out.Operations[0].InputSchema == nil {
		t.Fatalf("an exact id ranks first, with its schema: %+v", out.Operations)
	}
	out = searchResult(t, b, `{"query":"deployments","limit":2,"includeSchema":false}`)
	if len(out.Operations) != 2 || out.Matched < 2 || out.Operations[0].InputSchema != nil {
		t.Fatalf("limit and includeSchema: %+v", out)
	}
	for _, o := range searchResult(t, b, `{"query":"environment","group":"Changes","limit":50}`).Operations {
		if o.Group != "Changes" && !slices.Contains(s.opTools()[o.Name].tags, "Changes") {
			t.Errorf("group filter let %s (%s) through", o.Name, o.Group)
		}
	}
	ro := curated(s, p)
	ro.readOnly = true
	for _, o := range searchResult(t, ro, `{"query":"delete","limit":50}`).Operations {
		if o.Method != http.MethodGet {
			t.Errorf("read_only search offers %s %s", o.Method, o.Name)
		}
	}
	if res, _ := b.Call(t.Context(), toolSearch, json.RawMessage(`{"query":42}`)); !res.IsError {
		t.Error("bad arguments must be a tool error, not a crash")
	}
	// An operation in a group the connection does not have is named with the way to get it, never as if Kild had none.
	const q, call = `{"query":"take volume snapshot"}`, `{"name":"take-volume-snapshot"}`
	for name, args := range map[string]string{toolSearch: q, toolCall: call} {
		if res, _ := b.Call(t.Context(), name, json.RawMessage(args)); !strings.Contains(res.Text, "is in the group Volumes") || !strings.Contains(res.Text, `,Coding,Volumes"`) {
			t.Errorf("%s: %s", name, res.Text)
		}
		if res, _ := ro.Call(t.Context(), name, json.RawMessage(args)); strings.Contains(res.Text, "take-volume-snapshot is in the group") {
			t.Errorf("read_only: another group would not make this write possible: %s", res.Text)
		}
	}
	if res, _ := b.Call(t.Context(), toolSearch, json.RawMessage(`{"query":"create project"}`)); strings.Contains(res.Text, "is in the group") {
		t.Errorf("a good match needs no hint: %s", res.Text)
	}
}

// Who asks an agent to go back in time says it in many ways, and hardly ever "time travel".
func TestMCPFindsTimeTravel(t *testing.T) {
	s, p := mcpOwner(t)
	b := curated(s, p)
	for query, want := range map[string]string{
		"go back in time":                             "start-time-travel",
		"restore the environment to yesterday":        "plan-time-travel",
		"roll back data and settings":                 "plan-time-travel",
		"undo a bad migration with its data":          "plan-time-travel",
		"copy of production as it was an hour ago":    "plan-time-travel",
		"snapshot of the whole environment":           "take-point-in-time",
		"save a restore point before I change things": "take-point-in-time",
		"undo going back":                             "undo-time-travel",
		"what can I go back to":                       "get-time-travel",
	} {
		args, _ := json.Marshal(map[string]any{"query": query, "includeSchema": false})
		var got []string
		for _, o := range searchResult(t, b, string(args)).Operations {
			got = append(got, o.Name)
		}
		if !slices.Contains(got, want) {
			t.Errorf("%q does not find %s: %v", query, want, got)
		}
	}
}

// An agent that takes a setting back sees what that deletes before it says yes,
// as a person does. More to keep is never a question.
func TestMCPResetSaysWhatGoes(t *testing.T) {
	s, p := mcpOwner(t)
	b := curated(s, p)
	b.groups = nil // ?groups=all: settings are not among the default ones
	s.dataDir = t.TempDir()
	dir := filepath.Join(s.dataDir, "backups")
	must(t, os.Mkdir(dir, 0o700))
	for i := range 7 {
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("kild-0.%d.0.db", i)), []byte("x"), 0o600))
	}
	call := func(name, args string) *mcp.Result {
		t.Helper()
		res, err := b.Call(t.Context(), toolCall, json.RawMessage(`{"name":"`+name+`","arguments":{"scope":"instance","key":"update.backups.keep"`+args+`}}`))
		must(t, err)
		return res
	}
	if res := call("set-setting", `,"body":{"value":10}`); res.IsError {
		t.Fatalf("10: %s", res.Text)
	}
	if res := call("reset-setting", ""); !res.IsError || !strings.Contains(res.Text, "This deletes 2 copies of the database") {
		t.Fatalf("back to 5: %s", res.Text)
	}
	if res := call("reset-setting", `,"confirm":true`); res.IsError {
		t.Fatalf("back to 5, with a yes: %s", res.Text)
	}
	if res := call("set-setting", `,"body":{"value":6}`); res.IsError {
		t.Fatalf("5 to 6 keeps one more: %s", res.Text)
	}
}

func TestMCPCallOperation(t *testing.T) {
	s, p := mcpOwner(t)
	b := curated(s, p)
	ctx := t.Context()
	res, err := b.Call(ctx, toolCall, json.RawMessage(`{"name":"list-projects","arguments":{}}`))
	if err != nil || res.IsError || res.Structured == nil {
		t.Fatalf("call-operation list-projects: %v %+v", err, res)
	}
	res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"no-such-op"}`))
	if !res.IsError || !strings.Contains(res.Text, "search-operations") {
		t.Fatalf("unknown operation: %+v", res)
	}
	res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"delete-project","arguments":{"id":"prj_x"}}`))
	if !res.IsError || !strings.Contains(res.Text, "confirm") {
		t.Fatalf("a delete without confirm must not run: %+v", res)
	}
	// This delete wants the project's name, which "true" is not.
	ws := &domain.Workspace{Name: "Team"}
	must(t, s.st.CreateWorkspace(ctx, ws, ""))
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "old"}
	must(t, s.st.CreateProject(ctx, pr))
	if res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"delete-coding-task","arguments":{"id":"x","confirm":"no"}}`)); !res.IsError || !strings.Contains(res.Text, `"confirm": true`) {
		t.Fatalf("a no is no confirmation: %+v", res)
	}
	if res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"delete-project","arguments":{"id":"`+pr.ID+`","confirm":true}}`)); !res.IsError {
		t.Fatalf("deleted without its name: %+v", res)
	}
	if res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"delete-project","arguments":{"id":"`+pr.ID+`","confirm":"old"}}`)); res.IsError {
		t.Fatalf("deleting by name: %+v", res)
	}
	res, _ = b.Call(ctx, toolCall, json.RawMessage(`{"name":"get-project","arguments":{"id":"prj_missing"}}`))
	if !res.IsError || !strings.Contains(res.Text, "HTTP 404") || !strings.Contains(res.Text, "Fix:") {
		t.Fatalf("a failure says what and the fix: %+v", res)
	}
	// An operation found by search is callable by its own name too; unknown names are protocol errors.
	if res, err := b.Call(ctx, "list-projects", json.RawMessage(`{}`)); err != nil || res.IsError {
		t.Fatalf("direct call: %v %+v", err, res)
	}
	var unknown *mcp.UnknownToolError
	if _, err := b.Call(ctx, "no-such-op", json.RawMessage(`{}`)); !errors.As(err, &unknown) {
		t.Fatalf("unknown tool: %v", err)
	}
	ro := curated(s, p)
	ro.readOnly = true
	if res, _ := ro.Call(ctx, toolCall, json.RawMessage(`{"name":"create-project","arguments":{"body":{"name":"x"}}}`)); !res.IsError {
		t.Fatal("read_only must not reach a write through call-operation")
	}
}

func TestMCPCheckDeployment(t *testing.T) {
	s, p := mcpOwner(t)
	b := curated(s, p)
	res, err := b.Call(context.Background(), toolCheck, json.RawMessage(`{"deploymentId":"dep_missing","waitSeconds":30}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "404") {
		t.Fatalf("missing deployment: %v %+v", err, res)
	}
	if res, _ := b.Call(t.Context(), toolCheck, json.RawMessage(`{}`)); !res.IsError {
		t.Fatal("no deploymentId must be a tool error")
	}
	for st, want := range map[domain.DeploymentState]bool{domain.DeployActive: true, domain.DeployFailed: true, domain.DeployBuilding: false, domain.DeployQueued: false} {
		if settled(&domain.Deployment{State: st}) != want {
			t.Errorf("settled(%s) = %v", st, !want)
		}
	}
	ctx := store.WithActor(t.Context(), "system") // one that is kept for its workflow runs, perhaps for months
	ws := &domain.Workspace{Name: "Team"}
	must(t, s.st.CreateWorkspace(ctx, ws, ""))
	shop := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	must(t, s.st.CreateProject(ctx, shop))
	doc := domain.NewDocument()
	doc.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	e := &domain.Environment{ProjectID: shop.ID, Name: "production"}
	must(t, s.st.CreateEnvironment(ctx, e, doc))
	d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_api", Revision: 1, State: domain.DeployDraining, Step: "held"}
	must(t, s.st.CreateDeployment(ctx, d))
	res, err = b.Call(ctx, toolCheck, json.RawMessage(`{"deploymentId":"`+d.ID+`","waitSeconds":30}`))
	if err != nil || res.IsError || !strings.Contains(res.Text, "kild workflows runs --deployment "+d.ID) {
		t.Errorf("a kept one: %v %+v", err, res)
	}
	if settled(&domain.Deployment{State: domain.DeployDraining, Step: "finishing"}) {
		t.Error("one that ends its steps is settled")
	}
	hints := explainAll([]string{"", "write /data/x: no space left on device", "ENOSPC: no space left on device", "all good"})
	if len(hints) != 1 {
		t.Errorf("one hint per failure, got %+v", hints)
	}
}

func TestOpResult(t *testing.T) {
	var items []string
	for i := range 200 {
		items = append(items, fmt.Sprintf(`{"id":"x%03d","text":"%s"}`, i, strings.Repeat("a", 40)))
	}
	list := []byte("[" + strings.Join(items, ",") + "]")
	res := opResult(200, list, 2048)
	cut, _, _ := strings.Cut(res.Text, "\nShowing")
	if res.IsError || !json.Valid([]byte(cut)) || len(cut) > 2048 || !strings.Contains(res.Text, "of 200 items") {
		t.Fatalf("a long list keeps whole items: %d bytes, %q", len(cut), res.Text[len(res.Text)-200:])
	}
	if arr, ok := res.Structured.([]any); !ok || len(arr) == 0 || len(arr) == 200 {
		t.Fatalf("structured is the kept items: %T", res.Structured)
	}
	page := []byte(`{"next":"c1","items":` + string(list) + `}`)
	res = opResult(200, page, 2048)
	cut, _, _ = strings.Cut(res.Text, "\nShowing")
	if !json.Valid([]byte(cut)) || !strings.Contains(cut, `"next":"c1"`) {
		t.Fatalf("a page keeps its cursor: %q", cut)
	}
	res = opResult(200, []byte(`{"blob":"`+strings.Repeat("é", 3000)+`"}`), 2048)
	if res.Structured != nil || !strings.Contains(res.Text, "not valid JSON") || !strings.Contains(res.Text, "mcp.result.max_bytes") {
		t.Fatalf("other long answers are cut with a note: %+v", res.Structured)
	}
	res = opResult(200, []byte(`{"a":1}`), 2048)
	if m, ok := res.Structured.(map[string]any); !ok || m["a"] != float64(1) {
		t.Fatalf("small answers are structured: %+v", res)
	}
	prob := `{"status":422,"title":"Unprocessable Entity","detail":"disk full","code":"invalid","hint":{"code":"disk_full","title":"The disk is full","why":"logs grew","steps":[{"text":"Free space","command":"kild doctor"}]}}`
	res = opResult(422, []byte(prob), 4096)
	for _, want := range []string{"HTTP 422 (invalid)", "What: The disk is full", "Why: logs grew", "1. Free space `kild doctor`", `"hint"`} {
		if !res.IsError || !strings.Contains(res.Text, want) {
			t.Errorf("problem text lacks %q: %s", want, res.Text)
		}
	}
	res = opResult(403, []byte(`{"status":403,"title":"Forbidden","detail":"no","code":"forbidden"}`), 4096)
	if !strings.Contains(res.Text, "Fix: this token's roles or scopes") {
		t.Errorf("a 403 without a hint still says the fix: %s", res.Text)
	}
	if res := opResult(204, nil, 10); res.IsError || res.Text != "Done (HTTP 204)." {
		t.Errorf("empty answer: %+v", res)
	}
}

func TestMCPOrigin(t *testing.T) {
	s, _ := newInternal(t)
	r := httptest.NewRequest(http.MethodPost, "http://kild.example.com/mcp", nil)
	for origin, want := range map[string]bool{"http://kild.example.com": true, "https://evil.example": false, "null": false} {
		if s.mcpOriginOK(r, origin) != want {
			t.Errorf("origin %s: want %v", origin, want)
		}
	}
	if err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "mcp.allowed_origins", "https://app.example.com", "test"); err != nil {
		t.Fatal(err)
	}
	if !s.mcpOriginOK(r, "https://app.example.com") {
		t.Error("mcp.allowed_origins lets a listed origin through")
	}
}

func TestMCPDocsLinks(t *testing.T) {
	src := "https://github.com/oxums/kild/blob/master/site/src/content/docs/"
	if got := docsLink(src, "reference/query-language.mdx"); got != src+"reference/query-language.mdx" {
		t.Errorf("source link %s", got)
	}
	for file, want := range map[string]string{"reference/query-language.mdx": "https://docs.example.com/reference/query-language/",
		"reference/api/index.md": "https://docs.example.com/reference/api/", "concepts.mdx": "https://docs.example.com/concepts/"} {
		if got := docsLink("https://docs.example.com", file); got != want {
			t.Errorf("site link %s = %s, want %s", file, got, want)
		}
	}
	if docsLink(" ", "concepts.mdx") != "" {
		t.Error("no address: no link")
	}
	// Every linked page exists in the docs sources.
	for _, d := range mcpDocs {
		if _, err := os.Stat(filepath.Join("..", "..", "site", "src", "content", "docs", filepath.FromSlash(d.file))); err != nil {
			t.Errorf("docs page %s: %v", d.file, err)
		}
	}
	s, p := mcpOwner(t)
	b := curated(s, p)
	if in := b.docsInstructions(); !strings.Contains(in, "Query language (kQL) "+src+"reference/query-language.mdx") || strings.Contains(in, "llms-full") {
		t.Errorf("instructions: %s", in)
	}
	tools, _ := b.Tools(t.Context())
	for _, x := range tools {
		if x.Name == "query-telemetry" && !strings.Contains(x.Description, "Docs: "+src+"reference/query-language.mdx") {
			t.Errorf("query-telemetry links the query language: %s", x.Description)
		}
		if x.Name == "get-issue" && !strings.Contains(x.Description, "Docs: "+src+"guides/errors.mdx") {
			t.Errorf("get-issue links the guide on errors: %s", x.Description)
		}
	}
	if err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "mcp.docs_url", "", "test"); err != nil {
		t.Fatal(err)
	}
	if b.docsInstructions() != "" || b.docsLink("ql") != "" {
		t.Error("an empty mcp.docs_url turns the links off")
	}
}
