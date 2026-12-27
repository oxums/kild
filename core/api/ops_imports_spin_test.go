package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
)

// spinRegistry is a registry called reg.test with the starter component as acme/foo:1.0.0, behind a login when login is set.
// publish puts another one in its place.
func spinRegistry(t *testing.T, h *harness, login bool) (publish func(wasm []byte)) {
	t.Helper()
	var wasm atomic.Pointer[[]byte]
	publish = func(b []byte) { wasm.Store(&b) }
	publish(functions.StarterWasm)
	digest := func(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); login && (u != "me" || p != "pw") {
			w.Header().Set("WWW-Authenticate", `Basic realm="reg"`)
			w.WriteHeader(401)
			return
		}
		wasm := *wasm.Load()
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/acme/foo/manifests/"):
			manifest, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
				"config": map[string]any{"mediaType": "application/vnd.wasm.config.v0+json", "digest": digest([]byte("{}")), "size": 2},
				"layers": []any{map[string]any{"mediaType": "application/wasm", "digest": digest(wasm), "size": len(wasm)}}})
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", digest(manifest))
			_, _ = w.Write(manifest)
		case r.URL.Path == "/v2/acme/foo/blobs/"+digest(wasm):
			_, _ = w.Write(wasm)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	set(t, h, "registry.mirror.upstreams", []any{map[string]any{"name": "reg.test", "url": srv.URL, "enabled": true}})
	return publish
}

func set(t *testing.T, h *harness, key string, v any) {
	t.Helper()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		t.Fatal(key, err)
	}
}

const spinApp = `spin_manifest_version = 2
[application]
name = "Shop"
[variables]
region = { default = "eu" }
api_key = { secret = true, default = "hunter2" }
db_url = { required = true, secret = true }
[[trigger.http]]
route = "/..."
component = "web"
[[trigger.http]]
route = "/api/:id"
component = "api"
[[trigger.cron]]
cron_expression = "0 */5 * * * *"
component = "api"
[component.web]
source = { registry = "reg.test", package = "acme:foo", version = "1.0.0" }
key_value_stores = ["default"]
[component.api]
source = { registry = "reg.test", package = "acme:foo", version = "1.0.0" }
allowed_outbound_hosts = ["https://example.com", "postgres://*:*"]
key_value_stores = ["default"]
[component.api.variables]
region = "{{ region }}"
key = "{{ api_key }}"
db = "{{ db_url }}"
`

func spinRow(t *testing.T, p *api.SpinImportPreview, key string) *api.SpinImportRow {
	t.Helper()
	i := slices.IndexFunc(p.Rows, func(r api.SpinImportRow) bool { return r.Key == key })
	if i < 0 {
		t.Fatalf("no row %s: %+v", key, p.Rows)
	}
	return &p.Rows[i]
}

// importSpin previews and applies, and returns the environment's document after the draft was applied too.
func importSpin(t *testing.T, h *harness, c *client, env string, body map[string]any) (*api.SpinImportPreview, *domain.Document) {
	t.Helper()
	var p, done api.SpinImportPreview
	body["environmentId"] = env
	delete(body, "apply")
	c.ok("POST", "/v1/imports/spin", body, &p)
	if p.Applied || p.Changeset != nil {
		t.Fatalf("a preview staged something: %+v", p)
	}
	body["apply"], body["planHash"] = true, p.PlanHash
	c.ok("POST", "/v1/imports/spin", body, &done)
	if !done.Applied || done.Changeset == nil {
		t.Fatalf("not applied: %+v", done)
	}
	return &p, commit(t, h, c, env)
}

func commit(t *testing.T, h *harness, c *client, env string) *domain.Document {
	t.Helper()
	c.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	rev, err := h.st.GetRevision(context.Background(), env, 0)
	if err != nil {
		t.Fatal(err)
	}
	return rev.Document
}

func named(t *testing.T, d *domain.Document, name string) (string, *domain.Resource) {
	t.Helper()
	for id, r := range d.Resources {
		if r.Name == name {
			return id, r
		}
	}
	t.Fatalf("no resource %s", name)
	return "", nil
}

