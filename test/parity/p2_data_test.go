package parity

import (
	"strings"
	"testing"
)

// Data area (OXU-641): database templates, quick add, explorer, pooling,
// extensions, the template gallery and Compose/.env import.

type tmplResource struct {
	Key       string            `json:"key"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind"`
	Image     string            `json:"image"`
	Variables map[string]string `json:"variables"`
	Mounts    []struct{ Volume, Path string }
	Meta      *struct {
		Engine     string   `json:"engine"`
		Connect    []string `json:"connect"`
		Extensions []struct{ Name, Title, Image string }
	} `json:"meta"`
}

type tmplPlan struct {
	TemplateID string         `json:"templateId"`
	Resources  []tmplResource `json:"resources"`
	Notes      []string       `json:"notes"`
}

func (pl tmplPlan) res(t *testing.T, key string) tmplResource {
	t.Helper()
	for _, r := range pl.Resources {
		if r.Key == key {
			return r
		}
	}
	t.Fatalf("the plan has no resource %q: %s", key, toJSON(pl.Resources))
	return tmplResource{}
}

type tmplDeployed struct {
	Plan      tmplPlan          `json:"plan"`
	IDs       map[string]string `json:"ids"`
	Connected []struct{ Name, Value string }
	Changeset changeset `json:"changeset"`
}

type templateInfo struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Category string `json:"category"`
	QuickAdd bool   `json:"quickAdd"`
	Inputs   []struct {
		Name    string   `json:"name"`
		Default string   `json:"default"`
		Options []string `json:"options"`
	} `json:"inputs"`
	Services []struct{ Key, Name, Kind, Image string } `json:"services"`
	Source   string                                    `json:"source"`
}

type databaseView struct {
	Engine     string `json:"engine"`
	Image      string `json:"image"`
	Version    string `json:"version"`
	Running    bool   `json:"running"`
	Explorer   bool   `json:"explorer"`
	Extensions bool   `json:"extensions"`
	Template   *struct {
		Extensions []struct{ Name, Title, Image string }
	} `json:"template"`
	Pooling *struct {
		Enabled         bool   `json:"enabled"`
		ResourceID      string `json:"resourceId"`
		Name            string `json:"name"`
		Mode            string `json:"mode"`
		MaxClientConn   int    `json:"maxClientConn"`
		DefaultPoolSize int    `json:"defaultPoolSize"`
	} `json:"pooling"`
	Connect []string `json:"connect"`
	Backup  *struct {
		Dump, Restore []string
	} `json:"backup"`
}

// deployTemplate stages a template (or Compose import) into p's draft.
func (p project) deployTemplate(t *testing.T, body map[string]any) tmplDeployed {
	t.Helper()
	var out tmplDeployed
	p.c.ok(t, "POST", p.envPath()+"/templates/deploy", body, &out)
	return out
}

// quickAdd stages a database template under name, applies and deploys it and
// waits for it to run. It returns the database's resource id.
func (p project) quickAdd(t *testing.T, tmpl, name string, values map[string]string) string {
	t.Helper()
	out := p.deployTemplate(t, map[string]any{"templateId": tmpl, "name": name, "values": values})
	id := out.IDs[tmpl]
	if id == "" {
		t.Fatalf("quick add %s staged no %q resource: ids %v", tmpl, tmpl, out.IDs)
	}
	p.apply(t, true, "parity: quick add "+tmpl)
	p.waitActive(t, id)
	return id
}

func database(t *testing.T, c *client, id string) databaseView {
	t.Helper()
	var v databaseView
	c.ok(t, "GET", "/v1/resources/"+id+"/database", nil, &v)
	return v
}

// fastExplorer makes the explorer give up quickly in p: on kild dev the
// databases are pretend workloads with nothing listening.
func (p project) fastExplorer(t *testing.T) {
	t.Helper()
	p.c.ok(t, "PUT", "/v1/config/project/db.explorer.connect_timeout?id="+p.ID, map[string]any{"value": 500}, nil)
}

