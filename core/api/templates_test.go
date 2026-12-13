package api_test

import (
	"os"
	"strings"
	"testing"
)

type variable struct {
	Name, Value, Kind string
	Sealed            bool
}

// vars is a resource's own variables as the editor sees them: from the catalog,
// which reads your draft (resource-variables only knows deployed resources).
func (c *client) vars(envID, id string) map[string]variable {
	c.h.t.Helper()
	var cat struct {
		Resources []struct {
			ID   string
			Keys []variable
		}
	}
	c.ok("GET", "/v1/environments/"+envID+"/variables/catalog", nil, &cat)
	out := map[string]variable{}
	for _, r := range cat.Resources {
		for _, k := range r.Keys {
			if r.ID == id && k.Kind == "user" {
				out[k.Name] = k
			}
		}
	}
	return out
}

type stagedTemplate struct {
	Plan struct {
		TemplateID string
		Resources  []struct{ Key, Name, Kind string }
		Notes      []string
	}
	IDs       map[string]string
	Connected []struct{ Name, Value string }
}

func TestTemplateGallery(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var list []struct {
		ID, Title, Category, Source string
		QuickAdd                    bool
		Inputs                      []struct {
			Name, Default string
			Options       []string
		}
	}
	owner.ok("GET", "/v1/templates?quickAdd=true", nil, &list)
	if len(list) < 6 || list[0].ID != "postgres" {
		t.Fatalf("quick add: %+v", list)
	}
	for _, x := range list {
		if !x.QuickAdd || x.Category != "database" || x.Source != "" {
			t.Errorf("%s: %+v", x.ID, x)
		}
	}
	// Version options come from the config entry the input names.
	if in := list[0].Inputs[0]; in.Name != "VERSION" || in.Default != "17" || len(in.Options) < 2 {
		t.Errorf("postgres VERSION input: %+v", in)
	}
	owner.ok("PUT", "/v1/config/instance/ui.add.versions.postgres", map[string]any{"value": "18, 17"}, nil)
	owner.ok("GET", "/v1/templates?q=postgres%20relational", nil, &list)
	if len(list) != 1 || list[0].Inputs[0].Default != "18" {
		t.Errorf("search + setting-driven default: %+v", list)
	}
	var one struct{ ID, Source string }
	owner.ok("GET", "/v1/templates/n8n", nil, &one)
	if !strings.Contains(one.Source, "services:") {
		t.Errorf("get with source: %+v", one)
	}
	owner.fails(404, "not_found", "GET", "/v1/templates/nope", nil)
}