func TestSpinPrivateRegistry(t *testing.T) {
	h, _ := artifactHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	spinRegistry(t, h, true)
	body := map[string]any{"environmentId": env, "manifest": spinApp}

	var p api.SpinImportPreview
	owner.ok("POST", "/v1/imports/spin", body, &p)
	r := spinRow(t, &p, "component/api")
	if r.Group != "becomes" || r.Check == nil || r.Check.State != "login" || !strings.Contains(r.Check.Text, "reg.test") || !strings.Contains(r.Check.Text, "registry.mirror.logins") {
		t.Fatalf("without the login: %+v %+v", r, r.Check)
	}

	set(t, h, "registry.mirror.logins", `{"auths":{"reg.test":{"username":"me","password":"pw"}}}`)
	owner.ok("POST", "/v1/imports/spin", body, &p)
	if r = spinRow(t, &p, "component/api"); r.Check.State != "runs" {
		t.Fatalf("with the login: %+v", r.Check)
	}
	owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": strings.ReplaceAll(spinApp, "1.0.0", "1.0.0") + "[component.gone]\nsource = { registry = \"reg.test\", package = \"acme:nope\", version = \"1.0.0\" }\n[[trigger.http]]\nroute = \"/gone\"\ncomponent = \"gone\"\n"}, &p)
	if r = spinRow(t, &p, "component/gone"); r.Group != "lost" || r.Fix == "" {
		t.Fatalf("a package that is not there: %+v", r)
	}
}