// explorerAnswer asserts an explorer call either works or fails with an
// explanation (kild dev's fake containers run no real database).
func explorerAnswer(t *testing.T, c *client, method, path string, body any) {
	t.Helper()
	err := c.call(method, path, body, nil)
	if err == nil {
		return
	}
	e, ok := err.(*apiError)
	if !ok {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if e.Code == "" || len(e.Detail) < 20 || e.Status == 500 {
		t.Fatalf("%s %s: a failing explorer call must say what happened and how to fix it, got %d %s", method, path, e.Status, e.Raw)
	}
}

func TestDataTemplatesQuickAdd(t *testing.T) {
	c := item(t, "data.templates-quick-add")
	var gallery []templateInfo
	c.ok(t, "GET", "/v1/templates", nil, &gallery)
	quick := map[string]templateInfo{}
	seenOther := false
	for _, tp := range gallery {
		if tp.QuickAdd {
			if seenOther {
				t.Errorf("quick-add template %s comes after a non-quick-add one: quick-add databases come first", tp.ID)
			}
			quick[tp.ID] = tp
		} else {
			seenOther = true
		}
	}
	for _, want := range []string{"postgres", "mysql", "redis", "mongo"} {
		tp, ok := quick[want]
		if !ok {
			t.Errorf("no quick-add %s template in the gallery", want)
			continue
		}
		if len(tp.Inputs) == 0 || tp.Inputs[0].Name != "VERSION" || len(tp.Inputs[0].Options) < 2 {
			t.Errorf("quick-add %s offers no version choice: %+v", want, tp.Inputs)
		}
	}

	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", map[string]string{"VERSION": "16"})
	r := p.view(t).res(t, db)
	if r.Kind != "database" || r.Name != "db" {
		t.Fatalf("quick add made a %s named %q", r.Kind, r.Name)
	}
	if len(r.Volumes) != 1 || r.Volumes[0].MountPath != "/var/lib/postgresql/data" {
		t.Errorf("a quick-add Postgres keeps its data on a volume at /var/lib/postgresql/data, got %+v", r.Volumes)
	}
	if v := database(t, c, db); v.Engine != "postgres" || v.Image != "postgres:16" {
		t.Errorf("the chosen version is not deployed: engine %q image %q", v.Engine, v.Image)
	}
	vars, _ := p.resolved(t, db)
	u := vars["DATABASE_URL"].Value
	if !strings.HasPrefix(u, "postgresql://") || strings.Contains(u, "${{") || !strings.Contains(u, ":5432/") {
		t.Errorf("DATABASE_URL resolves to %q, want a complete postgresql:// URL", u)
	}
	if pw := vars["POSTGRES_PASSWORD"].Value; len(pw) < 16 || strings.Contains(pw, "secret(") {
		t.Errorf("POSTGRES_PASSWORD %q is not a generated secret", pw)
	}

	// Quick add with connectTo: the service gets the connection variable.
	web := p.live(t, "web", nil, nil)
	out := p.deployTemplate(t, map[string]any{"templateId": "redis", "name": "cache", "connectTo": web})
	if len(out.Connected) == 0 || out.Connected[0].Name != "REDIS_URL" {
		t.Fatalf("quick add redis with connectTo staged %+v on the service, want REDIS_URL", out.Connected)
	}
	p.apply(t, true, "parity: redis")
	p.waitActive(t, out.IDs["redis"])
	wv, _ := p.resolved(t, web)
	if got := wv["REDIS_URL"].Value; !strings.HasPrefix(got, "redis://") || strings.Contains(got, "${{") {
		t.Errorf("the connected service resolves REDIS_URL=%q", got)
	}
	found := false
	for _, w := range p.view(t).Wires {
		if (w.A == web && w.B == out.IDs["redis"]) || (w.B == web && w.A == out.IDs["redis"]) {
			found = true
		}
	}
	if !found {
		t.Error("connecting drew no wire between the service and the database")
	}
	c.fails(t, 404, "", "POST", p.envPath()+"/templates/deploy", map[string]any{"templateId": "no-such-template"})
}

func TestDataExplorer(t *testing.T) {
	c := item(t, "data.explorer")
	p := newProject(t, c)
	p.fastExplorer(t)
	db := p.quickAdd(t, "postgres", "db", nil)
	v := database(t, c, db)
	if !v.Explorer || !v.Running || v.Engine != "postgres" {
		t.Fatalf("a running Postgres should offer the explorer: %+v", v)
	}

	var cls struct {
		Write, Dangerous bool
		Reason           string
	}
	c.ok(t, "POST", "/v1/resources/"+db+"/database/classify", map[string]string{"query": "DROP TABLE users"}, &cls)
	if !cls.Write || !cls.Dangerous || cls.Reason == "" {
		t.Errorf("DROP TABLE classified as %+v, want a dangerous write with a reason", cls)
	}
	c.ok(t, "POST", "/v1/resources/"+db+"/database/classify", map[string]string{"query": "SELECT * FROM users"}, &cls)
	if cls.Write || cls.Dangerous {
		t.Errorf("SELECT classified as %+v, want a read", cls)
	}

	// Writes need confirming; dangerous ones the database's name.
	c.fails(t, 428, "", "POST", "/v1/resources/"+db+"/database/query", map[string]any{"query": "INSERT INTO t VALUES (1)", "write": true})
	pr := c.fails(t, 428, "confirmation_required", "POST", "/v1/resources/"+db+"/database/query", map[string]any{"query": "DROP TABLE users", "write": true, "confirm": "yes"})
	if !strings.Contains(pr.Detail, `"db"`) {
		t.Errorf("the confirmation error should name what to type: %q", pr.Detail)
	}

	// Browsing goes through the server, never the browser.
	explorerAnswer(t, c, "GET", "/v1/resources/"+db+"/database/objects", nil)
	explorerAnswer(t, c, "POST", "/v1/resources/"+db+"/database/query", map[string]any{"query": "SELECT 1"})
	explorerAnswer(t, c, "GET", "/v1/resources/"+db+"/database/browse?schema=public&name=users", nil)

	// Not running: the explorer says so.
	idle := p.deployTemplate(t, map[string]any{"templateId": "mysql", "name": "idle"}).IDs["mysql"]
	p.apply(t, false, "parity: mysql, not deployed")
	c.fails(t, 409, "database_not_running", "GET", "/v1/resources/"+idle+"/database/objects", nil)

	// Not a database: refused with an explanation.
	web := p.live(t, "web", nil, nil)
	c.fails(t, 422, "not_a_database", "GET", "/v1/resources/"+web+"/database/objects", nil)
}

func TestDataPooling(t *testing.T) {
	c := item(t, "data.pooling")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", nil)
	if v := database(t, c, db); v.Pooling == nil || v.Pooling.Enabled {
		t.Fatalf("a new Postgres has pooling %+v, want off", v.Pooling)
	}
	var on struct {
		Pooling struct {
			Enabled          bool
			ResourceID, Name string
			Mode             string
		}
		Changeset changeset
	}
	c.ok(t, "PUT", "/v1/resources/"+db+"/database/pooling", map[string]any{"enabled": true, "mode": "session"}, &on)
	if !on.Pooling.Enabled || on.Pooling.Name != "db-pooler" || on.Pooling.Mode != "session" || on.Pooling.ResourceID == "" {
		t.Fatalf("turning pooling on answered %+v", on.Pooling)
	}
	var urlChange *stagedChange
	created := false
	for i, ch := range on.Changeset.Changes {
		if ch.Op == "create" && ch.ResourceID == on.Pooling.ResourceID {
			created = true
		}
		if ch.ResourceID == db && ch.Path == "variables.DATABASE_URL" {
			urlChange = &on.Changeset.Changes[i]
		}
	}
	if !created || urlChange == nil {
		t.Fatalf("pooling should stage the pooler and repoint DATABASE_URL: %s", toJSON(on.Changeset.Changes))
	}
	if after := toJSON(urlChange.After); !strings.Contains(after, "db-pooler") || !strings.Contains(after, "6432") {
		t.Errorf("DATABASE_URL is staged as %s, want it through db-pooler:6432", after)
	}
	p.apply(t, true, "parity: pooling on")
	p.waitActive(t, on.Pooling.ResourceID)
	vars, _ := p.resolved(t, db)
	if !strings.Contains(vars["DATABASE_URL"].Value, ":6432/") || !strings.Contains(vars["DATABASE_UNPOOLED_URL"].Value, ":5432/") {
		t.Errorf("after deploying: DATABASE_URL=%q (want the pooler, :6432) DATABASE_UNPOOLED_URL=%q (want direct, :5432)",
			vars["DATABASE_URL"].Value, vars["DATABASE_UNPOOLED_URL"].Value)
	}
	if v := database(t, c, db); v.Pooling == nil || !v.Pooling.Enabled || v.Pooling.Mode != "session" {
		t.Errorf("the database view after deploying shows pooling %+v", v.Pooling)
	}

	// Off: the pooler goes and DATABASE_URL points back.
	c.ok(t, "PUT", "/v1/resources/"+db+"/database/pooling", map[string]any{"enabled": false}, nil)
	c.ok(t, "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": true, "message": "parity: pooling off", "confirmDestructive": true}, nil)
	if v := database(t, c, db); v.Pooling == nil || v.Pooling.Enabled {
		t.Errorf("pooling still on after turning it off: %+v", v.Pooling)
	}
	for _, r := range p.view(t).Resources {
		if r.ID == on.Pooling.ResourceID {
			t.Errorf("the pooler %s is still in the environment after turning pooling off", r.Name)
		}
	}
	vars, _ = p.resolved(t, db)
	if !strings.Contains(vars["DATABASE_URL"].Value, ":5432/") {
		t.Errorf("DATABASE_URL=%q after turning pooling off, want direct (:5432)", vars["DATABASE_URL"].Value)
	}

	redis := p.quickAdd(t, "redis", "cache", nil)
	c.fails(t, 422, "pooling_unsupported", "PUT", "/v1/resources/"+redis+"/database/pooling", map[string]any{"enabled": true})
}

