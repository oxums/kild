package api_test

import (
	"os"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/store"
)

type hubEntry struct {
	ID, Title, Category, WorkspaceID string
	Private                          bool
	Services                         []struct{ Key, Name, Kind string }
	Broken                           *struct{ What, Why, Fix string }
}

type exported struct {
	Source   string
	Keys     map[string]string
	Warnings []struct{ Kind, Resource, Key, Detail string }
	Omitted  []struct{ Kind, Resource, Key, Detail string }
	Secrets  []struct{ Key, Name, Why, Choice, Input string }
}

// Every route: the hub, the workspace list, save, get, delete; the caps and the flag.
func TestTemplateHub(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	ws := "/v1/workspaces/" + p.Project.WorkspaceID + "/templates"

	var hub []hubEntry
	owner.ok("GET", "/v1/templates/hub", nil, &hub)
	if len(hub) < 80 || hub[0].ID != "postgres" || len(hub[0].Services) == 0 {
		t.Fatalf("hub: %d entries, first %+v", len(hub), hub[0])
	}

	src := "services:\n  web:\n    image: nginx:1\nx-kild:\n  version: 1\n  title: My web\n"
	var saved struct {
		ID, Title, Source string
		Private           bool
		Size              int
	}
	owner.ok("POST", ws, map[string]any{"source": src}, &saved)
	if saved.ID != "my-web" || !saved.Private || saved.Source != src || saved.Size != len(src) {
		t.Errorf("save: %+v", saved)
	}
	var again struct{ ID string }
	owner.ok("POST", ws, map[string]any{"source": src}, &again)
	if again.ID != "my-web-2" {
		t.Errorf("second save of the same title: %q", again.ID)
	}
	var one struct{ ID, Source string }
	owner.ok("GET", ws+"/my-web", nil, &one)
	if one.Source != src {
		t.Errorf("get: %+v", one)
	}
	var list struct {
		Templates []hubEntry
		Max       int
	}
	owner.ok("GET", ws, nil, &list)
	if len(list.Templates) != 2 || list.Max != 100 {
		t.Errorf("list: %+v", list)
	}
	owner.ok("GET", "/v1/templates/hub", nil, &hub)
	private := 0
	for _, e := range hub {
		if e.Private {
			private++
			if e.WorkspaceID != p.Project.WorkspaceID {
				t.Errorf("private entry: %+v", e)
			}
		}
	}
	if private != 2 {
		t.Errorf("hub lists %d private templates, want 2", private)
	}

	owner.fails(422, "template_invalid", "POST", ws, map[string]any{"source": "services: ["})
	setFlag(t, h, "templates.private.max_bytes", 1024)
	owner.fails(422, "template_too_big", "POST", ws, map[string]any{"source": src + "# " + strings.Repeat("x", 1100) + "\n"})
	setFlag(t, h, "templates.private.max", 2)
	owner.fails(409, "limit_reached", "POST", ws, map[string]any{"source": src})

	owner.ok("DELETE", ws+"/my-web-2", nil, nil)
	owner.fails(404, "not_found", "GET", ws+"/my-web-2", nil)
	owner.fails(404, "not_found", "DELETE", ws+"/my-web-2", nil)
	var a struct {
		Items []struct{ Action, TargetID string }
	}
	owner.ok("GET", "/v1/audit?action=template.private.", nil, &a)
	acts := map[string]int{}
	for _, x := range a.Items {
		acts[x.Action]++
	}
	if acts["template.private.created"] != 2 || acts["template.private.deleted"] != 1 {
		t.Errorf("audit: %+v", acts)
	}

	setFlag(t, h, "flags.templates", false)
	owner.fails(404, "feature_off", "GET", ws, nil)
	owner.fails(404, "feature_off", "POST", "/v1/environments/"+p.Environment.ID+"/template/export", map[string]any{"services": []string{"x"}})
	owner.ok("GET", "/v1/templates/hub", nil, &hub)
	for _, e := range hub {
		if e.Private {
			t.Fatalf("flag off still lists %s", e.ID)
		}
	}
}

// Edge case 13: a saved template whose id is a bundled one gets a my- prefix.
func TestPrivateIdClash(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	ws := "/v1/workspaces/" + p.Project.WorkspaceID + "/templates"
	var saved struct{ ID string }
	owner.ok("POST", ws, map[string]any{"slug": "postgres", "source": "services:\n  db:\n    image: postgres:17\n"}, &saved)
	if saved.ID != "my-postgres" {
		t.Errorf("id %q, want my-postgres", saved.ID)
	}
	var hub []hubEntry
	owner.ok("GET", "/v1/templates/hub", nil, &hub)
	ids := map[string]int{}
	for _, e := range hub {
		ids[e.ID]++
	}
	if ids["postgres"] != 1 || ids["my-postgres"] != 1 {
		t.Errorf("hub ids: postgres %d, my-postgres %d", ids["postgres"], ids["my-postgres"])
	}
}