func TestPostgresTemplateWiredByOneEdge(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	web, _ := owner.stageService(p.Environment.ID, "web")

	// Preview changes nothing.
	var plan struct{ Resources []struct{ Name string } }
	owner.ok("POST", env+"/templates/render", map[string]any{"templateId": "postgres"}, &plan)
	if len(plan.Resources) != 2 || plan.Resources[0].Name != "Postgres" {
		t.Fatalf("render: %+v", plan)
	}

	var st stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "values": map[string]string{"VERSION": "16"},
		"position": map[string]float64{"x": 300, "y": 0}, "connectTo": web}, &st)
	pg := st.IDs["postgres"]
	if pg == "" || st.IDs["volume:data"] == "" {
		t.Fatalf("staged ids: %+v", st.IDs)
	}
	if len(st.Connected) != 1 || st.Connected[0].Name != "DATABASE_URL" || st.Connected[0].Value != "${{ Postgres.DATABASE_URL }}" {
		t.Fatalf("connected: %+v", st.Connected)
	}
	pv := owner.vars(p.Environment.ID, pg)
	if pw := pv["POSTGRES_PASSWORD"].Value; len(pw) != 32 || strings.Contains(pw, "secret") {
		t.Errorf("generated password: %q", pw)
	}
	if !strings.Contains(pv["DATABASE_URL"].Value, "${{ POSTGRES_PASSWORD }}") {
		t.Errorf("DATABASE_URL: %+v", pv["DATABASE_URL"])
	}
	if owner.vars(p.Environment.ID, web)["DATABASE_URL"].Value != "${{ Postgres.DATABASE_URL }}" {
		t.Errorf("web not connected: %+v", owner.vars(p.Environment.ID, web))
	}
	// The reference is the one edge on the canvas.
	var view struct {
		Resources []struct {
			ID      string
			Volumes []struct{ MountPath string }
		}
		Wires []struct{ A, B string }
	}
	owner.ok("GET", env+"/view", nil, &view)
	wired := false
	for _, w := range view.Wires {
		wired = wired || (w.A == web && w.B == pg) || (w.A == pg && w.B == web)
	}
	if !wired {
		t.Errorf("no wire between web and Postgres: %+v", view.Wires)
	}

	// A second connect to the same service is a no-op name-wise; a second Postgres gets a prefix.
	var st2 stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "name": "Orders DB", "connectTo": web}, &st2)
	if len(st2.Connected) != 1 || st2.Connected[0].Name != "ORDERS_DB_DATABASE_URL" {
		t.Errorf("second database connect: %+v", st2.Connected)
	}
	owner.fails(404, "not_found", "POST", env+"/connect", map[string]any{"from": pg, "to": "res_nope"})
	owner.fails(422, "nothing_to_connect", "POST", env+"/connect", map[string]any{"from": web, "to": pg})

	var applied struct {
		Deployments []struct{ ResourceID string }
	}
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, &applied)
	if len(applied.Deployments) < 3 {
		t.Errorf("deployments: %+v", applied.Deployments)
	}

	var db struct {
		Engine     string
		Explorer   bool
		Extensions bool
		Connect    []string
		Pooling    *struct {
			Enabled bool
			Mode    string
		}
		Backup *struct{ Dump []string }
	}
	owner.ok("GET", "/v1/resources/"+pg+"/database", nil, &db)
	if db.Engine != "postgres" || !db.Explorer || !db.Extensions || db.Pooling == nil || db.Pooling.Enabled || db.Pooling.Mode != "transaction" || db.Backup == nil || db.Connect[0] != "DATABASE_URL" {
		t.Errorf("database view: %+v", db)
	}
	owner.fails(422, "not_a_database", "GET", "/v1/resources/"+web+"/database/objects", nil)

	// Pooling on: a pooler appears and DATABASE_URL goes through it; off restores it.
	var pool struct {
		Pooling struct {
			Enabled    bool
			ResourceID string
			Name       string
			Mode       string
		}
	}
	owner.ok("PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": true, "mode": "session"}, &pool)
	if !pool.Pooling.Enabled || pool.Pooling.Name != "Postgres-pooler" || pool.Pooling.Mode != "session" {
		t.Fatalf("pooling on: %+v", pool)
	}
	pv = owner.vars(p.Environment.ID, pg)
	if !strings.Contains(pv["DATABASE_URL"].Value, "Postgres-pooler.KILD_PRIVATE_DOMAIN }}:6432") || strings.Contains(pv["DATABASE_UNPOOLED_URL"].Value, "pooler") {
		t.Errorf("pooled URLs: %+v %+v", pv["DATABASE_URL"], pv["DATABASE_UNPOOLED_URL"])
	}
	if owner.vars(p.Environment.ID, pool.Pooling.ResourceID)["DATABASE_URL"].Value != "${{ Postgres.DATABASE_UNPOOLED_URL }}" {
		t.Errorf("pooler upstream: %+v", owner.vars(p.Environment.ID, pool.Pooling.ResourceID))
	}
	owner.ok("PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": true, "mode": "transaction"}, &pool)
	if pool.Pooling.Mode != "transaction" {
		t.Errorf("retune: %+v", pool)
	}
	owner.fails(422, "", "PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": true, "mode": "wild"})
	owner.ok("PUT", "/v1/resources/"+pg+"/database/pooling", map[string]any{"enabled": false}, &pool)
	if pool.Pooling.Enabled || owner.vars(p.Environment.ID, pg)["DATABASE_URL"].Value != owner.vars(p.Environment.ID, pg)["DATABASE_UNPOOLED_URL"].Value {
		t.Errorf("pooling off: %+v %+v", pool, owner.vars(p.Environment.ID, pg))
	}

	// Explorer guards run before any connection.
	owner.fails(428, "confirmation_required", "POST", "/v1/resources/"+pg+"/database/query", map[string]any{"query": "insert into t values (1)", "write": true})
	pr := owner.fails(428, "confirmation_required", "POST", "/v1/resources/"+pg+"/database/query", map[string]any{"query": "drop table t", "write": true, "confirm": "yes"})
	if !strings.Contains(pr.Detail, `"Postgres"`) {
		t.Errorf("dangerous query must ask for the name: %s", pr.Detail)
	}
	owner.ok("PUT", "/v1/config/instance/db.explorer.allow_writes", map[string]any{"value": false}, nil)
	owner.fails(403, "db_writes_off", "POST", "/v1/resources/"+pg+"/database/query", map[string]any{"query": "insert into t values (1)", "write": true, "confirm": "yes"})
	var cls struct{ Write, Dangerous bool }
	owner.ok("POST", "/v1/resources/"+pg+"/database/classify", map[string]any{"query": "DELETE FROM users"}, &cls)
	if !cls.Write || !cls.Dangerous {
		t.Errorf("classify: %+v", cls)
	}
	owner.fails(428, "confirmation_required", "PUT", "/v1/resources/"+pg+"/database/extensions/vector", map[string]any{"enabled": false})
	owner.fails(422, "", "PUT", "/v1/resources/"+pg+"/database/extensions/Bad;Name", map[string]any{"enabled": true})
}