func TestDataExtensions(t *testing.T) {
	c := item(t, "data.extensions")
	p := newProject(t, c)
	p.fastExplorer(t)
	db := p.quickAdd(t, "postgres", "db", nil)
	v := database(t, c, db)
	if !v.Extensions {
		t.Fatal("a Postgres database should offer the extensions panel")
	}
	known := map[string]string{}
	if v.Template != nil {
		for _, x := range v.Template.Extensions {
			known[x.Name] = x.Image
		}
	}
	for _, want := range []string{"vector", "postgis"} {
		if known[want] == "" {
			t.Errorf("the Postgres template knows no image with %s: %v", want, known)
		}
	}
	// Turning one off drops its objects: confirm with its name.
	c.fails(t, 428, "confirmation_required", "PUT", "/v1/resources/"+db+"/database/extensions/vector", map[string]any{"enabled": false})
	c.fails(t, 422, "", "PUT", "/v1/resources/"+db+"/database/extensions/Bad%20Name", map[string]any{"enabled": true})
	explorerAnswer(t, c, "GET", "/v1/resources/"+db+"/database/extensions", nil)

	redis := p.quickAdd(t, "redis", "cache", nil)
	if rv := database(t, c, redis); rv.Extensions || rv.Pooling != nil {
		t.Errorf("Redis offers Postgres-only panels: extensions %v pooling %+v", rv.Extensions, rv.Pooling)
	}
}