// A saved template that no longer loads is listed broken, with what, why and fix.
func TestHubBrokenTemplate(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	rec := &store.Record{Kind: "template.private", ID: p.Project.WorkspaceID + ".old", Scope: "workspace", ScopeID: p.Project.WorkspaceID,
		Data: []byte(`{"id":"old","title":"Old","source":"services:\n  web:\n    image: nginx\n    x-kild:\n      config:\n        nope: 1\n"}`)}
	if err := h.st.PutRecord(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	var hub []hubEntry
	owner.ok("GET", "/v1/templates/hub", nil, &hub)
	for _, e := range hub {
		if e.ID == "old" {
			if e.Broken == nil || e.Broken.What == "" || e.Broken.Why == "" || !strings.Contains(e.Broken.Fix, "View source") {
				t.Errorf("broken entry: %+v", e.Broken)
			}
			return
		}
	}
	t.Errorf("broken template not listed: %+v", hub)
}

// Exit check: export an environment, deploy the file into an empty one, compare.
func TestExportDeployRoundTrip(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	web, _ := owner.stageService(p.Environment.ID, "web")
	var st stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "connectTo": web}, &st)
	pg := st.IDs["postgres"]
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"sealedVariables": map[string]any{"API_TOKEN": "tok_abc"}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)

	owner.fails(422, "empty_selection", "POST", env+"/template/export", map[string]any{"services": []string{}})
	var x exported
	owner.ok("POST", env+"/template/export", map[string]any{"services": []string{web, pg}, "title": "Shop"}, &x)
	pw := owner.vars(p.Environment.ID, pg)["POSTGRES_PASSWORD"].Value
	if pw == "" || strings.Contains(x.Source, pw) || strings.Contains(x.Source, "tok_abc") {
		t.Fatalf("a secret is in the file:\n%s", x.Source)
	}
	if !strings.Contains(x.Source, "${{ postgres.DATABASE_URL }}") {
		t.Errorf("the reference didn't travel:\n%s", x.Source)
	}
	var input string
	for _, s := range x.Secrets {
		if s.Name == "API_TOKEN" {
			input = s.Input
		}
	}
	if input == "" {
		t.Fatalf("API_TOKEN isn't an input: %+v", x.Secrets)
	}

	p2 := owner.project("copy")
	env2 := "/v1/environments/" + p2.Environment.ID
	var st2 stagedTemplate
	owner.ok("POST", env2+"/templates/deploy", map[string]any{"source": x.Source, "values": map[string]string{input: "tok_new"}}, &st2)
	web2, pg2 := st2.IDs["web"], st2.IDs["postgres"]
	if web2 == "" || pg2 == "" {
		t.Fatalf("deployed ids: %+v", st2.IDs)
	}
	v2 := owner.vars(p2.Environment.ID, web2)
	if v2["DATABASE_URL"].Value != "${{ Postgres.DATABASE_URL }}" || v2["API_TOKEN"].Value == "tok_abc" {
		t.Errorf("web after the round trip: %+v", v2)
	}
	pw2 := owner.vars(p2.Environment.ID, pg2)["POSTGRES_PASSWORD"].Value
	if len(pw2) != 32 || pw2 == pw {
		t.Errorf("the copy's password must be new: %q", pw2)
	}
	var view struct {
		Resources []struct {
			Name, Kind string
			Volumes    []struct{ MountPath string }
		}
	}
	owner.ok("GET", env2+"/view", nil, &view)
	kinds := map[string]string{}
	mounts := 0
	for _, r := range view.Resources {
		kinds[r.Name] = r.Kind
		mounts += len(r.Volumes)
	}
	if kinds["web"] != "service" || kinds["Postgres"] != "database" || mounts != 1 {
		t.Errorf("copy: %+v", view.Resources)
	}
	var a struct{ Items []struct{ Action string } }
	owner.ok("GET", "/v1/audit?action=template.exported", nil, &a)
	if len(a.Items) != 0 {
		t.Errorf("an export without kept secrets is not audited: %+v", a.Items)
	}
}

