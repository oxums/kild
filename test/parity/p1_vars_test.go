package parity

import (
	"strconv"
	"strings"
	"testing"
)

// Row: Variables, references, sealed, suggested (P1).

func TestVarsServiceVariable(t *testing.T) {
	c := item(t, "vars.service-variable")
	p := newProject(t, c)
	id := p.live(t, "web", nil, map[string]string{"GREETING": "hello"})
	var list []struct {
		Name, Value, Scope string
		Sealed, Platform   bool
	}
	c.ok(t, "GET", "/v1/resources/"+id+"/variables", nil, &list)
	for _, v := range list {
		if v.Name == "GREETING" {
			if v.Value != "hello" || v.Sealed || v.Platform || v.Scope != "both" {
				t.Fatalf("GREETING listed as %+v", v)
			}
			return
		}
	}
	t.Fatalf("GREETING not listed: %+v", list)
}

func TestVarsReferenceService(t *testing.T) {
	c := item(t, "vars.reference-service")
	p := newProject(t, c)
	p.live(t, "api", nil, map[string]string{"API_PORT": "8080"})
	web := p.live(t, "web", nil, map[string]string{"API_URL": "http://api:${{ api.API_PORT }}/v1"})
	got, warn := p.resolved(t, web)
	if v := got["API_URL"].Value; v != "http://api:8080/v1" {
		t.Fatalf("API_URL resolved to %q (warnings %v)", v, warn)
	}
}

func TestVarsReferenceShared(t *testing.T) {
	c := item(t, "vars.reference-shared")
	p := newProject(t, c)
	p.stage(t, map[string]any{"op": "shared", "shared": map[string]any{"REGION": map[string]any{"value": "eu-west"}}})
	web := p.live(t, "web", nil, map[string]string{"WHERE": "region=${{ shared.REGION }}"})
	p.update(t, web, map[string]any{"sharedVariables": []string{"REGION"}})
	got, warn := p.resolved(t, web)
	if got["WHERE"].Value != "region=eu-west" || got["REGION"].Value != "eu-west" {
		t.Fatalf("WHERE=%q REGION=%q (warnings %v)", got["WHERE"].Value, got["REGION"].Value, warn)
	}
}

func TestVarsReferenceSelf(t *testing.T) {
	c := item(t, "vars.reference-self")
	p := newProject(t, c)
	web := p.live(t, "web", nil, map[string]string{"HOST": "db", "DSN": "postgres://${{ HOST }}:5432/app"})
	got, _ := p.resolved(t, web)
	if v := got["DSN"].Value; v != "postgres://db:5432/app" {
		t.Fatalf("DSN resolved to %q", v)
	}
}

func TestVarsPlatform(t *testing.T) {
	c := item(t, "vars.platform")
	p := newProject(t, c)
	web := p.live(t, "web app", nil, nil)
	got, _ := p.resolved(t, web)
	want := map[string]string{"KILD": "1", "KILD_SERVICE_NAME": "web app", "RAILWAY_SERVICE_NAME": "web app",
		"KILD_PRIVATE_DOMAIN": "web-app.internal", "RAILWAY_PRIVATE_DOMAIN": "web-app.internal"}
	for k, v := range want {
		if got[k].Value != v {
			t.Errorf("%s = %q, want %q", k, got[k].Value, v)
		}
	}
	for _, k := range []string{"KILD_PROJECT_ID", "KILD_ENVIRONMENT_ID", "KILD_SERVICE_ID", "KILD_VERSION", "PORT"} {
		if got[k].Value == "" {
			t.Errorf("%s is missing or empty", k)
		}
	}
	// Listed read-only next to the user's own variables.
	var list []struct {
		Name     string
		Platform bool
	}
	c.ok(t, "GET", "/v1/resources/"+web+"/variables", nil, &list)
	platform := 0
	for _, v := range list {
		if v.Platform {
			platform++
			if !strings.HasPrefix(v.Name, "KILD") && !strings.HasPrefix(v.Name, "RAILWAY_") && v.Name != "PORT" && !strings.HasPrefix(v.Name, "OTEL_") {
				t.Errorf("platform variable with an unexpected name: %s", v.Name)
			}
		}
	}
	if platform == 0 {
		t.Error("no platform variables listed")
	}
}

