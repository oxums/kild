package templates_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/core/vars"
	bundled "github.com/lu2000luk/kild/templates"
)

var secretWords = []string{"PASSWORD", "PASSWD", "PASS", "SECRET", "TOKEN", "KEY", "PRIVATE", "CREDENTIAL", "AUTH", "SALT", "DSN", "CERT"}

func exportCatalog(t testing.TB) *templates.Catalog {
	t.Helper()
	c, err := templates.NewCatalog(bundled.FS)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// res builds a resource: spec is {source, config}.
func res(kind domain.ResourceKind, name string, spec map[string]any, vs map[string]string) *domain.Resource {
	r := &domain.Resource{Kind: kind, Name: name, Variables: map[string]domain.Variable{}}
	if spec != nil {
		r.Spec, _ = json.Marshal(spec)
	}
	for k, v := range vs {
		r.Variables[k] = domain.Variable{Value: v}
	}
	return r
}

func image(img string, cfg map[string]any) map[string]any {
	if cfg == nil {
		cfg = map[string]any{}
	}
	return map[string]any{"source": map[string]any{"image": img}, "config": cfg}
}

func docOf(rs map[string]*domain.Resource) *domain.Document {
	d := domain.NewDocument()
	maps.Copy(d.Resources, rs)
	return d
}

func export(t *testing.T, d *domain.Document, ids []string, o templates.ExportOptions) *templates.Exported {
	t.Helper()
	o.Services = ids
	if o.SecretWords == nil {
		o.SecretWords = secretWords
	}
	x, err := templates.Export(d, o)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func note(ns []templates.ExportNote, kind string) *templates.ExportNote {
	for i := range ns {
		if ns[i].Kind == kind {
			return &ns[i]
		}
	}
	return nil
}

func secret(x *templates.Exported, name string) *templates.SecretFinding {
	for i := range x.Secrets {
		if x.Secrets[i].Name == name {
			return &x.Secrets[i]
		}
	}
	return nil
}

func mustLoad(t *testing.T, src string) *templates.Template {
	t.Helper()
	tpl, err := templates.Load([]byte(src), "x")
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	return tpl
}

// Edge case 1: a reference to a service that wasn't selected becomes an input, with a warning.
func TestDanglingReference(t *testing.T) {
	d := docOf(map[string]*domain.Resource{
		"res_web": res(domain.KindService, "Web", image("nginx:1", nil), map[string]string{"DATABASE_URL": "${{ Postgres.DATABASE_URL }}", "API": "http://${{ Api.KILD_PRIVATE_DOMAIN }}:3000", "SELF": "${{ PORT }}", "PORT": "80"}),
		"res_pg":  res(domain.KindDatabase, "Postgres", image("postgres:17", nil), nil),
		"res_api": res(domain.KindService, "Api", image("node:22", nil), nil),
	})
	x := export(t, d, []string{"res_web", "res_api"}, templates.ExportOptions{})
	w := note(x.Warnings, "dangling_reference")
	if w == nil || w.Key != "DATABASE_URL" || !strings.Contains(w.Detail, "Postgres") {
		t.Fatalf("warning: %+v", x.Warnings)
	}
	tpl := mustLoad(t, x.Source)
	if len(tpl.Inputs) != 1 || tpl.Inputs[0].Name != "WEB_DATABASE_URL" || !tpl.Inputs[0].Required {
		t.Errorf("inputs: %+v", tpl.Inputs)
	}
	if !strings.Contains(x.Source, "DATABASE_URL: ${WEB_DATABASE_URL}") || !strings.Contains(x.Source, "${{ api.KILD_PRIVATE_DOMAIN }}") || !strings.Contains(x.Source, "SELF: ${{ PORT }}") {
		t.Errorf("source:\n%s", x.Source)
	}
	p, err := templates.Render(tpl, templates.RenderInput{Values: map[string]string{"WEB_DATABASE_URL": "postgres://elsewhere"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.Resources {
		if r.Name != "Web" {
			continue
		}
		if v := r.Variables; v["API"] != "http://${{ Api.KILD_PRIVATE_DOMAIN }}:3000" || v["DATABASE_URL"] != "postgres://elsewhere" {
			t.Errorf("rendered: %+v", v)
		}
	}
}

// Edge case 2: no literal secret reaches the file unless kept; sealed ones never.
func TestSecretsNotExported(t *testing.T) {
	const random = "q8Zt4LmP2vXc9RbN7wKs3HdY6gJf1TaE"
	const hexKey = "9f86d081884c7d659a2feaa0c55ad015"
	web := res(domain.KindService, "Web", image("nginx:1", nil), map[string]string{
		"SESSION_SECRET": random, "STRIPE_KEY": "sk_live_short", "HASH": hexKey, "LOG_LEVEL": "info", "PUBLIC_URL": "https://example.com/" + random[:4]})
	web.Variables["API_TOKEN"] = domain.Variable{Value: "c2VhbGVkLWNpcGhlcnRleHQ=", Sealed: true}
	web.Variables["VAULT"] = domain.Variable{SecretRef: "vault:kv/app#token"}
	d := docOf(map[string]*domain.Resource{"res_web": web})
	d.SharedVariables = map[string]domain.Variable{"SMTP_PASSWORD": {Value: "hunter22"}}
	web.SharedVariables = []string{"SMTP_PASSWORD"}

	x := export(t, d, []string{"res_web"}, templates.ExportOptions{})
	for _, leak := range []string{random, hexKey, "sk_live_short", "c2VhbGVkLWNpcGhlcnRleHQ=", "vault:kv", "hunter22"} {
		if strings.Contains(x.Source, leak) {
			t.Errorf("%q leaked:\n%s", leak, x.Source)
		}
	}
	for name, want := range map[string][2]string{
		"SESSION_SECRET": {templates.WhyName, templates.ChoiceGenerate}, "STRIPE_KEY": {templates.WhyName, templates.ChoiceInput},
		"HASH": {templates.WhyEntropy, templates.ChoiceGenerate}, "API_TOKEN": {templates.WhySealed, templates.ChoiceInput},
		"VAULT": {templates.WhySealed, templates.ChoiceInput}, "SMTP_PASSWORD": {templates.WhyName, templates.ChoiceInput},
	} {
		f := secret(x, name)
		if f == nil || f.Why != want[0] || f.Choice != want[1] {
			t.Errorf("%s: %+v, want %v", name, f, want)
		}
	}
	if f := secret(x, "API_TOKEN"); slices.Contains(f.Choices, templates.ChoiceKeep) {
		t.Errorf("keep offered for a sealed value: %+v", f)
	}
	if !strings.Contains(x.Source, `${{ secret(32) }}`) || !strings.Contains(x.Source, `${{ secret(32, "0123456789abcdef") }}`) || !strings.Contains(x.Source, "LOG_LEVEL: info") {
		t.Errorf("source:\n%s", x.Source)
	}
	if note(x.Warnings, "shared_variable") == nil {
		t.Errorf("shared variable note missing: %+v", x.Warnings)
	}

	// keep writes a plain secret (with a warning); keep on a sealed value is refused.
	x = export(t, d, []string{"res_web"}, templates.ExportOptions{Secrets: map[string]string{"res_web/STRIPE_KEY": "keep", "res_web/API_TOKEN": "keep", "res_web/SESSION_SECRET": "input"}})
	if !strings.Contains(x.Source, "sk_live_short") || note(x.Warnings, "secret_kept") == nil {
		t.Errorf("keep: %+v\n%s", x.Warnings, x.Source)
	}
	if strings.Contains(x.Source, "c2VhbGVk") || note(x.Warnings, "sealed_kept") == nil {
		t.Errorf("sealed keep must not write it: %+v", x.Warnings)
	}
	if f := secret(x, "SESSION_SECRET"); f.Choice != templates.ChoiceInput || f.Input != "WEB_SESSION_SECRET" || strings.Contains(x.Source, random) {
		t.Errorf("input: %+v", f)
	}
	tpl := mustLoad(t, x.Source)
	for _, in := range tpl.Inputs {
		if in.Type != templates.TypeSecret || !in.Required || in.Description == "" {
			t.Errorf("input %+v: a secret input is a required secret with a description", in)
		}
	}
}

// Generated passwords of a bundled template are generated again (Railway's ${{ secret() }}).
func TestGeneratedPasswords(t *testing.T) {
	c := exportCatalog(t)
	d := stageTemplate(t, c, "postgres", nil)
	var pg string
	for id, r := range d.Resources {
		if r.Kind == domain.KindDatabase {
			pg = id
		}
	}
	pw := d.Resources[pg].Variables["POSTGRES_PASSWORD"].Value
	x := export(t, d, []string{pg}, templates.ExportOptions{Catalog: c})
	if f := secret(x, "POSTGRES_PASSWORD"); f == nil || f.Why != templates.WhyGenerated || f.Choice != templates.ChoiceGenerate || strings.Contains(x.Source, pw) {
		t.Fatalf("finding %+v\n%s", f, x.Source)
	}
	if !strings.Contains(x.Source, "secret(") || strings.Contains(x.Source, "kind: database") {
		t.Errorf("the bundled database is adopted again, its password generated:\n%s", x.Source)
	}
}

// Edge case 3: a secret file (sealed, or a key by its content) becomes an input.
func TestSecretFile(t *testing.T) {
	web := res(domain.KindService, "Web", image("nginx:1", nil), map[string]string{"CONF": "x"})
	web.Files = []domain.FileMount{
		{ID: "f1", Path: "/etc/tls/key.pem", Content: "sealed-bytes", Sealed: true},
		{ID: "f2", Path: "/etc/app/id_rsa", Content: "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n"},
		{ID: "f3", Path: "/etc/nginx/conf.d/app.conf", Content: "listen 80;\nset $x 1;\n"},
		{ID: "f4", Path: "/etc/app/from-var", Variable: "CONF"},
		{ID: "f5", Path: "/usr/share/logo.png", Content: "iVBORw0KGgo=", Encoding: "base64"},
	}
	x := export(t, docOf(map[string]*domain.Resource{"res_web": web}), []string{"res_web"}, templates.ExportOptions{})
	if strings.Contains(x.Source, "sealed-bytes") || strings.Contains(x.Source, "b3BlbnNzaC1") || strings.Contains(x.Source, "iVBORw0KGgo") {
		t.Fatalf("secret or binary content leaked:\n%s", x.Source)
	}
	if f := secret(x, "/etc/tls/key.pem"); f == nil || f.Why != templates.WhySealed || f.Input == "" {
		t.Errorf("sealed file: %+v", f)
	}
	if f := secret(x, "/etc/app/id_rsa"); f == nil || f.Why != templates.WhyContent || f.Choice != templates.ChoiceInput {
		t.Errorf("key file: %+v", f)
	}
	if note(x.Omitted, "file_binary") == nil {
		t.Errorf("binary file note: %+v", x.Omitted)
	}
	tpl := mustLoad(t, x.Source)
	vals := map[string]string{}
	for _, in := range tpl.Inputs {
		vals[in.Name] = "secret-value"
	}
	p, err := templates.Render(tpl, templates.RenderInput{Values: vals})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range p.Resources[0].Files {
		files[f.Path] = f.Content
	}
	if files["/etc/nginx/conf.d/app.conf"] != "listen 80;\nset $x 1;\n" || files["/etc/tls/key.pem"] != "secret-value" || files["/etc/app/from-var"] != "${{ CONF }}" {
		t.Errorf("files after render: %+v", files)
	}
}

// Edge case 4: a service deployed from an upload is left out, with the reason.
func TestUploadService(t *testing.T) {
	d := docOf(map[string]*domain.Resource{
		"res_up":   res(domain.KindService, "Site", map[string]any{"source": map[string]any{"repo": "my-site"}}, nil),
		"res_git":  res(domain.KindService, "Api", map[string]any{"source": map[string]any{"repo": "github.com/acme/api", "branch": "main"}, "config": map[string]any{"rootDirectory": "services/api"}}, nil),
		"res_bare": res(domain.KindService, "Empty", nil, nil),
	})
	x := export(t, d, []string{"res_up", "res_git", "res_bare"}, templates.ExportOptions{})
	n := note(x.Omitted, "upload_source")
	if n == nil || n.Resource != "Site" || !strings.Contains(n.Detail, "git repository") {
		t.Errorf("upload: %+v", x.Omitted)
	}
	if note(x.Omitted, "no_source") == nil {
		t.Errorf("no source: %+v", x.Omitted)
	}
	tpl := mustLoad(t, x.Source)
	p, err := templates.Render(tpl, templates.RenderInput{})
	if err != nil || len(p.Resources) != 1 || p.Resources[0].Git == nil || p.Resources[0].Git.Repo != "github.com/acme/api" || p.Resources[0].Git.Ref != "main" || p.Resources[0].Git.Dir != "services/api" {
		t.Errorf("git service: %+v %v\n%s", p, err, x.Source)
	}
	if _, err := templates.Export(docOf(map[string]*domain.Resource{"res_up": d.Resources["res_up"]}), templates.ExportOptions{Services: []string{"res_up"}}); err == nil {
		t.Error("an export of only an upload must fail: there is nothing to put in it")
	}
}

// Edge case 5: a private registry image is exported without credentials, with a warning; digests pin when asked.
func TestPrivateImage(t *testing.T) {
	d := docOf(map[string]*domain.Resource{
		"res_a": res(domain.KindService, "App", image("registry.acme.dev:5000/team/app:2.1", nil), nil),
		"res_b": res(domain.KindService, "Hub", image("library/nginx:1.27", nil), nil),
		"res_c": res(domain.KindService, "Ghcr", image("ghcr.io/acme/tool", nil), nil),
	})
	x := export(t, d, []string{"res_a", "res_b", "res_c"}, templates.ExportOptions{Pin: "digest", Digests: map[string]string{"res_a": "sha256:" + strings.Repeat("ab", 32)}})
	var hosts []string
	for _, w := range x.Warnings {
		if w.Kind == "private_image" {
			hosts = append(hosts, w.Resource)
			if !strings.Contains(w.Detail, "registry.mirror.logins") {
				t.Errorf("fix missing: %s", w.Detail)
			}
		}
	}
	sort.Strings(hosts)
	if !slices.Equal(hosts, []string{"App", "Ghcr"}) {
		t.Errorf("private image warnings: %v", hosts)
	}
	if x.Pin != "digest" {
		t.Errorf("pin = %q", x.Pin)
	}
	if !strings.Contains(x.Source, "registry.acme.dev:5000/team/app:2.1@sha256:abab") || note(x.Warnings, "digest_unknown") == nil {
		t.Errorf("digest pin:\n%s\n%+v", x.Source, x.Warnings)
	}
	if strings.Contains(strings.ToLower(x.Source), "password") || strings.Contains(x.Source, "auth") {
		t.Errorf("credentials in the file:\n%s", x.Source)
	}
}

// Edge case 6: custom domains are dropped, generated ones kept as x-kild.domains, proxies keep their port only.
func TestDomains(t *testing.T) {
	d := docOf(map[string]*domain.Resource{
		"res_web": res(domain.KindService, "Web", image("nginx:1", map[string]any{"domains": []any{
			map[string]any{"kind": "generated", "host": "web-x7k2.kild.example", "port": 8080},
			map[string]any{"kind": "custom", "host": "shop.example.com", "port": 8080},
			map[string]any{"kind": "generated", "host": "admin-x7k2.kild.example", "port": 8080, "targetPort": 9000},
			map[string]any{"kind": "tcp", "host": "tcp.kild.example", "port": 5432, "publicPort": 31001},
			map[string]any{"kind": "generated", "host": "ts.example", "port": 8080, "exposure": "cmp_ts"},
		}}), map[string]string{"PORT": "8080"}),
	})
	x := export(t, d, []string{"res_web"}, templates.ExportOptions{})
	for _, host := range []string{"web-x7k2", "shop.example.com", "admin-x7k2", "tcp.kild.example", "31001", "ts.example"} {
		if strings.Contains(x.Source, host) {
			t.Errorf("%s is environment-specific:\n%s", host, x.Source)
		}
	}
	tpl := mustLoad(t, x.Source)
	var got []string
	for _, dm := range tpl.Services[0].Domains {
		got = append(got, fmt.Sprintf("%s:%d", dm.Kind, dm.Port))
	}
	if !slices.Equal(got, []string{"http:8080", "http:9000", "tcp:5432"}) {
		t.Errorf("domains: %v", got)
	}
	n := 0
	for _, o := range x.Omitted {
		if o.Kind == "custom_domain" {
			n++
		}
	}
	if n != 2 || note(x.Warnings, "public_port") == nil {
		t.Errorf("notes: %+v %+v", x.Omitted, x.Warnings)
	}
}

// Edge case 7: names with YAML syntax and multi-line values survive the file and Compose interpolation.
func TestYAMLEscaping(t *testing.T) {
	tricky := map[string]string{
		"MULTI":   "line one\nline two: still text\n  indented # not a comment\n",
		"DOLLAR":  "cost $5 and ${HOME} and $$",
		"QUOTES":  `say "hi" and 'bye'`,
		"COLON":   "key: value",
		"YES":     "yes",
		"NUM":     "0012",
		"EMPTY":   "",
		"TRAIL":   "ends with space \nand tab\t",
		"ANCHOR":  "&anchor *alias !tag",
		"BRACKET": "[1, 2] {a: b}",
		"HASH":    "#notacomment",
		"UNICODE": "héllo · 世界",
	}
	const cmd = `sh -c 'echo "$PORT" && exec nginx -g "daemon off;"'`
	web := res(domain.KindService, `Web: "app" #1`, image("nginx:1", map[string]any{"startCommand": cmd}), tricky)
	web.Group = "Front: end"
	x := export(t, docOf(map[string]*domain.Resource{"res_web": web}), []string{"res_web"}, templates.ExportOptions{Title: "My: \"title\"", Description: "line\nbreak"})
	tpl := mustLoad(t, x.Source)
	p, err := templates.Render(tpl, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	r := p.Resources[0]
	for k, v := range tricky {
		if r.Variables[k] != v {
			t.Errorf("%s = %q, want %q\n%s", k, r.Variables[k], v, x.Source)
		}
	}
	if r.Name != `Web: "app" #1` || r.Group != "Front: end" || r.Config["startCommand"] != cmd {
		t.Errorf("name %q group %q command %q", r.Name, r.Group, r.Config["startCommand"])
	}
	if tpl.Title != `My: "title"` {
		t.Errorf("title %q", tpl.Title)
	}
}

// Edge case 8: two names that make the same Compose key get unique keys, and references follow.
func TestKeyCollision(t *testing.T) {
	// Four names that make the same key, my-app. (Names that differ only by
	// case are one name to Kild's references, so they aren't used here.)
	d := docOf(map[string]*domain.Resource{
		"res_1": res(domain.KindService, "My App", image("a:1", nil), map[string]string{"UP": "${{ my_app.KILD_PRIVATE_DOMAIN }}"}),
		"res_2": res(domain.KindService, "my_app", image("b:1", nil), nil),
		"res_3": res(domain.KindService, "MY.APP!", image("c:1", nil), nil),
		"res_4": res(domain.KindBucket, "my-app", map[string]any{"config": map[string]any{"publicRead": true}}, nil),
	})
	x := export(t, d, []string{"res_1", "res_2", "res_3", "res_4"}, templates.ExportOptions{})
	keys := slices.Sorted(maps.Values(x.Keys))
	if !slices.Equal(keys, []string{"my-app", "my-app-2", "my-app-3", "my-app-4"}) {
		t.Fatalf("keys: %v", x.Keys)
	}
	if !strings.Contains(x.Source, "${{ "+x.Keys["res_2"]+".KILD_PRIVATE_DOMAIN }}") {
		t.Errorf("the reference doesn't follow my_app's key %s:\n%s", x.Keys["res_2"], x.Source)
	}
	tpl := mustLoad(t, x.Source)
	p, err := templates.Render(tpl, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	up, target := "", ""
	for _, r := range p.Resources {
		names[r.Name] = true
		if v, ok := r.Variables["UP"]; ok {
			up = v
		}
		if r.Image == "b:1" {
			target = r.Name
		}
	}
	if len(names) != 4 {
		t.Errorf("names: %v", names)
	}
	if target == "" || up != "${{ "+target+".KILD_PRIVATE_DOMAIN }}" {
		t.Errorf("reference %q, want one to %q", up, target)
	}
}

// Edge case 9: an empty selection is refused.
func TestEmptySelection(t *testing.T) {
	_, err := templates.Export(domain.NewDocument(), templates.ExportOptions{})
	if err != templates.ErrEmptySelection {
		t.Errorf("err = %v", err)
	}
	_, err = templates.Export(domain.NewDocument(), templates.ExportOptions{Services: []string{"res_gone"}})
	if err == nil || !strings.Contains(err.Error(), "res_gone") {
		t.Errorf("unknown id: %v", err)
	}
}

// Kinds a template can't express are listed as not included, with why.
func TestUnsupportedKinds(t *testing.T) {
	rs := map[string]*domain.Resource{"res_web": res(domain.KindService, "Web", image("nginx:1", nil), nil)}
	kinds := []domain.ResourceKind{domain.KindStatic, domain.KindQueue, domain.KindKV, domain.KindFunction, domain.KindCron, domain.KindSandbox}
	ids := []string{"res_web"}
	for _, k := range kinds {
		rs["res_"+string(k)] = res(k, "My "+string(k), nil, nil)
		ids = append(ids, "res_"+string(k))
	}
	x := export(t, docOf(rs), ids, templates.ExportOptions{})
	got := map[string]bool{}
	for _, o := range x.Omitted {
		if o.Kind == "kind_unsupported" && strings.Contains(o.Detail, "isn't in the template") {
			got[o.ResourceID] = true
		}
	}
	if len(got) != len(kinds) {
		t.Errorf("not included: %+v", x.Omitted)
	}
}

// Edge case 14: an access policy (and its password and machine tokens) never reaches the file.
func TestAccessSecrets(t *testing.T) {
	web := res(domain.KindService, "Admin", image("nginx:1", map[string]any{"access": map[string]any{
		"protected": true, "methods": map[string]any{"password": true, "tokens": true, "kild": map[string]any{"allow": []any{"ops@acme.dev"}}}}, "healthcheckPath": "/up"}), nil)
	web.Variables["ACCESS_TOKEN"] = domain.Variable{Value: "kat_" + strings.Repeat("x9Z", 12)}
	x := export(t, docOf(map[string]*domain.Resource{"res_web": web}), []string{"res_web"}, templates.ExportOptions{})
	if strings.Contains(x.Source, "ops@acme.dev") || strings.Contains(x.Source, "protected") || strings.Contains(x.Source, "kat_") {
		t.Fatalf("access policy or token in the file:\n%s", x.Source)
	}
	n := note(x.Omitted, "access_policy")
	if n == nil || !strings.Contains(n.Detail, "starts public") || !strings.Contains(n.Detail, "never exported") {
		t.Errorf("access note: %+v", x.Omitted)
	}
	if f := secret(x, "ACCESS_TOKEN"); f == nil || f.Choice == templates.ChoiceKeep {
		t.Errorf("token: %+v", f)
	}
	if tpl := mustLoad(t, x.Source); tpl.Inputs[0].Type != templates.TypeSecret {
		t.Errorf("inputs: %+v", tpl.Inputs)
	}
	if !strings.Contains(x.Source, "healthcheckPath: /up") {
		t.Errorf("carried setting missing:\n%s", x.Source)
	}
}

// x-kild.config takes only the allow-listed settings.
func TestConfigAllowList(t *testing.T) {
	_, err := templates.Load([]byte("services:\n  web:\n    image: nginx\n    x-kild:\n      config:\n        access: {protected: false}\n"), "x")
	if err == nil || !strings.Contains(err.Error(), "x-kild.config.access") {
		t.Errorf("err = %v", err)
	}
	tpl := mustLoad(t, "services:\n  web:\n    image: nginx\n    command: run\n    x-kild:\n      config:\n        healthcheckPath: /health\n        watchPaths: [src/**]\n")
	p, err := templates.Render(tpl, templates.RenderInput{})
	if err != nil || p.Resources[0].Config["healthcheckPath"] != "/health" || p.Resources[0].Config["startCommand"] != "run" {
		t.Errorf("render: %+v %v", p.Resources[0].Config, err)
	}
}

// ---- the round trip ----

// stageTemplate renders a bundled template and stages it the way the API does (stagePlan), into a new document.
func stageTemplate(t testing.TB, c *templates.Catalog, id string, values map[string]string) *domain.Document {
	t.Helper()
	p, err := templates.Render(c.Get(id), templates.RenderInput{Values: values, Adopt: c.Adopt, VolumeSize: 5 << 30})
	if err != nil {
		t.Fatal(err)
	}
	d := domain.NewDocument()
	stagePlan(t, d, p, id)
	return d
}

// stagePlan mirrors core/api's stagePlan for what the document gets.
func stagePlan(t testing.TB, d *domain.Document, p *templates.Plan, prefix string) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for i, r := range p.Resources {
		ids[r.Key] = fmt.Sprintf("res_%s_%02d", prefix, i)
	}
	for _, r := range p.Resources {
		cfg := maps.Clone(r.Config)
		if cfg == nil {
			cfg = map[string]any{}
		}
		if len(r.Domains) > 0 {
			var ds []any
			for _, dm := range r.Domains {
				kind := dm.Kind
				if kind == "http" {
					kind = "generated"
				}
				ds = append(ds, map[string]any{"kind": kind, "host": "made-" + r.Key, "port": dm.Port})
			}
			cfg["domains"] = ds
		}
		sp := map[string]any{"config": cfg}
		switch {
		case r.Git != nil:
			sp["source"] = map[string]any{"repo": r.Git.Repo, "branch": r.Git.Ref}
		case r.Image != "":
			sp["source"] = map[string]any{"image": r.Image}
		}
		if r.Meta != nil {
			sp["template"] = r.Meta
		}
		out := &domain.Resource{Kind: r.Kind, Name: r.Name, Icon: r.Icon, Group: r.Group, Variables: map[string]domain.Variable{}}
		out.Spec, _ = json.Marshal(sp)
		for k, v := range r.Variables {
			val, err := vars.ExpandFunctions(v)
			if err != nil {
				t.Fatal(err)
			}
			out.Variables[k] = domain.Variable{Value: val}
		}
		for _, m := range r.Mounts {
			out.Volumes = append(out.Volumes, domain.VolumeAttachment{Volume: ids[m.Volume], MountPath: m.Path, ReadOnly: m.ReadOnly})
		}
		for i, f := range r.Files {
			out.Files = append(out.Files, domain.FileMount{ID: fmt.Sprintf("file_%d", i), Path: f.Path, Content: f.Content})
		}
		for _, k := range r.DependsOn {
			if c, ok := r.Conditions[k]; ok {
				out.DependsOn = append(out.DependsOn, domain.Dependency{Service: ids[k], Condition: c})
			}
		}
		if len(out.Variables) == 0 {
			out.Variables = nil
		}
		d.Resources[ids[r.Key]] = out
	}
	return ids
}

type shape struct {
	Kind, Source, Group, Engine string
	Icon                        domain.Icon
	Config                      map[string]any
	Vars                        map[string]string
	Mounts                      map[string]float64
	Files                       map[string]string
	Domains                     []string
	Deps                        []string
}

// shapes is a document as a template keeps it: by resource name, without
// ids, hosts or volume names, with secret values (masked) only checked for presence.
func shapes(d *domain.Document, secret map[string]bool) map[string]shape {
	out := map[string]shape{}
	for _, r := range d.Resources {
		if r.Kind == domain.KindVolume {
			continue
		}
		var sp struct {
			Source   struct{ Image, Repo, Branch string }
			Config   map[string]any
			Template *struct{ Engine string }
		}
		_ = json.Unmarshal(r.Spec, &sp)
		s := shape{Kind: string(r.Kind), Group: r.Group, Icon: r.Icon, Vars: map[string]string{}, Mounts: map[string]float64{}, Files: map[string]string{}, Config: map[string]any{}}
		img, _, _ := strings.Cut(sp.Source.Image, "@")
		s.Source = img + sp.Source.Repo + "#" + sp.Source.Branch
		if sp.Template != nil {
			s.Engine = sp.Template.Engine
		}
		for k, v := range sp.Config {
			if k != "domains" {
				s.Config[k] = v
			}
		}
		if ds, _ := sp.Config["domains"].([]any); ds != nil {
			for _, x := range ds {
				m := x.(map[string]any)
				if m["kind"] == "custom" || m["exposure"] != nil {
					continue
				}
				port := m["port"]
				if tp, ok := m["targetPort"]; ok {
					port = tp
				}
				s.Domains = append(s.Domains, fmt.Sprintf("%v:%v", m["kind"], port))
			}
			sort.Strings(s.Domains)
		}
		for k, v := range r.Variables {
			s.Vars[k] = v.Value
			if secret[r.Name+"/"+k] || v.Sealed {
				s.Vars[k] = "<secret>"
			}
		}
		for _, a := range r.Volumes {
			var vs struct{ Config struct{ SizeBytes float64 } }
			_ = json.Unmarshal(d.Resources[a.Volume].Spec, &vs)
			s.Mounts[a.MountPath] = vs.Config.SizeBytes
		}
		for _, f := range r.Files {
			c := f.Content
			if f.Variable != "" {
				c = "${{ " + f.Variable + " }}"
			}
			if f.Sealed || secret[r.Name+"/file:"+f.Path] {
				c = "<secret>"
			}
			s.Files[f.Path] = c
		}
		for _, dep := range r.DependsOn {
			s.Deps = append(s.Deps, d.Resources[dep.Service].Name+":"+dep.Condition)
		}
		sort.Strings(s.Deps)
		out[r.Name] = s
	}
	return out
}

// roundTrip exports every resource of d, loads and renders the file with
// values for its inputs, stages it into an empty document and returns both shapes.
func roundTrip(t testing.TB, c *templates.Catalog, d *domain.Document, o templates.ExportOptions) (want, got map[string]shape) {
	t.Helper()
	for id, r := range d.Resources {
		if r.Kind != domain.KindVolume {
			o.Services = append(o.Services, id)
		}
	}
	o.Catalog, o.SecretWords = c, secretWords
	x, err := templates.Export(d, o)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := templates.Load([]byte(x.Source), "x")
	if err != nil {
		t.Fatalf("%v\n%s", err, x.Source)
	}
	values := map[string]string{}
	for _, in := range tpl.Inputs {
		values[in.Name] = "typed-" + in.Name
	}
	p, err := templates.Render(tpl, templates.RenderInput{Values: values, Adopt: c.Adopt, VolumeSize: 5 << 30})
	if err != nil {
		t.Fatalf("%v\n%s", err, x.Source)
	}
	back := domain.NewDocument()
	stagePlan(t, back, p, "back")
	secret := map[string]bool{}
	for _, f := range x.Secrets {
		secret[f.Resource+"/"+f.Name] = true
		if strings.HasPrefix(f.Name, "/") {
			secret[f.Resource+"/file:"+f.Name] = true
		}
	}
	for _, w := range x.Warnings {
		if w.Kind == "dangling_reference" {
			secret[w.Resource+"/"+w.Key] = true
		}
	}
	return shapes(d, secret), shapes(back, secret)
}

// Edge case 10: export, render, stage: the same project apart from ids and secrets.
func TestExportRoundTrip(t *testing.T) {
	c := exportCatalog(t)
	fixtures := map[string]func() *domain.Document{
		"postgres": func() *domain.Document { return stageTemplate(t, c, "postgres", nil) },
		"redis":    func() *domain.Document { return stageTemplate(t, c, "redis", nil) },
		"shop":     func() *domain.Document { return shop(t, c) },
	}
	for _, id := range []string{"n8n", "umami", "plausible", "ghost", "minio"} { // app stacks with several services, volumes and references
		if c.Get(id) != nil {
			fixtures[id] = func() *domain.Document { return stageTemplate(t, c, id, nil) }
		}
	}
	for name, mk := range fixtures {
		t.Run(name, func(t *testing.T) {
			want, got := roundTrip(t, c, mk(), templates.ExportOptions{})
			for n, w := range want {
				g, ok := got[n]
				if !ok {
					t.Errorf("%s missing after the round trip (have %v)", n, slices.Sorted(maps.Keys(got)))
					continue
				}
				wj, _ := json.MarshalIndent(w, "", " ")
				gj, _ := json.MarshalIndent(g, "", " ")
				if string(wj) != string(gj) {
					t.Errorf("%s differs:\nwant %s\ngot  %s", n, wj, gj)
				}
			}
			if len(got) != len(want) {
				t.Errorf("resources: want %v, got %v", slices.Sorted(maps.Keys(want)), slices.Sorted(maps.Keys(got)))
			}
		})
	}
}

// shop is a hand-made project: a web service wired to a bundled Postgres, with
// a volume, a file, a carried setting, a group and a dependency.
func shop(t testing.TB, c *templates.Catalog) *domain.Document {
	d := stageTemplate(t, c, "postgres", nil)
	var pg, vol string
	for id, r := range d.Resources {
		switch r.Kind {
		case domain.KindDatabase:
			pg = id
		case domain.KindVolume:
			vol = id
		}
	}
	_ = vol
	web := res(domain.KindService, "Web", image("nginx:1.27", map[string]any{"startCommand": "nginx -g 'daemon off;'", "replicas": 2.0, "healthcheckPath": "/health",
		"memoryLimit": 536870912.0, "cpuLimit": 0.5, "runAsUser": "1000",
		"domains": []any{map[string]any{"kind": "generated", "host": "web-x.kild.example", "port": 8080.0}}}),
		map[string]string{"PORT": "8080", "DATABASE_URL": "${{ Postgres.DATABASE_URL }}", "GREETING": "hi $USER", "SESSION_SECRET": "q8Zt4LmP2vXc9RbN7wKs3HdY6gJf1TaE"})
	web.Group = "Frontend"
	web.Icon = domain.Icon{Kind: domain.IconLucide, Value: "globe"}
	web.Files = []domain.FileMount{{ID: "f1", Path: "/etc/nginx/conf.d/default.conf", Content: "server { listen ${{ PORT }}; }\n"}}
	web.DependsOn = []domain.Dependency{{Service: pg, Condition: "healthy"}}
	d.Resources["res_web"] = web
	d.Resources["res_webdata"] = res(domain.KindVolume, "web-data", map[string]any{"config": map[string]any{"sizeBytes": float64(2 << 30)}}, nil)
	web.Volumes = []domain.VolumeAttachment{{Volume: "res_webdata", MountPath: "/var/cache/nginx"}}
	files := res(domain.KindBucket, "Uploads", map[string]any{"config": map[string]any{"publicRead": true, "maxBytes": float64(1 << 30)}}, nil)
	d.Resources["res_files"] = files
	web.Variables["S3_ENDPOINT"] = domain.Variable{Value: "${{ Uploads.ENDPOINT }}"}
	return d
}

// Edge case 15: two hundred services export well under a second.
func BenchmarkExport(b *testing.B) {
	c := exportCatalog(b)
	d := bigDoc(200)
	var ids []string
	for id := range d.Resources {
		ids = append(ids, id)
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := templates.Export(d, templates.ExportOptions{Services: ids, Catalog: c, SecretWords: secretWords}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestExportLargeUnderASecond(t *testing.T) {
	c := exportCatalog(t)
	d := bigDoc(200)
	var ids []string
	for id := range d.Resources {
		ids = append(ids, id)
	}
	best, x := time.Hour, (*templates.Exported)(nil)
	for range 5 { // the best of five: other tests share the machine
		start := time.Now()
		var err error
		if x, err = templates.Export(d, templates.ExportOptions{Services: ids, Catalog: c, SecretWords: secretWords}); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(start))
	}
	if best > time.Second {
		t.Errorf("200 services took %v", best)
	}
	if len(x.Keys) < 200 {
		t.Errorf("keys: %d", len(x.Keys))
	}
}

func bigDoc(n int) *domain.Document {
	d := domain.NewDocument()
	for i := range n {
		vs := map[string]string{"PORT": "8080", "NEXT": fmt.Sprintf("http://${{ svc-%d.KILD_PRIVATE_DOMAIN }}", (i+1)%n), "API_KEY": fmt.Sprintf("k%dq8Zt4LmP2vXc9RbN7wKs3HdY", i)}
		for j := range 10 {
			vs[fmt.Sprintf("SETTING_%d", j)] = fmt.Sprintf("value %d", j)
		}
		d.Resources[fmt.Sprintf("res_%03d", i)] = res(domain.KindService, fmt.Sprintf("svc-%d", i), image("nginx:1", map[string]any{"replicas": 2.0}), vs)
	}
	return d
}
