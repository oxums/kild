package imports

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

// render checks the result is a template Kild can load and render.
func render(t *testing.T, r *Result) *templates.Plan {
	t.Helper()
	c, err := templates.NewCatalog(bundled.FS)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := templates.Load([]byte(r.Source), "import")
	if err != nil {
		t.Fatalf("load: %v\n%s", err, r.Source)
	}
	p, err := templates.Render(tpl, templates.RenderInput{EnvFiles: r.EnvFiles, Adopt: c.Adopt, VolumeSize: 1 << 30})
	if err != nil {
		t.Fatalf("render: %v\n%s", err, r.Source)
	}
	return p
}

func res(p *templates.Plan, key string) *templates.Resource {
	for i := range p.Resources {
		if p.Resources[i].Key == key {
			return &p.Resources[i]
		}
	}
	return nil
}

func unmapped(r *Result, prefix string) bool {
	for _, u := range r.Unmapped {
		if strings.HasPrefix(u.Item, prefix) && u.Why != "" {
			return true
		}
	}
	return false
}

func TestRailwayAPI(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization")+"|"+r.Header.Get("Project-Access-Token"))
		if r.Header.Get("Project-Access-Token") != "tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var q struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(body, &q)
		switch {
		case strings.Contains(q.Query, "volumes"):
			_, _ = io.WriteString(w, `{"data":{"project":{"volumes":{"edges":[{"node":{"name":"api-data","volumeInstances":{"edges":[{"node":{"mountPath":"/data","serviceId":"s1","environmentId":"e1"}}]}}}]}}}}`)
		case strings.Contains(q.Query, "services"):
			_, _ = io.WriteString(w, `{"data":{"project":{"name":"shop","services":{"edges":[{"node":{"id":"s1","name":"API"}},{"node":{"id":"s2","name":"Postgres"}}]},"environments":{"edges":[{"node":{"id":"e1","name":"production"}}]}}}}`)
		case strings.Contains(q.Query, "unrendered"):
			_, _ = io.WriteString(w, `{"errors":[{"message":"Unknown argument \"unrendered\""}]}`) // the fallback path
		case q.Variables["s"] == "s1":
			_, _ = io.WriteString(w, `{"data":{"serviceInstance":{"source":{"repo":"acme/api"},"rootDirectory":"/server","startCommand":"node dist/main.js","healthcheckPath":"/health","numReplicas":2},
				"variables":{"DATABASE_URL":"${{ Postgres.DATABASE_URL }}","SELF":"https://${{ RAILWAY_PUBLIC_DOMAIN }}","RAILWAY_ENVIRONMENT":"production","PRICE":"$5"},
				"domains":{"serviceDomains":[{"domain":"api.up.railway.app","targetPort":3000}],"customDomains":[{"domain":"api.acme.com"}]}}}`)
		default:
			_, _ = io.WriteString(w, `{"data":{"serviceInstance":{"source":{"image":"ghcr.io/railwayapp-templates/postgres-ssl:16"}},"variables":{"POSTGRES_PASSWORD":"x"},"domains":{"serviceDomains":[],"customDomains":[]}}}`)
		}
	}))
	defer srv.Close()
	c := &RailwayClient{URL: srv.URL, Token: "tok", HC: srv.Client()}
	p, skipped, err := c.Fetch(context.Background(), "proj", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 0 || !strings.HasPrefix(auth[0], "Bearer tok|") {
		t.Fatalf("skipped %v, auth %v", skipped, auth)
	}
	r, err := FromRailway(p)
	if err != nil {
		t.Fatal(err)
	}
	plan := render(t, r)
	api, db := res(plan, "api"), res(plan, "postgres")
	if api == nil || db == nil {
		t.Fatalf("plan %+v\n%s", plan, r.Source)
	}
	if api.Git == nil || !strings.Contains(r.Source, "https://github.com/acme/api.git#:server") {
		t.Fatalf("git source: %+v\n%s", api.Git, r.Source)
	}
	if api.Variables["DATABASE_URL"] != "${{ "+db.Name+".DATABASE_URL }}" {
		t.Fatalf("DATABASE_URL = %q", api.Variables["DATABASE_URL"])
	}
	if api.Variables["SELF"] != "https://${{ KILD_PUBLIC_DOMAIN }}" || api.Variables["PRICE"] != "$5" {
		t.Fatalf("vars %v", api.Variables)
	}
	if _, ok := api.Variables["RAILWAY_ENVIRONMENT"]; ok {
		t.Fatal("RAILWAY_* kept")
	}
	if r.Config["api"]["healthcheckPath"] != "/health" || len(api.Domains) != 1 || api.Domains[0].Port != 3000 || len(api.Mounts) != 1 {
		t.Fatalf("config %v domains %v mounts %v", r.Config, api.Domains, api.Mounts)
	}
	if !unmapped(r, "API: domain api.acme.com") || !unmapped(r, "Postgres: data") || !unmapped(r, "API: volume") {
		t.Fatalf("report %+v", r.Unmapped)
	}
}

func TestRailwayBadToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"errors":[{"message":"Not Authorized"}]}`)
	}))
	defer srv.Close()
	_, _, err := (&RailwayClient{URL: srv.URL, Token: "x", HC: srv.Client()}).Fetch(context.Background(), "p", "")
	if err == nil || !strings.Contains(err.Error(), "railway.com/account/tokens") {
		t.Fatalf("err = %v", err)
	}
}

func TestRailwayConfig(t *testing.T) {
	var rc RailwayConfig
	if err := json.Unmarshal([]byte(`{"build":{"buildCommand":"npm run build"},"deploy":{"startCommand":"npm start","preDeployCommand":["npm run migrate"],"cronSchedule":"0 3 * * *"}}`), &rc); err != nil {
		t.Fatal(err)
	}
	s := rc.Service("worker", "acme/worker")
	r, err := FromRailway(&RailwayProject{Services: []RailwayService{s}})
	if err != nil {
		t.Fatal(err)
	}
	render(t, r)
	if r.Config["worker"]["preDeployCommand"] != "npm run migrate" || r.Config["worker"]["cronSchedule"] != "0 3 * * *" || !unmapped(r, "worker: build command") {
		t.Fatalf("%+v", r)
	}
}

func TestHeroku(t *testing.T) {
	r, err := FromHeroku(HerokuInput{
		AppJSON: `{"name":"blog","repository":"https://github.com/acme/blog","env":{"SECRET_KEY_BASE":{"generator":"secret"},"S3_BUCKET":{"required":true},"LANG":"en_US.UTF-8"},
			"addons":["heroku-postgresql:essential-0",{"plan":"heroku-redis:mini"},"papertrail"],"formation":{"web":{"quantity":2}},"scripts":{"postdeploy":"bin/rails db:seed"},"buildpacks":[{"url":"heroku/ruby"}]}`,
		Procfile:   "web: bundle exec puma -C config/puma.rb\nworker: bundle exec sidekiq\nrelease: bin/rails db:migrate\n",
		ConfigVars: `{"S3_BUCKET":"media","DATABASE_URL":"postgres://heroku"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := render(t, r)
	web, worker := res(plan, "web"), res(plan, "worker")
	if web == nil || worker == nil || res(plan, "postgres") == nil || res(plan, "redis") == nil {
		t.Fatalf("plan keys: %+v\n%s", plan.Resources, r.Source)
	}
	if web.Config["startCommand"] == nil || len(web.Domains) != 1 || len(worker.Domains) != 0 || web.Config["replicas"] != 2 {
		t.Fatalf("web %+v worker %+v", web, worker)
	}
	if r.Config["web"]["preDeployCommand"] != "bin/rails db:migrate" {
		t.Fatalf("release: %v", r.Config)
	}
	if web.Variables["S3_BUCKET"] != "media" || !strings.Contains(web.Variables["DATABASE_URL"], "DATABASE_URL") || strings.Contains(web.Variables["DATABASE_URL"], "heroku") {
		t.Fatalf("vars %v", web.Variables)
	}
	if web.Variables["SECRET_KEY_BASE"] != "${{ secret(64) }}" { // generated when staged
		t.Fatalf("secret: %q", web.Variables["SECRET_KEY_BASE"])
	}
	if unmapped(r, "env S3_BUCKET") || !unmapped(r, "add-on papertrail") || !unmapped(r, "script postdeploy") {
		t.Fatalf("report %+v", r.Unmapped)
	}
}