func TestDataTemplateGallery(t *testing.T) {
	c := item(t, "data.template-gallery")
	var gallery []templateInfo
	c.ok(t, "GET", "/v1/templates", nil, &gallery)
	multi := 0
	for _, tp := range gallery {
		if len(tp.Services) > 1 {
			multi++
		}
		if tp.Source != "" {
			t.Errorf("the gallery list carries %s's source; only GET /v1/templates/{id} should", tp.ID)
		}
	}
	if multi == 0 {
		t.Fatal("the gallery has no multi-service template")
	}
	var umami templateInfo
	c.ok(t, "GET", "/v1/templates/umami", nil, &umami)
	if !strings.Contains(umami.Source, "services:") {
		t.Errorf("GET /v1/templates/umami has no source: %q", umami.Source)
	}

	p := newProject(t, c)
	var plan tmplPlan
	c.ok(t, "POST", p.envPath()+"/templates/render", map[string]any{"templateId": "umami"}, &plan)
	if len(plan.Resources) < 2 {
		t.Fatalf("the umami preview stages %d resources", len(plan.Resources))
	}
	if n := len(p.view(t).Resources); n != 0 {
		t.Fatalf("previewing a template changed the environment (%d resources)", n)
	}
	out := p.deployTemplate(t, map[string]any{"templateId": "umami"})
	app, db := out.IDs["umami"], out.IDs["postgres"]
	if app == "" || db == "" {
		t.Fatalf("deploying umami staged ids %v, want umami and postgres", out.IDs)
	}
	p.apply(t, true, "parity: umami")
	p.waitActive(t, app)
	p.waitActive(t, db)
	wired := false
	for _, w := range p.view(t).Wires {
		if (w.A == app && w.B == db) || (w.A == db && w.B == app) {
			wired = true
		}
	}
	if !wired {
		t.Error("the template's services are not wired together")
	}
	vars, _ := p.resolved(t, app)
	if u := vars["DATABASE_URL"].Value; !strings.HasPrefix(u, "postgres") || strings.Contains(u, "${{") {
		t.Errorf("umami resolves DATABASE_URL=%q, want its Postgres's URL", u)
	}
	if s := vars["APP_SECRET"].Value; len(s) < 16 || strings.Contains(s, "secret(") {
		t.Errorf("umami's APP_SECRET %q is not generated", s)
	}
}

