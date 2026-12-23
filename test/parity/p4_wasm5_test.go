package parity

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// P4 WASM functions, last phase (D367): a Spin application of two components
// is imported from its manifest and runs unchanged on the real runner, on a
// key-value store of Kild's. The databases of this suite are pretend ones: the
// statements themselves are TestSpinPostgresReal in core/dataapi/sql.

// pushWasm publishes a component the way `wkg oci push` and `spin registry` clients expect it.
func (f *fakeRegistry) pushWasm(repo, tag string, wasm []byte) {
	cfg := []byte("{}")
	m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.wasm.config.v0+json", "digest": ociDigest(cfg), "size": len(cfg)},
		"layers": []map[string]any{{"mediaType": "application/wasm", "digest": ociDigest(wasm), "size": len(wasm)}}})
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobs[ociDigest(cfg)], f.blobs[ociDigest(wasm)] = cfg, wasm
	f.manifests[repo+":"+tag], f.manifests[repo+"@"+ociDigest(m)] = m, m
}

const spinShop = `spin_manifest_version = 2
[application]
name = "shop"
version = "1.0.0"
[variables]
region = { default = "eu" }
api_key = { required = true, secret = true }
db_url = { required = true, secret = true }
[[trigger.http]]
route = "/..."
component = "web"
[[trigger.http]]
route = "/api/..."
component = "api"
[[trigger.redis]]
channel = "orders"
component = "api"
[component.web]
source = { registry = "spin.test", package = "acme:shop", version = "1.0.0" }
key_value_stores = ["default"]
[component.web.variables]
region = "{{ region }}"
[component.api]
source = { registry = "spin.test", package = "acme:shop", version = "1.0.0" }
key_value_stores = ["default"]
allowed_outbound_hosts = ["postgres://*:*"]
[component.api.variables]
api_key = "{{ api_key }}"
db_url = "{{ db_url }}"
`

func TestFunctionsWasmSpin(t *testing.T) {
	c := item(t, "functions.wasm_spin")
	p := newProject(t, c)
	wasmRunner(t, c)
	reg := newFakeRegistry(t)
	reg.pushWasm("acme/shop", "1.0.0", guest(t, "spin"))
	mirrorUpstream(t, c, "spin.test", reg)

	type row struct {
		Key, Group, Title, Action, Reason, Fix, ResourceID string
		Check                                              *struct{ State, Text string }
		Value                                              *struct {
			Variable, Default string
			Secret, Filled    bool
		}
	}
	type answer struct {
		App, PlanHash string
		Rows          []row
		Applied       bool
	}
	body := map[string]any{"environmentId": p.Env, "manifest": spinShop, "values": map[string]string{"api_key": "hunter2"}}
	read := func() (a answer, rows map[string]row) {
		t.Helper()
		status, _, raw, err := c.raw("POST", "/v1/imports/spin", body)
		if err != nil || status != 200 || strings.Contains(string(raw), "hunter2") {
			t.Fatalf("the import: %d %s %v", status, raw, err)
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatal(err)
		}
		rows = map[string]row{}
		for _, r := range a.Rows {
			rows[r.Key] = r
		}
		return a, rows
	}
	before := p.head(t)
	plan, rows := read()
	for key, action := range map[string]string{"component/web": "create", "component/api": "create", "kv/default": "create", "database/postgres": "create"} {
		if rows[key].Action != action {
			t.Errorf("%s: %+v, want %s", key, rows[key], action)
		}
	}
	if k := rows["component/api"].Check; k == nil || k.State != "runs" {
		t.Fatalf("the runner has all it asks for, and the preview says %+v", rows["component/api"])
	}
	lost := 0
	for _, r := range plan.Rows {
		if r.Group == "lost" && strings.Contains(r.Title, "redis") && r.Reason != "" && r.Fix != "" {
			lost++
		}
	}
	if lost != 1 || plan.Applied || p.head(t) != before {
		t.Errorf("the Redis trigger has %d lines, applied %v: %+v", lost, plan.Applied, plan.Rows)
	}
	body["apply"], body["planHash"] = true, plan.PlanHash
	if done, _ := read(); !done.Applied {
		t.Fatalf("not applied: %+v", done)
	}
	p.apply(t, true, "parity: import a Spin application")
	delete(body, "apply")
	delete(body, "planHash")
	_, rows = read() // again: everything is there
	web, api := waitServing(t, c, rows["component/web"].ResourceID, ""), waitServing(t, c, rows["component/api"].ResourceID, "")

	ask := func(v fnView, path, body string) string {
		t.Helper()
		res, err := http.Post(c.base+"/fn/"+v.ID+path, "text/plain", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if got := ask(web, "/variable/region", ""); got != "eu" {
		t.Errorf("a variable with a default: %q", got)
	}
	if got := ask(api, "/variable/api_key", ""); got != "hunter2" {
		t.Errorf("a secret variable: %q", got)
	}
	want := `None Some([49]) ["visits/../of all?"] true true`
	var got string
	for _, v := range []fnView{web, api} { // the same store, empty again after each
		eventually(t, func() string { return "its key-value store: " + got }, func() bool {
			got = ask(v, "/kv/default", "1")
			return got == want
		})
	}
	// Its database is reached through Kild, which has SQL over HTTP off as it comes.
	if got = ask(api, "/sql/query", "$db_url\nselect 1"); !strings.Contains(got, "ConnectionFailed") || !strings.Contains(got, "dataapi.sql.enabled") {
		t.Errorf("a query: %s, want the setting that turns it on", got)
	}

	if _, rows = read(); rows["component/web"].Action != "unchanged" || rows["component/api"].Action != "unchanged" {
		t.Errorf("importing the same again: %s", fmt.Sprint(rows["component/web"], rows["component/api"]))
	}
}