func TestVarsReferencePlatform(t *testing.T) {
	c := item(t, "vars.reference-platform")
	p := newProject(t, c)
	p.live(t, "api", nil, nil)
	web := p.live(t, "web", nil, map[string]string{"API_HOST": "${{ api.KILD_PRIVATE_DOMAIN }}"})
	got, _ := p.resolved(t, web)
	if v := got["API_HOST"].Value; v != "api.internal" {
		t.Fatalf("API_HOST resolved to %q, want api.internal", v)
	}
}

func TestVarsSealed(t *testing.T) {
	c := item(t, "vars.sealed")
	p := newProject(t, c)
	const secret = "parity-sealed-Zq81xK"
	web := p.live(t, "web", nil, map[string]string{"AUTH": "Bearer ${{ TOKEN }}"})
	p.update(t, web, map[string]any{"sealedVariables": map[string]*string{"TOKEN": ptr(secret)}})
	got, _ := p.resolved(t, web)
	if v := got["TOKEN"]; !v.Secret || v.Value != "" {
		t.Errorf("TOKEN resolved as %+v; want masked", v)
	}
	if v := got["AUTH"]; !v.Secret || v.Value != "" {
		t.Errorf("AUTH (built from a sealed value) resolved as %+v; want masked", v)
	}
	p.apply(t, false, "sealed")
	// No read path returns the value: variables, view, document, changeset, catalog.
	for _, path := range []string{"/v1/resources/" + web + "/variables", "/v1/resources/" + web + "/variables/resolved",
		p.envPath() + "/view", p.envPath() + "/document", p.envPath() + "/changeset", p.envPath() + "/variables/catalog", p.envPath() + "/revisions"} {
		code, _, body, err := c.raw("GET", path, nil)
		if err != nil || code >= 300 {
			t.Fatalf("GET %s: %d %v", path, code, err)
		}
		if strings.Contains(string(body), secret) {
			t.Errorf("GET %s returns the sealed value", path)
		}
	}
}

func TestVarsReservedPrefix(t *testing.T) {
	c := item(t, "vars.reserved-prefix")
	p := newProject(t, c)
	web := p.live(t, "web", nil, nil)
	pr := c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": web,
		"patch": map[string]any{"variables": map[string]string{"KILD_MINE": "x"}}})
	if !strings.Contains(pr.Detail, "KILD_") {
		t.Fatalf("the error should name the reserved prefix: %+v", pr)
	}
}

func TestVarsCycleRejected(t *testing.T) {
	c := item(t, "vars.cycle-rejected")
	p := newProject(t, c)
	p.stage(t, map[string]any{"op": "shared", "shared": map[string]any{"A": map[string]any{"value": "x"}}})
	pr := c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "shared", "shared": map[string]any{
		"A": map[string]any{"value": "${{ shared.B }}"}, "B": map[string]any{"value": "${{ shared.A }}"}}})
	if !strings.Contains(pr.Detail, "cycle") || !strings.Contains(pr.Detail, "A") || !strings.Contains(pr.Detail, "B") {
		t.Fatalf("the error should show the cycle path: %+v", pr)
	}
}

func TestVarsTemplateFunctions(t *testing.T) {
	c := item(t, "vars.template-functions")
	p := newProject(t, c)
	web := p.live(t, "web", nil, map[string]string{"SESSION_KEY": "${{ secret(24) }}", "SHARD": "${{ randomInt(1, 6) }}"})
	first, _ := p.resolved(t, web)
	key, shard := first["SESSION_KEY"].Value, first["SHARD"].Value
	if len(key) != 24 || strings.Contains(key, "${{") {
		t.Errorf("SESSION_KEY = %q, want 24 generated characters", key)
	}
	if n, err := strconv.Atoi(shard); err != nil || n < 1 || n > 6 {
		t.Errorf("SHARD = %q, want 1..6", shard)
	}
	again, _ := p.resolved(t, web)
	if again["SESSION_KEY"].Value != key || again["SHARD"].Value != shard {
		t.Error("generated values changed between reads: they must be generated once and stored")
	}
}

