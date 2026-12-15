package templates_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/templates"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func inputDefaults(t *templates.Template) map[string]string {
	out := map[string]string{}
	for _, in := range t.Inputs {
		out[in.Name] = in.Default
	}
	return out
}

func hasNote(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func TestFromCoolify(t *testing.T) {
	src := readFixture(t, "coolify-analytics.yaml")
	if !templates.IsCoolify(src) || templates.IsCoolify([]byte("services:\n  web:\n    image: nginx\n")) {
		t.Fatal("IsCoolify")
	}
	out, notes, err := templates.FromCoolify(src, "analytics")
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := templates.Load(out, "analytics")
	if err != nil {
		t.Fatalf("converted template doesn't load: %v\n%s", err, out)
	}
	if tpl.Title != "Analytics" || tpl.Description != "Privacy-friendly analytics for a test fixture." || tpl.Docs != "https://example.com/analytics" ||
		strings.Join(tpl.Tags, ",") != "analytics,privacy,test" {
		t.Errorf("metadata: %+v", tpl)
	}
	d := inputDefaults(tpl)
	alnum := regexp.MustCompile(`^[A-Za-z0-9]+$`)
	if v := d["SERVICE_USER_POSTGRES"]; len(v) != 16 || !alnum.MatchString(v) {
		t.Errorf("user: %q", v)
	}
	if v := d["SERVICE_PASSWORD_POSTGRES"]; len(v) != 32 || !alnum.MatchString(v) {
		t.Errorf("password: %q", v)
	}
	if v := d["SERVICE_PASSWORD_64_ANALYTICS"]; len(v) != 64 {
		t.Errorf("password 64: %q", v)
	}
	if v := d["SERVICE_HEX_32_ANALYTICS"]; len(v) != 32 {
		t.Errorf("hex: %q", v)
	} else if _, err := hex.DecodeString(v); err != nil {
		t.Errorf("hex: %v", err)
	}
	if b, err := base64.StdEncoding.DecodeString(d["SERVICE_REALBASE64_64_ANALYTICS"]); err != nil || len(b) != 64 {
		t.Errorf("realbase64: %d bytes, %v", len(b), err)
	}
	if d["SERVICE_URL_ANALYTICS"] != "https://${{ analytics.KILD_PUBLIC_DOMAIN }}" || d["SERVICE_FQDN_ANALYTICS"] != "${{ analytics.KILD_PUBLIC_DOMAIN }}" {
		t.Errorf("url/fqdn: %q %q", d["SERVICE_URL_ANALYTICS"], d["SERVICE_FQDN_ANALYTICS"])
	}
	if _, ok := d["SERVICE_URL_ANALYTICS_3000"]; ok {
		t.Error("the port declaration should not become an input")
	}
	if !hasNote(notes, "exclude_from_hc") || hasNote(notes, "analytics: give it a public domain") {
		t.Errorf("notes: %q (the declared port becomes a domain, not a note)", notes)
	}

	c := catalog(t)
	p, err := templates.Render(tpl, templates.RenderInput{Adopt: c.Adopt})
	if err != nil {
		t.Fatal(err)
	}
	app, pg := find(p, "analytics"), find(p, "postgres")
	pw := pg.Variables["POSTGRES_PASSWORD"]
	if pw != d["SERVICE_PASSWORD_POSTGRES"] || !strings.Contains(app.Variables["DATABASE_URL"], ":"+pw+"@${{ postgres.KILD_PRIVATE_DOMAIN }}:5432/analytics") {
		t.Errorf("shared password and host: pg %q, app %q", pw, app.Variables["DATABASE_URL"])
	}
	if app.Variables["PUBLIC_URL"] != "https://${{ analytics.KILD_PUBLIC_DOMAIN }}" || app.Variables["PORT"] != "3000" {
		t.Errorf("app variables: %+v", app.Variables)
	}
	if len(app.Domains) != 1 || app.Domains[0].Kind != "http" || app.Domains[0].Port != 3000 {
		t.Errorf("SERVICE_URL_ANALYTICS_3000 should give analytics a domain on 3000: %+v", app.Domains)
	}
	if _, ok := app.Variables["SERVICE_URL_ANALYTICS_3000"]; ok {
		t.Error("declaration left in the environment")
	}
	if len(app.Files) != 1 || app.Files[0].Path != "/etc/analytics/app.toml" || !strings.Contains(app.Files[0].Content, "port = 3000") {
		t.Errorf("file mount from content: %+v", app.Files)
	}
	if pg.Meta == nil || pg.Meta.ID != "postgres" || len(pg.Mounts) != 1 {
		t.Errorf("the database is adopted: %+v", pg)
	}
}

func TestFromDokploy(t *testing.T) {
	out, files, notes, err := templates.FromDokploy(readFixture(t, "dokploy-compose.yml"), readFixture(t, "dokploy-template.toml"), "webapp")
	if err != nil {
		t.Fatal(err)
	}
	env, err := templates.ParseDotenv(files[".env"], nil)
	if err != nil {
		t.Fatalf(".env: %v\n%s", err, files[".env"])
	}
	vals := map[string]string{}
	for _, v := range env {
		vals[v.Name] = v.Value
	}
	if vals["MAIN_DOMAIN"] != "${{ web.KILD_PUBLIC_DOMAIN }}" || len(vals["DB_PASSWORD"]) != 24 || len(vals["ADMIN_USER"]) != 8 {
		t.Errorf(".env values: %+v", vals)
	}
	if b, err := base64.StdEncoding.DecodeString(vals["APP_SECRET"]); err != nil || len(b) != 48 {
		t.Errorf("base64:48 is 48 bytes before encoding: %d, %v", len(b), err)
	}
	// ${jwt:secret:payload}: an HS256 token carrying the payload's claims.
	parts := strings.Split(vals["ANON_KEY"], ".")
	if len(parts) != 3 {
		t.Fatalf("jwt: %q", vals["ANON_KEY"])
	}
	body, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if json.Unmarshal(body, &claims) != nil || claims["role"] != "anon" || claims["iat"] == nil {
		t.Errorf("jwt claims: %s", body)
	}
	if cfg := files["web/config.json"]; !strings.Contains(cfg, vals["APP_SECRET"]) || !strings.Contains(cfg, "${{ web.KILD_PUBLIC_DOMAIN }}") {
		t.Errorf("mount content: %q", cfg)
	}
	if hasNote(notes, "give it a public domain") {
		t.Errorf("notes: %q (config.domains become domains, not notes)", notes)
	}

	tpl, err := templates.Load(out, "webapp")
	if err != nil {
		t.Fatalf("converted template doesn't load: %v\n%s", err, out)
	}
	c := catalog(t)
	p, err := templates.Render(tpl, templates.RenderInput{Adopt: c.Adopt, EnvFiles: files})
	if err != nil {
		t.Fatal(err)
	}
	web, db := find(p, "web"), find(p, "db")
	if web.Variables["BASE_URL"] != "https://${{ web.KILD_PUBLIC_DOMAIN }}" || web.Variables["PORT"] != "8080" {
		t.Errorf("web variables: %+v", web.Variables)
	}
	if db.Variables["POSTGRES_PASSWORD"] != vals["DB_PASSWORD"] || !strings.Contains(web.Variables["DATABASE_URL"], vals["DB_PASSWORD"]+"@${{ db.KILD_PRIVATE_DOMAIN }}:5432") {
		t.Errorf("password and host: db %q, web %q", db.Variables["POSTGRES_PASSWORD"], web.Variables["DATABASE_URL"])
	}
	if len(web.Domains) != 1 || web.Domains[0].Port != 8080 || web.Domains[0].Kind != "http" {
		t.Errorf("[[config.domains]] should give web a domain on 8080: %+v", web.Domains)
	}
	if len(web.Files) != 1 || web.Files[0].Path != "/app/config.json" {
		t.Errorf("../files mount: %+v", web.Files)
	}
}

func TestDokployErrors(t *testing.T) {
	if _, _, _, err := templates.FromDokploy([]byte("services: {}"), []byte("[variables\n"), "x"); err == nil || !strings.Contains(err.Error(), "template.toml") {
		t.Errorf("bad toml: %v", err)
	}
	// An unused ${domain} is left empty with a note; unknown ${VAR} stays for Compose.
	_, files, notes, err := templates.FromDokploy([]byte("services:\n  a:\n    image: nginx\n"), []byte("[variables]\nd = \"${domain}\"\n[config.env]\nX = \"${d}-${OTHER}\"\n"), "x")
	if err != nil || !strings.Contains(files[".env"], "X='-${OTHER}'") || !hasNote(notes, "generated domain no service uses") {
		t.Errorf("env %q notes %q err %v", files[".env"], notes, err)
	}
}