func TestComposeAndEnvImport(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	compose := "services:\n  api:\n    image: acme/api:${TAG:-1}\n    env_file: .env.api\n    environment:\n      DB_HOST: db\n    ports: [\"8080:8080\"]\n  db:\n    image: postgres:17\n  worker:\n    image: acme/worker\n"
	var st stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"source": compose, "skip": []string{"worker"},
		"envFiles": map[string]string{".env": "TAG=2", ".env.api": "SECRET=s3"}}, &st)
	if len(st.IDs) != 3 || st.IDs["worker"] != "" { // api, db, db's adopted volume
		t.Fatalf("compose import ids: %+v", st.IDs)
	}
	av := owner.vars(p.Environment.ID, st.IDs["api"])
	if av["DB_HOST"].Value != "${{ db.KILD_PRIVATE_DOMAIN }}" || av["SECRET"].Value != "s3" || av["PORT"].Value != "8080" {
		t.Errorf("api variables: %+v", av)
	}
	if owner.vars(p.Environment.ID, st.IDs["db"])["POSTGRES_PASSWORD"].Value == "" {
		t.Error("the imported postgres must get a generated password")
	}
	owner.fails(422, "template_invalid", "POST", env+"/templates/deploy", map[string]any{"source": "services: ["})
	owner.fails(422, "", "POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "source": compose})
	owner.fails(422, "", "POST", env+"/templates/deploy", map[string]any{})
	owner.ok("PUT", "/v1/config/instance/ui.add.compose_max_services", map[string]any{"value": 1}, nil)
	owner.fails(422, "too_many_services", "POST", env+"/templates/deploy", map[string]any{"source": compose})

	// .env import onto a resource: existing names are skipped unless overwrite.
	var imp struct{ Added, Updated, Skipped []string }
	owner.ok("POST", env+"/variables/import", map[string]any{"resourceId": st.IDs["api"], "content": "# x\nSECRET=new\nexport NEW_ONE=\"a b\"\nTOKEN=t", "sealed": []string{"TOKEN"}}, &imp)
	if strings.Join(imp.Added, ",") != "NEW_ONE,TOKEN" || strings.Join(imp.Skipped, ",") != "SECRET" {
		t.Errorf("import: %+v", imp)
	}
	av = owner.vars(p.Environment.ID, st.IDs["api"])
	if av["NEW_ONE"].Value != "a b" || !av["TOKEN"].Sealed || av["SECRET"].Value != "s3" {
		t.Errorf("after import: %+v", av)
	}
	owner.ok("POST", env+"/variables/import", map[string]any{"resourceId": st.IDs["api"], "content": "SECRET=new", "overwrite": true}, &imp)
	if strings.Join(imp.Updated, ",") != "SECRET" || owner.vars(p.Environment.ID, st.IDs["api"])["SECRET"].Value != "new" {
		t.Errorf("overwrite: %+v", imp)
	}
	owner.ok("POST", env+"/variables/import", map[string]any{"content": "SHARED_A=1"}, &imp) // shared
	if strings.Join(imp.Added, ",") != "SHARED_A" {
		t.Errorf("shared import: %+v", imp)
	}
	owner.fails(422, "dotenv_invalid", "POST", env+"/variables/import", map[string]any{"content": "A='open"})
	owner.fails(422, "dotenv_empty", "POST", env+"/variables/import", map[string]any{"content": "# nothing"})
}

func TestCoolifyAndDokployImport(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	read := func(name string) string {
		b, err := os.ReadFile("../templates/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	type planOut struct {
		Resources []struct {
			Key, Name string
			Variables map[string]string
			Files     []struct{ Path, Content string }
		}
		Notes []string
	}
	// Coolify is detected by its SERVICE_* variables.
	var cp planOut
	owner.ok("POST", env+"/templates/render", map[string]any{"source": read("coolify-analytics.yaml")}, &cp)
	if len(cp.Resources) < 3 || len(cp.Notes) == 0 || !strings.Contains(strings.Join(cp.Notes, "\n"), "exclude_from_hc") {
		t.Fatalf("coolify render: %+v", cp)
	}
	// Dokploy needs its template.toml; staging mounts its files.
	var st struct {
		IDs  map[string]string
		Plan planOut
	}
	owner.ok("POST", env+"/templates/deploy", map[string]any{"source": read("dokploy-compose.yml"), "dokployConfig": read("dokploy-template.toml")}, &st)
	var view struct {
		Resources []struct {
			ID    string
			Files []struct{ Path string }
		}
	}
	owner.ok("GET", env+"/view", nil, &view)
	found := false
	for _, r := range view.Resources {
		if r.ID == st.IDs["web"] && len(r.Files) == 1 && r.Files[0].Path == "/app/config.json" {
			found = true
		}
	}
	if !found {
		t.Errorf("web's file mount not staged: %+v", view.Resources)
	}
	owner.fails(422, "template_invalid", "POST", env+"/templates/render", map[string]any{"source": "services: {}", "format": "dokploy", "dokployConfig": "[broken"})
}