func TestSpinSecretVariables(t *testing.T) {
	h, _ := artifactHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	spinRegistry(t, h, false)

	res, raw := owner.raw("POST", "/v1/imports/spin", strings.NewReader(string(must(json.Marshal(map[string]any{"environmentId": env, "manifest": spinApp, "skip": []string{"database/postgres"}, "values": map[string]string{"db_url": "postgres://me:s3cret@db/x"}})))))
	if res.StatusCode != 200 || strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "s3cret") {
		t.Fatalf("a secret in the preview: %d %s", res.StatusCode, raw)
	}
	var p api.SpinImportPreview
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(p.Report.Notes, "\n"); len(p.Report.LeftOut) != 0 || !strings.Contains(notes, "api_key: it has no value yet") || strings.Contains(notes, "db_url") {
		t.Errorf("the report: %+v", p.Report)
	}
	var out api.SpinImportPreview
	owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": spinApp, "skip": []string{"database/postgres", "component/api"}}, &out)
	if !slices.Contains(out.Report.LeftOut, "api") {
		t.Errorf("left out: %+v", out.Report)
	}
	key := spinRow(t, &p, "variable/api_key")
	if key.Group != "needs" || !key.Value.Secret || key.Value.Required || key.Value.Filled || !strings.Contains(strings.Join(key.Notes, " "), "default") {
		t.Fatalf("a secret without a value: %+v %+v", key, key.Value)
	}
	if db := spinRow(t, &p, "variable/db_url"); db.Group != "becomes" || !db.Value.Filled {
		t.Fatalf("a secret with a value: %+v", db)
	}

	_, doc := importSpin(t, h, owner, env, map[string]any{"manifest": spinApp, "skip": []string{"database/postgres"}, "values": map[string]string{"db_url": "postgres://me:s3cret@db/x"}})
	if v := doc.SharedVariables["SHOP_API_KEY"]; !v.Sealed || v.Value != "" {
		t.Fatalf("api_key: %+v", v)
	}
	if v := doc.SharedVariables["SHOP_DB_URL"]; !v.Sealed || v.Value == "" || strings.Contains(v.Value, "s3cret") {
		t.Fatalf("db_url is not sealed: %+v", v)
	}
	if v := doc.SharedVariables["SHOP_REGION"]; v.Sealed || v.Value != "eu" {
		t.Fatalf("region: %+v", v)
	}
	if strings.Contains(string(must(json.Marshal(doc))), "hunter2") {
		t.Fatal("the default of a secret is in the environment")
	}
	_, fn := named(t, doc, "api")
	if fn.Variables["SPIN_VARIABLE_KEY"].Value != "${{ shared.SHOP_API_KEY }}" || fn.Variables["SPIN_KV_DEFAULT"].Value != "${{ shop-default.KV_URL }}" {
		t.Fatalf("variables: %+v", fn.Variables)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestSpinImportAgain(t *testing.T) {
	h, _ := artifactHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	spinRegistry(t, h, false)

	p, doc := importSpin(t, h, owner, env, map[string]any{"manifest": spinApp})
	apiID, fn := named(t, doc, "api")
	webID, web := named(t, doc, "web")
	sp := functions.Of(fn)
	if sp.Source == nil || sp.Source.Ref != "reg.test/acme/foo:1.0.0" || !slices.Equal(sp.Permissions.Net, []string{"example.com:443"}) || len(sp.Schedules) != 1 || sp.Schedules[0].Cron != "*/5 * * * *" || sp.Schedules[0].Timezone != "UTC" {
		t.Fatalf("api: %+v", sp)
	}
	if got := functions.Of(web).Permissions.Net; !slices.Equal(got, []string{"nothing.invalid"}) {
		t.Fatalf("a component that may call nobody: %v", got)
	}
	if fn.Variables["SPIN_VARIABLE_DB"].Value != "${{ Postgres.DATABASE_URL }}" || spinRow(t, p, "database/postgres").Action != "create" {
		t.Fatalf("the database: %+v", fn.Variables)
	}
	if !strings.Contains(string(web.Spec), `"service":"`+apiID+`"`) || !strings.Contains(string(web.Spec), `"kind":"generated"`) || strings.Contains(string(fn.Spec), `"generated"`) {
		t.Fatalf("web has the address and sends /api/:id on: %s", web.Spec)
	}
	count := len(doc.Resources)

	// The same again: nothing to do.
	var again api.SpinImportPreview
	owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": spinApp}, &again)
	for _, r := range again.Rows {
		if r.Action != "unchanged" && r.Action != "none" {
			t.Errorf("%s: %s, want unchanged (%v)", r.Key, r.Action, r.Notes)
		}
	}

	// People change things: a name, a variable, the hosts.
	patch := func(id string, input map[string]any) {
		t.Helper()
		owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": input}, nil)
	}
	patch(apiID, map[string]any{"name": "backend", "variables": map[string]any{"SPIN_VARIABLE_REGION": "us"}})
	commit(t, h, owner, env)
	old := again.PlanHash

	next := strings.NewReplacer(`"https://example.com"`, `"https://example.org"`, `default = "eu"`, `default = "asia"`, "*/5", "*/10").Replace(spinApp)
	next = strings.Replace(next, "[component.web]", "[component.new]\nsource = { registry = \"reg.test\", package = \"acme:foo\", version = \"1.0.0\" }\n[[trigger.http]]\nroute = \"/new\"\ncomponent = \"new\"\n[component.web]", 1)
	owner.fails(409, "import_changed", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": next, "apply": true, "planHash": old})
	p, doc = importSpin(t, h, owner, env, map[string]any{"manifest": next})
	if r := spinRow(t, p, "component/api"); r.Action != "update" || r.Title != "backend" || !strings.Contains(strings.Join(r.Notes, " "), "SPIN_VARIABLE_REGION") {
		t.Fatalf("api again: %+v", r)
	}
	if r := spinRow(t, p, "component/new"); r.Action != "create" {
		t.Fatalf("new: %+v", r)
	}
	if len(doc.Resources) != count+1 {
		t.Fatalf("%d resources, want %d: duplicates", len(doc.Resources), count+1)
	}
	fn = doc.Resources[apiID]
	if sp = functions.Of(fn); fn.Name != "backend" || fn.Variables["SPIN_VARIABLE_REGION"].Value != "us" || !slices.Equal(sp.Permissions.Net, []string{"example.org:443"}) || sp.Schedules[0].Cron != "*/10 * * * *" {
		t.Fatalf("kept and updated: %+v %+v", fn, sp)
	}
	if v := doc.SharedVariables["SHOP_REGION"]; v.Value != "asia" {
		t.Fatalf("a default nobody changed follows the file: %+v", v)
	}

	// A component that is gone is listed and stays.
	gone := strings.Replace(spinApp, "[[trigger.http]]\nroute = \"/api/:id\"\ncomponent = \"api\"\n[[trigger.cron]]\ncron_expression = \"0 */5 * * * *\"\ncomponent = \"api\"\n", "", 1)
	gone = gone[:strings.Index(gone, "[component.api]")]
	p, doc = importSpin(t, h, owner, env, map[string]any{"manifest": gone})
	if r := spinRow(t, p, "component/api"); r.Group != "lost" || r.ResourceID != apiID || doc.Resources[apiID] == nil || doc.Resources[webID] == nil {
		t.Fatalf("gone: %+v", r)
	}
}

// What is staged is what was looked at, also when somebody publishes the same version again in between.
func TestSpinPublishedAgain(t *testing.T) {
	h, _ := artifactHarness(t)
	owner := h.setupOwner()
	env := owner.project("shop").Environment.ID
	publish := spinRegistry(t, h, false)
	var p api.SpinImportPreview
	owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": spinApp}, &p)
	publish(append(slices.Clone(functions.StarterWasm), 0, 2, 1, 'x')) // a custom section: the same component to run, other bytes
	owner.fails(409, "import_changed", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": spinApp, "apply": true, "planHash": p.PlanHash})
	importSpin(t, h, owner, env, map[string]any{"manifest": spinApp})
}

func TestSpinImportRefuses(t *testing.T) {
	h, _ := artifactHarness(t)
	owner := h.setupOwner()
	pr := owner.project("shop")
	env := pr.Environment.ID
	files := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secret") }))
	defer files.Close()
	zero := strings.Repeat("0", 64)
	manifest := func(source string) string {
		return "spin_manifest_version = 2\n[application]\nname = \"a\"\n[[trigger.http]]\nroute = \"/...\"\ncomponent = \"x\"\n[component.x]\nsource = " + source + "\n"
	}
	for name, c := range map[string]struct{ source, want string }{
		"no digest":        {`{ url = "https://example.com/a.wasm", digest = "" }`, "digest"},
		"internal address": {fmt.Sprintf(`{ url = %q, digest = "sha256:%s" }`, files.URL, zero), "127.0.0.1"},
		"plain http":       {`{ url = "http://example.com/a.wasm", digest = "sha256:` + zero + `" }`, "http"},
		"a file":           {`"../../etc/x.wasm"`, "pasted manifest"},
		"no registry":      {`{ package = "acme:foo", version = "1.0.0" }`, "no registry"},
		"a bad registry":   {`{ registry = "http://x/y", package = "acme:foo", version = "1.0.0" }`, "not one Kild can read"},
	} {
		var p api.SpinImportPreview
		owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": manifest(c.source)}, &p)
		if r := spinRow(t, &p, "component/x"); r.Group != "lost" || !strings.Contains(r.Reason, c.want) || r.Fix == "" {
			t.Errorf("%s: %+v", name, r)
		}
		owner.fails(422, "import_failed", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": manifest(c.source), "apply": true, "planHash": p.PlanHash})
		var f api.ImportFailures
		owner.ok("POST", "/v1/imports/failures", map[string]any{"report": p.Report, "date": "2026-12-27"}, &f)
		if f.FileName != "kild-import-spin-a-2026-12-27.txt" || !strings.Contains(f.Text, "1. [ ] the component (line ") || !strings.Contains(f.Text, "By hand: ") {
			t.Errorf("%s: %s\n%s", name, f.FileName, f.Text)
		}
	}
	bare := map[string]any{"report": map[string]any{"from": "railway"}}
	owner.ok("POST", "/v1/imports/failures", bare, nil)
	if h.client().do("POST", "/v1/imports/failures", bare, nil).StatusCode != 401 {
		t.Error("the text file is made without a sign-in")
	}
	owner.fails(422, "import_failed", "POST", "/v1/imports/spin", map[string]any{"environmentId": env})
	owner.fails(422, "import_failed", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": manifest(`"x.wasm"`), "values": map[string]string{"nope": "1"}})
	needs := manifest(`"x.wasm"`)
	needs = strings.Replace(needs, "[component.x]", "[variables]\nname = { required = true }\n[component.x]", 1)
	var p api.SpinImportPreview
	owner.ok("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": needs}, &p)
	if h.client().do("POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": needs}, nil).StatusCode != 401 {
		t.Error("it answers without a sign-in")
	}
	eve := h.user(owner, "eve@example.com", "user")
	owner.ok("PUT", "/v1/workspaces/"+pr.Project.WorkspaceID+"/members/"+memberID(t, owner, "eve@example.com"), map[string]any{"role": "viewer"}, nil)
	eve.fails(403, "forbidden", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": needs})
	set(t, h, "flags.spin", false)
	if no := owner.fails(404, "feature_off", "POST", "/v1/imports/spin", map[string]any{"environmentId": env, "manifest": needs}); !strings.Contains(no.Detail, "flags.spin true") {
		t.Errorf("turned off: %q", no.Detail)
	}
}