// Adding a file whose id is taken: refuse says so, replace changes the one
// there (also at the cap), and nothing else is touched.
func TestPrivateTemplateReplace(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	ws := "/v1/workspaces/" + p.Project.WorkspaceID + "/templates"
	src := func(image, title string) string {
		return "services:\n  web:\n    image: " + image + "\nx-kild:\n  id: shop\n  title: " + title + "\n"
	}
	type tpl struct{ ID, Title, Source string }
	var a tpl
	owner.ok("POST", ws, map[string]any{"source": src("nginx:1", "Shop"), "title": "Our shop", "onTaken": "refuse"}, &a)
	if a.ID != "shop" || a.Title != "Our shop" {
		t.Fatalf("a free id: %+v", a)
	}
	owner.fails(409, "template_exists", "POST", ws, map[string]any{"source": src("nginx:2", "Shop"), "onTaken": "refuse"})
	// Compose files of two projects: both start with "web", and neither is the other.
	plain := map[string]any{"source": "services:\n  web:\n    image: nginx\n", "onTaken": "refuse"}
	for _, want := range []string{"web", "web-2"} {
		owner.ok("POST", ws, plain, &a)
		if a.ID != want {
			t.Errorf("a file without a name: %q, want %q", a.ID, want)
		}
		defer owner.ok("DELETE", ws+"/"+want, nil, nil)
	}
	setFlag(t, h, "templates.private.max", 1)
	owner.ok("POST", ws, map[string]any{"source": src("nginx:2", "Shop"), "onTaken": "replace"}, &a)
	if a.ID != "shop" || a.Title != "Our shop" || !strings.Contains(a.Source, "nginx:2") {
		t.Errorf("replace keeps the id and the given title: %+v", a)
	}
	owner.ok("POST", ws, map[string]any{"source": src("nginx:3", "Store"), "onTaken": "replace"}, &a)
	if a.Title != "Store" {
		t.Errorf("a new title in the file: %+v", a)
	}
	owner.fails(422, "template_invalid", "POST", ws, map[string]any{"source": "x: 1", "slug": "shop", "onTaken": "replace"})
	var list struct{ Templates []tpl }
	owner.ok("GET", ws, nil, &list)
	if len(list.Templates) != 3 || list.Templates[0].Title != "Store" && list.Templates[2].Title != "Store" {
		t.Errorf("list: %+v", list)
	}
}

// A raw Coolify template is kept as it is: deploying it converts it.
func TestPrivateTemplateCoolify(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	src, err := os.ReadFile("../templates/testdata/coolify-analytics.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		ID, Source string
		Broken     *struct{ Why string }
	}
	owner.ok("POST", "/v1/workspaces/"+p.Project.WorkspaceID+"/templates", map[string]any{"source": string(src)}, &a)
	if a.ID != "analytics" || a.Source != string(src) || a.Broken != nil {
		t.Errorf("saved: id %q, broken %+v", a.ID, a.Broken)
	}
}

// Where templates can be kept: the caller's own workspaces, with the right to save there.
func TestTemplateWorkspaces(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	viewer := h.user(owner, "vera@example.com", "user")
	id := p.Project.WorkspaceID
	of := func(c *client) (n int, edit, found bool) {
		var out struct {
			Workspaces []struct {
				ID, Name string
				CanEdit  bool
				MaxBytes int
			}
		}
		c.ok("GET", "/v1/templates/workspaces", nil, &out)
		for _, w := range out.Workspaces {
			if w.ID == id {
				edit, found = w.CanEdit, w.Name != "" && w.MaxBytes == 256<<10
			}
		}
		return len(out.Workspaces), edit, found
	}
	if _, edit, found := of(owner); !edit || !found {
		t.Errorf("owner: edit %v, found %v", edit, found)
	}
	before, _, found := of(viewer)
	if found {
		t.Error("a workspace of others is listed")
	}
	members := "/v1/workspaces/" + id + "/members/" + memberID(t, owner, "vera@example.com")
	owner.ok("PUT", members, map[string]any{"role": "viewer"}, nil)
	if n, edit, found := of(viewer); n != before+1 || edit || !found {
		t.Errorf("viewer: %d workspaces, edit %v, found %v", n, edit, found)
	}
	viewer.fails(403, "forbidden", "POST", "/v1/workspaces/"+id+"/templates", map[string]any{"source": "services:\n  web:\n    image: nginx\n"})
	owner.ok("PUT", members, map[string]any{"role": "member"}, nil)
	if _, edit, _ := of(viewer); !edit {
		t.Error("a member may save templates")
	}
}