const parityCompose = `services:
  web:
    image: nginx:1.27
    ports: ["8080:80"]
    environment:
      GREETING: ${GREETING:-hi}
    env_file: [web.env]
    depends_on: [cache]
    volumes: ["static:/srv"]
  cache:
    image: redis:7
volumes:
  static: {}
`

func TestDataComposeImport(t *testing.T) {
	c := item(t, "data.compose-import")
	p := newProject(t, c)
	body := map[string]any{"source": parityCompose, "envFiles": map[string]string{".env": "GREETING=hello\n", "web.env": "TOKEN=abc\n"}}
	var plan tmplPlan
	c.ok(t, "POST", p.envPath()+"/templates/render", body, &plan)
	web := plan.res(t, "web")
	if web.Kind != "service" || web.Image != "nginx:1.27" {
		t.Errorf("web imports as %s %s", web.Kind, web.Image)
	}
	for k, want := range map[string]string{"GREETING": "hello", "TOKEN": "abc", "PORT": "80"} {
		if web.Variables[k] != want {
			t.Errorf("web's %s imports as %q, want %q (.env interpolation, env_file, ports)", k, web.Variables[k], want)
		}
	}
	if len(web.Mounts) != 1 || web.Mounts[0].Path != "/srv" {
		t.Errorf("web's named volume imports as %+v", web.Mounts)
	}
	if cache := plan.res(t, "cache"); cache.Kind != "database" || cache.Meta == nil || cache.Meta.Engine != "redis" || cache.Variables["REDIS_URL"] == "" {
		t.Errorf("redis:7 should import as a Redis database with REDIS_URL: %s", toJSON(cache))
	}
	if len(plan.Notes) == 0 {
		t.Error("the import explains nothing it changed (notes)")
	}

	out := p.deployTemplate(t, body)
	p.apply(t, true, "parity: compose import")
	wid := out.IDs["web"]
	p.waitActive(t, wid)
	p.waitActive(t, out.IDs["cache"])
	if r := p.view(t).res(t, wid); len(r.Volumes) != 1 || r.Volumes[0].MountPath != "/srv" {
		t.Errorf("web deployed with volumes %+v", r.Volumes)
	}

	// A .env file onto a service: new names added, existing ones kept unless overwrite.
	var imp struct{ Added, Updated, Skipped []string }
	c.ok(t, "POST", p.envPath()+"/variables/import", map[string]any{"resourceId": wid, "content": "# comment\nA=1\nexport B=\"two words\"\nGREETING=bye\n"}, &imp)
	if strings.Join(imp.Added, ",") != "A,B" || strings.Join(imp.Skipped, ",") != "GREETING" {
		t.Errorf(".env import: added %v skipped %v, want added [A B] skipped [GREETING]", imp.Added, imp.Skipped)
	}
	p.apply(t, false, "parity: .env")
	vars, _ := p.resolved(t, wid)
	if vars["A"].Value != "1" || vars["B"].Value != "two words" || vars["GREETING"].Value != "hello" {
		t.Errorf("after the .env import: A=%q B=%q GREETING=%q", vars["A"].Value, vars["B"].Value, vars["GREETING"].Value)
	}
	c.fails(t, 422, "template_invalid", "POST", p.envPath()+"/templates/render", map[string]any{"source": "services: [not, a, map"})
	c.fails(t, 422, "dotenv_empty", "POST", p.envPath()+"/variables/import", map[string]any{"resourceId": wid, "content": "# nothing\n"})
}
