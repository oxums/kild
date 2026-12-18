package templates_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

func lookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestInterpolate(t *testing.T) {
	env := map[string]string{"A": "1", "EMPTY": "", "NAME": "pg"}
	for in, want := range map[string]string{
		"$A":                 "1",
		"${A}":               "1",
		"x${A}y":             "x1y",
		"${MISSING:-def}":    "def",
		"${EMPTY:-def}":      "def",
		"${EMPTY-def}":       "",
		"${A:+alt}":          "alt",
		"${MISSING:+alt}":    "",
		"${MISSING:-${A}}":   "1",
		"$$A":                "$A",
		"${{ secret(32) }}":  "${{ secret(32) }}",
		"${{ ${NAME}.URL }}": "${{ pg.URL }}",
		"pre ${{ X }} ${A}":  "pre ${{ X }} 1",
		"cost: 5$":           "cost: 5$",
		"${{ unclosed":       "${{ unclosed",
	} {
		got, err := templates.Interpolate(in, lookup(env))
		if err != nil || got != want {
			t.Errorf("Interpolate(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"${MISSING:?set it}", "${MISSING?}", "${A", "${1A}", "${A%x}"} {
		if _, err := templates.Interpolate(in, lookup(env)); err == nil {
			t.Errorf("Interpolate(%q): want an error", in)
		}
	}
}

func TestParseDotenv(t *testing.T) {
	src := "\uFEFF# comment\n\nexport A=1\nB = two words # trailing\nC='single $A'\nD=\"line1\\nline2 $A\"\nE=\"multi\nline\"\nA=override\nF=${A}x\nBARE\n"
	vs, err := templates.ParseDotenv(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var order []string
	for _, v := range vs {
		got[v.Name] = v.Value
		order = append(order, v.Name)
	}
	want := map[string]string{"A": "override", "B": "two words", "C": "single $A", "D": "line1\nline2 1", "E": "multi\nline", "F": "overridex"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if !slices.Equal(order, []string{"A", "B", "C", "D", "E", "F"}) {
		t.Errorf("order %v", order)
	}
	for _, bad := range []string{"1A=x", "A='open", "A=\"open\n", "not a line"} {
		if _, err := templates.ParseDotenv(bad, nil); err == nil {
			t.Errorf("ParseDotenv(%q): want an error", bad)
		}
	}
}

func catalog(t *testing.T) *templates.Catalog {
	t.Helper()
	c, err := templates.NewCatalog(bundled.FS)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBundledTemplatesLoadAndRender(t *testing.T) {
	c := catalog(t)
	for _, id := range []string{"postgres", "mysql", "mariadb", "redis", "valkey", "mongo", "dragonfly", "couchdb", "scylladb", "qdrant"} {
		tp := c.Get(id)
		if tp == nil || !tp.QuickAdd || tp.Category != "database" {
			t.Fatalf("%s: missing or not a quick-add database: %+v", id, tp)
		}
	}
	// Cal.com's postgres has no icon of its own: the gallery shows the bundled PostgreSQL one.
	for _, si := range c.Get("calcom").Services {
		if si.Key == "postgres" && si.Icon.Value != "postgresql" {
			t.Errorf("calcom postgres icon: %+v", si.Icon)
		}
	}
	// The app gallery (Typebot, LibreChat…): each is bundled; the loop below renders it.
	for _, id := range []string{"typebot", "librechat", "instatic", "itsaplan", "twenty", "cap", "nocodb", "odoo", "calcom", "spacetimedb", "imagor", "pocketbase", "strapi",
		"wordpress", "gitea", "forgejo", "gitlab", "code-server", "grafana", "mediawiki", "metube", "searxng", "privatebin",
		"meilisearch", "rabbitmq", "elasticsearch", "github-runner", "livekit", "zero", "convex", "hermes-agent", "lobechat",
		"supabase", "appwrite",
		"immich", "excalidraw", "gotify", "wastebin", "yourls", "posthog", "gotenberg", "convertx", "glance", "gogs",
		"penpot", "open-webui", "rustfs", "copyparty", "send", "affine", "jellyfin", "kener", "sftpgo", "archivebox",
		"medusa", "plausible", "activepieces", "neko", "rsshub", "windmill", "logto", "fluxer", "worldmonitor", "kasmvnc"} {
		if c.Get(id) == nil {
			t.Errorf("%s: not in the bundled gallery", id)
		}
	}
	for _, tp := range c.List() {
		values := map[string]string{"UPSTREAM": "Postgres", "DATABASE": "Postgres", "EULA": "true",
			"ADMIN_EMAIL": "admin@example.com", "SUPERUSER_EMAIL": "admin@example.com", "SMTP_HOST": "smtp.example.com", "SMTP_USER": "kild", "SMTP_PASSWORD": "pw", "SMTP_FROM": "kild@example.com", "REPO": "https://github.com/example/strapi-app.git",
			"RUNNER_URL": "https://github.com/example/app", "RUNNER_TOKEN": "AABBCC"}
		p, err := templates.Render(tp, templates.RenderInput{Values: values, Adopt: c.Adopt, VolumeSize: 5 << 30})
		if err != nil {
			t.Errorf("%s: %v", tp.ID, err)
			continue
		}
		if len(p.Resources) == 0 {
			t.Errorf("%s: no resources", tp.ID)
		}
		if tp.ID == "pocketbase" && (p.Resources[0].Variables["PB_SUPERUSER_EMAIL"] != "admin@example.com" || p.Resources[0].Variables["PB_SUPERUSER_PASSWORD"] == "") {
			t.Errorf("pocketbase: superuser variables %v", p.Resources[0].Variables)
		}
		for _, r := range p.Resources {
			for k, v := range r.Variables {
				if strings.Contains(v, "${") && !strings.Contains(v, "${{") {
					t.Errorf("%s: %s.%s = %q still has a Compose variable", tp.ID, r.Name, k, v)
				}
			}
		}
	}
}

// A database without an explorer engine is adopted by its image too: Appwrite's bare ClickHouse gets
// the bundled one's password, exports and data volume; Plausible's, which declares itself, is kept.
func TestAdoptsEngineLessDatabase(t *testing.T) {
	c := catalog(t)
	find := func(id, key string) templates.Resource {
		p, err := templates.Render(c.Get(id), templates.RenderInput{Adopt: c.Adopt})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Resources {
			if r.Key == key {
				return r
			}
		}
		t.Fatalf("%s: no %s in the plan", id, key)
		return templates.Resource{}
	}
	if r := find("appwrite", "clickhouse"); r.Kind != domain.KindDatabase || r.Variables["CLICKHOUSE_PASSWORD"] == "" || r.Variables["CLICKHOUSE_USER"] != "appwrite" || len(r.Mounts) == 0 {
		t.Errorf("appwrite clickhouse not adopted: %+v", r)
	}
	if r := find("plausible", "clickhouse"); r.Variables["CLICKHOUSE_USER"] != "plausible" || r.Variables["LOGS_XML"] == "" {
		t.Errorf("plausible clickhouse changed: %+v", r.Variables)
	}
}

// Forgejo's database choice: each renders with only its database and points
// Forgejo at it.
func TestRenderForgejoDatabases(t *testing.T) {
	tp := catalog(t).Get("forgejo")
	for db, want := range map[string]string{"postgres": "postgres", "mysql": "mysql", "mariadb": "mysql"} {
		p, err := templates.Render(tp, templates.RenderInput{Values: map[string]string{"DB": db}})
		if err != nil {
			t.Fatalf("%s: %v", db, err)
		}
		var keys []string
		for _, r := range p.Resources {
			if r.Kind != domain.KindVolume {
				keys = append(keys, r.Key)
			}
			if r.Key == "forgejo" && (r.Variables["FORGEJO__database__DB_TYPE"] != want || !strings.Contains(r.Variables["FORGEJO__database__HOST"], db+".KILD_PRIVATE_DOMAIN")) {
				t.Errorf("%s: forgejo database variables %v", db, r.Variables)
			}
		}
		if !slices.Contains(keys, db) || len(keys) != 2 {
			t.Errorf("%s: services %v", db, keys)
		}
	}
}

// The CouchDB, Dragonfly, ScyllaDB and Qdrant databases: private only, their
// start commands keep the shell's variables, and the explorer engine is set
// where Kild has one.
func TestRenderNewDatabases(t *testing.T) {
	c := catalog(t)
	for id, want := range map[string]struct {
		key, engine, mount, connect, cmdHas string
	}{
		"couchdb":   {"couchdb", "couchdb", "/opt/couchdb/data", "COUCHDB_URL", `"$COUCHDB_UUID"`},
		"dragonfly": {"dragonfly", "redis", "/data", "REDIS_URL", `--requirepass "$REDIS_PASSWORD"`},
		"scylladb":  {"scylladb", "", "/var/lib/scylla", "SCYLLA_HOST", `PASSWORD = '$SCYLLA_PASSWORD'`},
		"qdrant":    {"qdrant", "qdrant", "/qdrant/storage", "QDRANT_URL", ""},
	} {
		p, err := templates.Render(c.Get(id), templates.RenderInput{VolumeSize: 1 << 30})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		r := find(p, want.key)
		if r == nil || r.Kind != domain.KindDatabase || r.Meta == nil || r.Meta.Engine != want.engine || len(r.Meta.Connect) == 0 || r.Meta.Connect[0] != want.connect {
			t.Fatalf("%s: %+v", id, r)
		}
		if len(r.Domains) > 0 {
			t.Errorf("%s: a database gets no public domain, got %+v", id, r.Domains)
		}
		if len(r.Mounts) != 1 || r.Mounts[0].Path != want.mount {
			t.Errorf("%s: mounts %+v", id, r.Mounts)
		}
		if cmd, _ := r.Config["startCommand"].(string); !strings.Contains(cmd, want.cmdHas) || strings.Contains(cmd, "$$") {
			t.Errorf("%s: start command %q should contain %q with single $", id, cmd, want.cmdHas)
		}
		if !strings.Contains(r.Image, ":") || strings.HasSuffix(r.Image, ":") {
			t.Errorf("%s: image %q has no version", id, r.Image)
		}
	}
}

func find(p *templates.Plan, key string) *templates.Resource {
	for i := range p.Resources {
		if p.Resources[i].Key == key {
			return &p.Resources[i]
		}
	}
	return nil
}

func TestRenderPostgres(t *testing.T) {
	c := catalog(t)
	p, err := templates.Render(c.Get("postgres"), templates.RenderInput{Values: map[string]string{"VERSION": "16"}, Taken: []string{"Postgres"}, VolumeSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	pg := find(p, "postgres")
	if pg.Name != "Postgres-2" || pg.Kind != domain.KindDatabase || pg.Image != "postgres:16" {
		t.Fatalf("postgres resource: %+v", pg)
	}
	if pg.Variables["POSTGRES_PASSWORD"] != "${{ secret(32) }}" || !strings.HasPrefix(pg.Variables["DATABASE_URL"], "postgresql://${{ POSTGRES_USER }}") {
		t.Errorf("variables: %v", pg.Variables)
	}
	if pg.Meta == nil || pg.Meta.Engine != "postgres" || pg.Meta.Pooler != "pgbouncer" || pg.Meta.Backup == nil || len(pg.Meta.Extensions) != 3 {
		t.Errorf("meta: %+v", pg.Meta)
	}
	if !strings.Contains(pg.Meta.Extensions[0].Image, "${MAJOR}") {
		t.Errorf("extension image keeps ${MAJOR} for later: %q", pg.Meta.Extensions[0].Image)
	}
	vol := find(p, "volume:data")
	if vol == nil || vol.Kind != domain.KindVolume || vol.Name != "postgres-2-data" || vol.Config["sizeBytes"] != int64(1<<30) {
		t.Fatalf("volume: %+v", vol)
	}
	if len(pg.Mounts) != 1 || pg.Mounts[0].Volume != "volume:data" || pg.Mounts[0].Path != "/var/lib/postgresql/data" {
		t.Errorf("mounts: %+v", pg.Mounts)
	}
	// Quick add's name override.
	p, _ = templates.Render(c.Get("postgres"), templates.RenderInput{Name: "orders-db"})
	if find(p, "postgres").Name != "orders-db" {
		t.Errorf("name override: %s", find(p, "postgres").Name)
	}
}

// TestRenderMinIOTwoDomains (D73): both web domains keep their ports, and
// PORT is the first one's (the second gets it as its targetPort when staged).
func TestRenderMinIOTwoDomains(t *testing.T) {
	p, err := templates.Render(catalog(t).Get("minio"), templates.RenderInput{VolumeSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	m := find(p, "minio")
	if len(m.Domains) != 2 || m.Domains[0].Port != 9000 || m.Domains[1].Port != 9001 || m.Variables["PORT"] != "9000" {
		t.Fatalf("domains %+v, PORT %q", m.Domains, m.Variables["PORT"])
	}
}

func TestRenderPoolerReferencesUpstream(t *testing.T) {
	c := catalog(t)
	if _, err := templates.Render(c.Get("pgbouncer"), templates.RenderInput{}); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("missing UPSTREAM: %v", err)
	}
	p, err := templates.Render(c.Get("pgbouncer"), templates.RenderInput{Values: map[string]string{"UPSTREAM": "Orders DB", "POOL_MODE": "session"}})
	if err != nil {
		t.Fatal(err)
	}
	r := p.Resources[0]
	if r.Name != "Orders DB-pooler" || r.Variables["DATABASE_URL"] != "${{ Orders DB.DATABASE_UNPOOLED_URL }}" || r.Variables["POOL_MODE"] != "session" {
		t.Errorf("pooler: %+v", r)
	}
	if _, err := templates.Render(c.Get("pgbouncer"), templates.RenderInput{Values: map[string]string{"UPSTREAM": "x", "POOL_MODE": "wild"}}); err == nil {
		t.Error("a value outside fixed options must be refused")
	}
}

func TestRenderStarterAdoptsDatabase(t *testing.T) {
	c := catalog(t)
	p, err := templates.Render(c.Get("n8n"), templates.RenderInput{Adopt: c.Adopt, Taken: []string{"postgres"}})
	if err != nil {
		t.Fatal(err)
	}
	pg := find(p, "postgres")
	if pg.Name != "postgres-2" || pg.Kind != domain.KindDatabase || pg.Variables["POSTGRES_PASSWORD"] == "" || pg.Variables["PGHOST"] == "" {
		t.Fatalf("adopted postgres: %+v", pg)
	}
	if len(pg.Mounts) != 1 || pg.Meta == nil || pg.Meta.ID != "postgres" {
		t.Errorf("adopted volume and meta: %+v %+v", pg.Mounts, pg.Meta)
	}
	n8n := find(p, "n8n")
	if n8n.Variables["DB_POSTGRESDB_HOST"] != "${{ postgres-2.PGHOST }}" {
		t.Errorf("reference not renamed: %q", n8n.Variables["DB_POSTGRESDB_HOST"])
	}
	if n8n.Variables["PORT"] != "5678" || !slices.Equal(n8n.DependsOn, []string{"postgres"}) {
		t.Errorf("n8n: %+v", n8n)
	}
}

const compose = `
name: shop
services:
  web:
    image: ghcr.io/acme/web:${TAG:-latest}
    build: ./web
    command: ["npm", "run", "start:prod"]
    environment:
      - DATABASE_URL=postgres://app:secret@db:5432/app
      - REDIS_HOST=cache
      - CACHE_USER=cache
      - API=http://api/v1
    env_file: [.env.web, missing.env]
    ports: ["8080:3000"]
    depends_on:
      db: { condition: service_healthy }
    restart: on-failure:3
    deploy:
      replicas: 2
      resources: { limits: { cpus: "0.5", memory: 512M } }
    networks: [front]
    labels: { a: b }
    healthcheck: { test: ["CMD", "true"] }
    volumes:
      - ./src:/app/src
      - uploads:/app/uploads
  db:
    image: postgres:16
    environment:
      POSTGRES_PASSWORD: secret
  cache:
    image: redis:7
  api:
    image: acme/api
    volumes: ["uploads:/data"]
volumes:
  uploads:
`

func TestComposeImport(t *testing.T) {
	c := catalog(t)
	tp, err := templates.Load([]byte(compose), "compose")
	if err != nil {
		t.Fatal(err)
	}
	if tp.Title != "shop" || tp.Version != 0 || len(tp.Services) != 4 {
		t.Fatalf("loaded: %+v", tp)
	}
	p, err := templates.Render(tp, templates.RenderInput{Adopt: c.Adopt, VolumeSize: 5 << 30, EnvFiles: map[string]string{
		".env": "TAG=v2", ".env.web": "SECRET_KEY=abc\nDATABASE_URL=overridden-by-environment",
	}})
	if err != nil {
		t.Fatal(err)
	}
	web := find(p, "web")
	if web.Image != "ghcr.io/acme/web:v2" {
		t.Errorf(".env interpolation: %s", web.Image)
	}
	want := map[string]string{
		"DATABASE_URL": "postgres://app:secret@${{ db.KILD_PRIVATE_DOMAIN }}:5432/app",
		"REDIS_HOST":   "${{ cache.KILD_PRIVATE_DOMAIN }}",
		"CACHE_USER":   "cache", // not a host-like name: left alone
		"API":          "http://${{ api.KILD_PRIVATE_DOMAIN }}/v1",
		"SECRET_KEY":   "abc",
		"PORT":         "3000",
	}
	for k, v := range want {
		if web.Variables[k] != v {
			t.Errorf("web %s = %q, want %q", k, web.Variables[k], v)
		}
	}
	if web.Config["startCommand"] != "npm run start:prod" || web.Config["replicas"] != 2 || web.Config["cpuLimit"] != 0.5 ||
		web.Config["memoryLimit"] != int64(512<<20) || web.Config["restartPolicy"] != "on-failure" || web.Config["restartMaxRetries"] != 3 {
		t.Errorf("web config: %v", web.Config)
	}
	db := find(p, "db")
	if db.Kind != domain.KindDatabase || db.Variables["POSTGRES_PASSWORD"] != "secret" || db.Variables["DATABASE_URL"] == "" || db.Meta.Engine != "postgres" {
		t.Errorf("adopted db keeps its password and gains exports: %+v", db)
	}
	if find(p, "cache").Meta.Engine != "redis" || find(p, "cache").Config["startCommand"] == nil {
		t.Errorf("adopted redis: %+v", find(p, "cache"))
	}
	notes := strings.Join(p.Notes, "\n")
	if web.Config["healthcheckCommand"] != "true" || web.Conditions["db"] != "healthy" {
		t.Errorf("healthcheck test and depends_on condition: %v %v", web.Config["healthcheckCommand"], web.Conditions)
	}
	for _, n := range []string{"networks, labels", "./src", "missing.env", "one writer", "listens on 3000"} {
		if !strings.Contains(notes, n) {
			t.Errorf("notes lack %q:\n%s", n, notes)
		}
	}
	if find(p, "volume:uploads") == nil || len(find(p, "api").Mounts) != 0 {
		t.Errorf("shared volume attached only to its first service")
	}
	// Skipping services.
	p, err = templates.Render(tp, templates.RenderInput{Skip: []string{"web", "api", "cache"}})
	if err != nil || len(p.Resources) != 1 {
		t.Errorf("skip: %v %+v", err, p)
	}
	if _, err := templates.Render(tp, templates.RenderInput{Skip: []string{"web", "api", "cache", "db"}}); err == nil {
		t.Error("skipping everything must fail")
	}
}

func TestLoadErrors(t *testing.T) {
	for name, src := range map[string]string{
		"not yaml":     "services: [",
		"no services":  "name: x\n",
		"empty":        "services: {}\n",
		"no image":     "services:\n  a:\n    environment: {A: b}\n",
		"newer format": "services:\n  a: {image: x}\nx-kild: {version: 99}\n",
		"bad kind":     "services:\n  a: {image: x, x-kild: {kind: wizard}}\n",
		"bad engine":   "services:\n  a: {image: x, x-kild: {engine: oracle}}\n",
		"bad depends":  "services:\n  a: {image: x, depends_on: [b]}\n",
		"bad port":     "services:\n  a: {image: x, ports: [abc]}\n",
		"rel target":   "services:\n  a: {image: x, volumes: [\"d:rel\"]}\n",
		"bad cpus":     "services:\n  a: {image: x, deploy: {resources: {limits: {cpus: lots}}}}\n",
		"dup input":    "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A}, {name: A}]}\n",
		"bad default":  "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, options: [b], default: c}]}\n",
		"bad size":     "services:\n  a: {image: x, volumes: [\"d:/d\"]}\nvolumes: {d: {x-kild: {size: huge}}}\n",
		"alias":        "x: &v y\nservices:\n  a: {image: *v}\n",
		"bad env name": "services:\n  a: {image: x, environment: [\"1A=b\"]}\n",
	} {
		if _, err := templates.Load([]byte(src), "t"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestRepoAndTag(t *testing.T) {
	for in, want := range map[string][2]string{
		"postgres":                             {"postgres", ""},
		"docker.io/library/postgres:17":        {"postgres", "17"},
		"localhost:5000/team/app:1.2@sha256:x": {"localhost:5000/team/app", "1.2"},
		"pgvector/pgvector:pg17":               {"pgvector/pgvector", "pg17"},
	} {
		if templates.Repo(in) != want[0] || templates.Tag(in) != want[1] {
			t.Errorf("%s: %q %q", in, templates.Repo(in), templates.Tag(in))
		}
	}
	c := catalog(t)
	if c.EngineOf("pgvector/pgvector:pg17") != "postgres" || c.EngineOf("bitnami/redis") != "" || c.EngineOf("valkey/valkey:8") != "redis" {
		t.Error("EngineOf")
	}
}

func TestComposeUserBecomesRunAsUser(t *testing.T) {
	tp, err := templates.Load([]byte("services:\n  app:\n    image: node:22\n    user: \"1000:1000\"\n"), "compose")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{VolumeSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if got := find(p, "app").Config["runAsUser"]; got != "1000:1000" {
		t.Fatalf("runAsUser = %v, want 1000:1000", got)
	}
}

// x-kild.buckets (D79): a template creates Kild buckets instead of a MinIO
// service; ${{ key.VAR }} points at the bucket's resource, a bucket whose
// when is false is left out, and bad buckets are refused when loaded.
func TestTemplateBuckets(t *testing.T) {
	src := `services:
  app:
    image: app:1
    environment:
      S3_ENDPOINT: ${{ files.ENDPOINT }}
      S3_KEY: ${{ files.ACCESS_KEY_ID }}
x-kild:
  version: 1
  id: b
  inputs:
    - { name: CDN, type: boolean, default: "false" }
  buckets:
    files: { name: Uploads, maxSize: 5GiB }
    cdn: { publicRead: true, when: CDN }
`
	tp, err := templates.Load([]byte(src), "b")
	if err != nil {
		t.Fatal(err)
	}
	if len(tp.Buckets) != 2 || tp.Buckets[0].Key != "cdn" || tp.Buckets[1].Key != "files" {
		t.Fatalf("buckets in key order: %+v", tp.Buckets)
	}
	p, err := templates.Render(tp, templates.RenderInput{Taken: []string{"Uploads"}})
	if err != nil {
		t.Fatal(err)
	}
	var b *templates.Resource
	for i := range p.Resources {
		if p.Resources[i].Kind == domain.KindBucket {
			if b != nil {
				t.Fatalf("cdn's when is false, so one bucket: %+v", p.Resources)
			}
			b = &p.Resources[i]
		}
	}
	if b == nil || b.Name != "Uploads-2" || b.Key != "bucket:files" || b.Config["maxBytes"] != int64(5<<30) {
		t.Fatalf("bucket %+v", b)
	}
	app := find(p, "app")
	if app.Variables["S3_ENDPOINT"] != "${{ Uploads-2.ENDPOINT }}" || app.Variables["S3_KEY"] != "${{ Uploads-2.ACCESS_KEY_ID }}" {
		t.Fatalf("references should name the bucket: %v", app.Variables)
	}
	for _, bad := range []string{
		"services:\n  app: { image: a }\nx-kild:\n  version: 1\n  buckets:\n    app: {}\n",
		"services:\n  app: { image: a }\nx-kild:\n  version: 1\n  buckets:\n    f: { maxSize: lots }\n",
		"services:\n  app: { image: a }\nx-kild:\n  version: 1\n  buckets:\n    f: { when: \"((\" }\n",
	} {
		if _, err := templates.Load([]byte(bad), "x"); err == nil {
			t.Errorf("want an error for %q", bad)
		}
	}
}