func TestVarsScope(t *testing.T) {
	c := item(t, "vars.scope")
	p := newProject(t, c)
	p.stage(t, map[string]any{"op": "shared", "shared": map[string]any{
		"NPM_TOKEN": map[string]any{"value": "b", "scope": "build"},
		"RUNTIME":   map[string]any{"value": "r", "scope": "run"},
		"BOTH":      map[string]any{"value": "x"},
	}})
	web := p.live(t, "web", nil, nil)
	p.update(t, web, map[string]any{"sharedVariables": []string{"NPM_TOKEN", "RUNTIME", "BOTH"}})
	got, _ := p.resolved(t, web)
	for name, want := range map[string][2]bool{"NPM_TOKEN": {true, false}, "RUNTIME": {false, true}, "BOTH": {true, true}} {
		if v := got[name]; v.Build != want[0] || v.Run != want[1] {
			t.Errorf("%s build=%v run=%v, want %v", name, v.Build, v.Run, want)
		}
	}
}

func TestVarsSuggested(t *testing.T) {
	c := item(t, "vars.suggested")
	p := newProject(t, c)
	web := p.live(t, "web", nil, map[string]string{"ALREADY_SET": "1"})
	p.apply(t, false, "set") // suggestions compare against the live resource
	var out []struct {
		Name, Value, Source string
		Sealed              bool
	}
	c.ok(t, "POST", "/v1/resources/"+web+"/variables/suggest", map[string]any{"files": map[string]string{
		".env.example":       "DATABASE_URL=\nSTRIPE_SECRET_KEY=sk_test_x\nALREADY_SET=1\n",
		"docker-compose.yml": "services:\n  web:\n    environment:\n      - LOG_LEVEL=info\n",
		".env":               "REAL_SECRET=do-not-read\n",
	}}, &out)
	got := map[string]bool{}
	for _, s := range out {
		got[s.Name] = true
		if s.Name == "STRIPE_SECRET_KEY" && !s.Sealed {
			t.Error("STRIPE_SECRET_KEY looks secret but is not flagged sealed")
		}
	}
	if !got["DATABASE_URL"] || !got["STRIPE_SECRET_KEY"] || !got["LOG_LEVEL"] {
		t.Errorf("suggestions %+v miss DATABASE_URL, STRIPE_SECRET_KEY or LOG_LEVEL", out)
	}
	if got["ALREADY_SET"] || got["REAL_SECRET"] {
		t.Errorf("suggestions %+v include a set variable or a bare .env", out)
	}
}

func TestVarsCatalog(t *testing.T) {
	c := item(t, "vars.catalog")
	p := newProject(t, c)
	p.live(t, "api", nil, map[string]string{"API_PORT": "8080"})
	p.stage(t, map[string]any{"op": "shared", "shared": map[string]any{"REGION": map[string]any{"value": "eu"}}})
	var cat struct {
		Resources []struct {
			Name, Ref string
			Keys      []struct{ Name, Kind string }
		}
		Shared []struct{ Name string }
	}
	c.ok(t, "GET", p.envPath()+"/variables/catalog", nil, &cat)
	var user, platform bool
	for _, r := range cat.Resources {
		if r.Name != "api" {
			continue
		}
		for _, k := range r.Keys {
			user = user || (k.Name == "API_PORT" && k.Kind == "user")
			platform = platform || (k.Name == "KILD_PRIVATE_DOMAIN" && k.Kind == "platform")
		}
	}
	if !user || !platform {
		t.Fatalf("catalog misses api's API_PORT (user) or KILD_PRIVATE_DOMAIN (platform): %+v", cat.Resources)
	}
}

func TestVarsFrozenPerDeployment(t *testing.T) {
	item(t, "vars.frozen-per-deployment")
	unwritten(t)
}
