package parity

// P2b dynamic templates (D70, docs/templates.md): x-kild.domains created on
// add, inputs whose options come from a source (an httptest fake), the
// Minecraft showcase and Ghost with MySQL.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	kvars "github.com/lu2000luk/kild/core/vars"
)

type tmplDomain struct {
	Kind       string `json:"kind"`
	Port       int    `json:"port"`
	Host       string `json:"host"`
	PublicPort int    `json:"publicPort"`
	Pending    string `json:"pending"`
}

// planDomains reads the domains of a plan resource (tmplResource has none).
func planDomains(t *testing.T, c *client, path string, body map[string]any, key string) []tmplDomain {
	t.Helper()
	var plan struct {
		Resources []struct {
			Key     string       `json:"key"`
			Domains []tmplDomain `json:"domains"`
		} `json:"resources"`
	}
	c.ok(t, "POST", path, body, &plan)
	for _, r := range plan.Resources {
		if r.Key == key {
			return r.Domains
		}
	}
	t.Fatalf("the plan has no resource %q", key)
	return nil
}

func configDomains(t *testing.T, r resourceView) []tmplDomain {
	t.Helper()
	var out []tmplDomain
	b, _ := json.Marshal(r.Config["domains"])
	_ = json.Unmarshal(b, &out)
	return out
}

const parityDomainsCompose = `services:
  web:
    image: nginx:1.27
    ports: ["80"]
    x-kild:
      domains:
        - port: 80
        - kind: tcp
          port: 80
`

func TestTemplateDomains(t *testing.T) {
	c := item(t, "templates.domains")
	p := newProject(t, c)
	body := map[string]any{"source": parityDomainsCompose}
	ds := planDomains(t, c, p.envPath()+"/templates/render", body, "web")
	if len(ds) != 2 || ds[0].Kind != "http" || !strings.HasPrefix(ds[0].Host, "web-") || ds[1].Kind != "tcp" || !tcpHost(ds[1].Host) {
		t.Fatalf("the preview's domains: %+v", ds)
	}
	if again := planDomains(t, c, p.envPath()+"/templates/render", body, "web"); again[0].Host != ds[0].Host {
		t.Errorf("the preview's host changes between renders: %s then %s", ds[0].Host, again[0].Host)
	}

	// The limits are the Domains settings' own, enforced by the server.
	c.ok(t, "PUT", "/v1/config/project/ui.forms.domains.max_tcp?id="+p.ID, map[string]any{"value": 0}, nil)
	pr := c.fails(t, http.StatusUnprocessableEntity, "domain_limit", "POST", p.envPath()+"/templates/deploy", body)
	if !strings.Contains(pr.Detail, "ui.forms.domains.max_tcp") {
		t.Errorf("the limit error doesn't name its setting: %s", pr.Detail)
	}
	_ = c.call("DELETE", "/v1/config/project/ui.forms.domains.max_tcp?id="+p.ID, nil, nil)

	out := p.deployTemplate(t, body)
	id := out.IDs["web"]
	staged := configDomains(t, p.view(t).res(t, id))
	if len(staged) != 2 || staged[0].Host != ds[0].Host || staged[1].PublicPort == 0 {
		t.Fatalf("the staged domains %+v: want the previewed host %s and a public port for tcp", staged, ds[0].Host)
	}
	p.apply(t, true, "parity: template domains")
	p.waitActive(t, id)
	vars, _ := p.resolved(t, id)
	if got := vars["KILD_PUBLIC_DOMAIN"].Value; got != ds[0].Host {
		t.Errorf("KILD_PUBLIC_DOMAIN = %q, want %q", got, ds[0].Host)
	}
	// The stored host is the router's name for it; the variable is where a client connects (localhost for .localhost bases).
	if host, got := kvars.TCPHost(staged[1].Host, "", ""), vars["KILD_TCP_PROXY_DOMAIN"].Value+":"+vars["KILD_TCP_PROXY_PORT"].Value; got != fmt.Sprintf("%s:%d", host, staged[1].PublicPort) {
		t.Errorf("the TCP proxy variables give %q, want %s:%d", got, host, staged[1].PublicPort)
	}
}

func TestTemplateDynamicInputs(t *testing.T) {
	c := item(t, "templates.dynamic-inputs")
	fake := opsFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"versions":[{"id":"1.2.0","type":"release"},{"id":"1.10.0","type":"release"},{"id":"2.0-rc1","type":"snapshot"},{"id":"1.10.0","type":"release"}]}`))
	}))
	src := `services:
  app:
    image: nginx:1.27
    environment:
      APP_VERSION: ${VERSION}
      MODE: "${FAST ? turbo : normal}"
  worker:
    image: nginx:1.27
    x-kild: { when: "${FAST}" }
x-kild:
  version: 1
  inputs:
    - { name: TERMS, type: boolean, required: true, link: "https://example.com/terms" }
    - { name: FAST, type: boolean }
    - name: VERSION
      type: enum
      default: latest
      source: { url: "` + fake.URL + `/versions", path: versions, value: id, filter: { type: release }, sort: semver-desc }
      fallback: [stable]