func TestHerokuShellVarsAndBadProcfile(t *testing.T) {
	v, err := parseConfigVars("=== blog Config Vars\nexport A='x y'\nB=\"1\"\nC: z")
	if err != nil || v["A"] != "x y" || v["B"] != "1" || v["C"] != "z" {
		t.Fatalf("%v %v", v, err)
	}
	if _, err := FromHeroku(HerokuInput{Procfile: "just a command"}); err == nil {
		t.Fatal("bad Procfile accepted")
	}
}

func TestCapRoverDefinition(t *testing.T) {
	r, err := FromCapRover(CapRoverInput{Definition: `{"schemaVersion":2,"dockerfileLines":["FROM nginx:1","RUN echo $HOME"]}`, AppName: "site"})
	if err != nil {
		t.Fatal(err)
	}
	p := render(t, r)
	if s := res(p, "site"); s == nil || s.Config["dockerfileInline"] != "FROM nginx:1\nRUN echo $HOME\n" || s.Domains[0].Port != 80 {
		t.Fatalf("%+v\n%s", p.Resources, r.Source)
	}
	if _, err := FromCapRover(CapRoverInput{Definition: `{"schemaVersion":1}`}); err == nil {
		t.Fatal("schema 1 accepted")
	}
}

func TestCapRoverOneClick(t *testing.T) {
	r, err := FromCapRover(CapRoverInput{AppName: "wiki", Definition: `
captainVersion: 4
services:
  $$cap_appname-db:
    image: postgres:16
    volumes: ["$$cap_appname-db-data:/var/lib/postgresql/data"]
    environment:
      POSTGRES_PASSWORD: $$cap_db_pass
    caproverExtra: { notExposeAsWebApp: 'true' }
  $$cap_appname:
    image: requarks/wiki:$$cap_version
    environment:
      DB_HOST: srv-captain--$$cap_appname-db
      DB_PASS: $$cap_db_pass
    volumes: ["/var/run/docker.sock:/var/run/docker.sock"]
    caproverExtra: { containerHttpPort: '3000' }
caproverOneClickApp:
  variables:
    - { id: $$cap_version, defaultValue: '2' }
    - { id: $$cap_db_pass, defaultValue: $$cap_gen_random_hex(16) }
    - { id: $$cap_admin_email, label: Admin email }
  instructions: { end: "Open $$cap_appname and sign in." }
`})
	if err != nil {
		t.Fatal(err)
	}
	p := render(t, r)
	app, db := res(p, "wiki"), res(p, "wiki-db")
	if app == nil || db == nil {
		t.Fatalf("%+v\n%s", p.Resources, r.Source)
	}
	if app.Image != "requarks/wiki:2" || app.Domains[0].Port != 3000 || len(db.Domains) != 0 {
		t.Fatalf("app %+v db %+v", app, db)
	}
	pass := app.Variables["DB_PASS"]
	if len(pass) != 16 || db.Variables["POSTGRES_PASSWORD"] != pass {
		t.Fatalf("shared password: %q vs %q", pass, db.Variables["POSTGRES_PASSWORD"])
	}
	if !strings.Contains(app.Variables["DB_HOST"], "KILD_PRIVATE_DOMAIN") {
		t.Fatalf("DB_HOST = %q", app.Variables["DB_HOST"])
	}
	if !unmapped(r, "variable $$cap_admin_email") || !unmapped(r, "wiki: host path") {
		t.Fatalf("report %+v", r.Unmapped)
	}
}
