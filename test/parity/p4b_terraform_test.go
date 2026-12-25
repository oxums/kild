package parity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One resource at a time over the API (docs/36 "terraform", D376), as the
// Terraform provider uses it, and the way there and back through the CLI. The
// provider itself runs against the same API in TestTerraformProvider (core/api)
// and with the real programs in `just test-terraform`.
func TestOneResourceAPI(t *testing.T) {
	c := item(t, "iac.terraform")
	p, k, web, worker := opsIacProject(t, c)
	at := func(key string) string { return "/v1/environments/" + p.Env + "/iac/resources/" + key }

	// Declared by its key: the one that is there changes, and nothing else.
	var res struct {
		Change   string
		Revision int64
		Fields   []any
	}
	head := p.head(t)
	body := map[string]any{"resource": map[string]any{"kind": "service", "name": "web", "spec": map[string]any{"source": map[string]any{"image": "nginx:1"}}, "variables": map[string]any{"GREETING": "hallo"}}, "managedBy": "terraform"}
	c.ok(t, "PUT", at("web"), body, &res)
	if res.Change != "changed" || p.head(t) != head+1 {
		t.Errorf("%+v at revision %d, before %d", res, p.head(t), head)
	}
	if got, _ := p.resolved(t, web); got["GREETING"].Value != "hallo" {
		t.Errorf("GREETING is %q", got["GREETING"].Value)
	}
	c.ok(t, "PUT", at("web"), body, &res)
	if res.Change != "none" || p.head(t) != head+1 {
		t.Errorf("the same again: %+v at revision %d", res, p.head(t))
	}

	// The settings page and the project file know who manages it.
	var managed struct{ Items []struct{ ID, By string } }
	c.ok(t, "GET", "/v1/environments/"+p.Env+"/iac/managed", nil, &managed)
	if len(managed.Items) != 1 || managed.Items[0].ID != web || managed.Items[0].By != "terraform" {
		t.Errorf("managed: %+v (web is %s, worker %s)", managed, web, worker)
	}
	if out := k.must(t, 2, "plan", "-f", k.file()); !strings.Contains(out, "Terraform manages web") {
		t.Errorf("kild plan does not warn:\n%s", out)
	}

	// Everything as a program with import blocks.
	tf := filepath.Join(k.dir, "kild.tf")
	k.must(t, 0, "pull", "--terraform", "--project", p.ID, "-o", tf)
	b, err := os.ReadFile(tf)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"import {", `resource "kild_service" "web"`, `resource "kild_service" "worker"`, `GREETING`, "hallo"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("kild.tf lacks %q:\n%s", want, b)
		}
	}

	// What holds data goes only when that was said.
	c.ok(t, "PUT", at("files"), map[string]any{"resource": map[string]any{"kind": "volume", "spec": map[string]any{"config": map[string]any{"sizeBytes": 1 << 30}}}}, nil)
	c.fails(t, 428, "", "DELETE", at("files"), nil)
	c.ok(t, "DELETE", at("files")+"?confirmDestructive=true", nil, nil)
	c.fails(t, 404, "", "GET", at("files"), nil)
}