`
	opts := func() (o struct {
		Options  []string `json:"options"`
		Fallback bool     `json:"fallback"`
		Reason   string   `json:"reason"`
	}) {
		c.ok(t, "POST", "/v1/templates/options", map[string]any{"source": src, "input": "VERSION"}, &o)
		return o
	}
	// An imported template may fetch only allowed hosts, over https, from public addresses.
	if o := opts(); !o.Fallback || len(o.Options) != 1 || o.Options[0] != "stable" || !strings.Contains(o.Reason, "templates.sources.") {
		t.Fatalf("before allowing the fake: %+v, want the fallback with a reason naming a setting", o)
	}
	opsSet(t, c, "templates.sources.allow_http", true)
	opsSet(t, c, "templates.sources.allow_private", true)
	opsSet(t, c, "templates.sources.allowed_hosts", "127.0.0.1")
	if o := opts(); o.Fallback || strings.Join(o.Options, ",") != "1.10.0,1.2.0" {
		t.Fatalf("options from the source: %+v, want 1.10.0,1.2.0", o)
	}

	p := newProject(t, c)
	pr := c.fails(t, http.StatusUnprocessableEntity, "template_invalid", "POST", p.envPath()+"/templates/render", map[string]any{"source": src})
	if !strings.Contains(pr.Detail, "must be turned on") {
		t.Errorf("a required boolean left off: %s", pr.Detail)
	}
	var plan tmplPlan
	c.ok(t, "POST", p.envPath()+"/templates/render", map[string]any{"source": src, "values": map[string]string{"TERMS": "true"}}, &plan)
	if app := plan.res(t, "app"); app.Variables["APP_VERSION"] != "1.10.0" || app.Variables["MODE"] != "normal" {
		t.Errorf("latest is the first fetched option and the conditional value its else: %v", app.Variables)
	}
	for _, r := range plan.Resources {
		if r.Key == "worker" {
			t.Error("the worker is kept although its when (${FAST}) is false")
		}
	}
	c.ok(t, "POST", p.envPath()+"/templates/render", map[string]any{"source": src, "values": map[string]string{"TERMS": "true", "FAST": "true", "VERSION": "1.2.0"}}, &plan)
	if app := plan.res(t, "app"); app.Variables["APP_VERSION"] != "1.2.0" || app.Variables["MODE"] != "turbo" {
		t.Errorf("chosen values: %v", app.Variables)
	}
	plan.res(t, "worker")
}

func TestTemplateMinecraft(t *testing.T) {
	c := item(t, "templates.minecraft")
	p := newProject(t, c)
	// MC_VERSION is given, so the server fetches no version list (no real network in tests).
	values := map[string]string{"EULA": "true", "MC_VERSION": "1.21.4", "SERVER_TYPE": "FABRIC", "MEMORY": "2"}
	c.fails(t, http.StatusUnprocessableEntity, "template_invalid", "POST", p.envPath()+"/templates/render", map[string]any{"templateId": "minecraft", "values": map[string]string{"MC_VERSION": "1.21.4"}})
	out := p.deployTemplate(t, map[string]any{"templateId": "minecraft", "values": values})
	mc := out.Plan.res(t, "minecraft")
	if mc.Variables["EULA"] != "TRUE" || mc.Variables["TYPE"] != "FABRIC" || mc.Variables["VERSION"] != "1.21.4" {
		t.Errorf("minecraft variables: %v", mc.Variables)
	}
	id := out.IDs["minecraft"]
	ds := configDomains(t, p.view(t).res(t, id))
	if len(ds) != 1 || ds[0].Kind != "tcp" || ds[0].Port != 25565 || ds[0].PublicPort == 0 {
		t.Fatalf("minecraft's TCP proxy: %+v", ds)
	}
	p.apply(t, true, "parity: minecraft")
	p.waitActive(t, id)
	vars, _ := p.resolved(t, id)
	// The host is the instance's TCP host (D98: server.public_url's, so localhost on .localhost bases), the port the assigned one.
	got := vars["MINECRAFT_ADDRESS"].Value
	if h, port, err := net.SplitHostPort(got); err != nil || !tcpHost(h) || port != strconv.Itoa(ds[0].PublicPort) {
		t.Errorf("MINECRAFT_ADDRESS = %q, want <tcp host>:%d", got, ds[0].PublicPort)
	}
}

func TestTemplateGhost(t *testing.T) {
	c := item(t, "templates.ghost")
	p := newProject(t, c)
	p.service(t, "mysql", nil, nil) // a clash: the template's MySQL becomes mysql-2 and Ghost's references follow
	out := p.deployTemplate(t, map[string]any{"templateId": "ghost"})
	ghost, db := out.IDs["ghost"], out.IDs["mysql"]
	if ghost == "" || db == "" || out.Plan.res(t, "mysql").Name != "mysql-2" {
		t.Fatalf("ghost staged %v (mysql named %q)", out.IDs, out.Plan.res(t, "mysql").Name)
	}
	p.apply(t, true, "parity: ghost")
	p.waitActive(t, db)
	p.waitActive(t, ghost)
	vars, _ := p.resolved(t, ghost)
	if u := vars["url"].Value; !strings.HasPrefix(u, "https://ghost-") {
		t.Errorf("ghost's url = %q, want its generated domain", u)
	}
	dbVars, _ := p.resolved(t, db)
	for k, want := range map[string]string{
		"database__connection__host":     dbVars["MYSQLHOST"].Value,
		"database__connection__port":     "3306",
		"database__connection__user":     "root",
		"database__connection__password": dbVars["MYSQL_ROOT_PASSWORD"].Value,
		"database__connection__database": "app",
	} {
		if got := vars[k].Value; got != want || got == "" {
			t.Errorf("ghost %s = %q, want %q", k, got, want)
		}
	}
}

// tcpHost: "tcp.<base>" on real domains, "localhost" on .localhost bases (D78: those only resolve in browsers).
func tcpHost(h string) bool { return h == "localhost" || strings.HasPrefix(h, "tcp.") }
