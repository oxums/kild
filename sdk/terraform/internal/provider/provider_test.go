package provider

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

type m = map[string]any

const gib = 1 << 30

// Exit check: a service, a Postgres and a volume are made, changed, imported
// and destroyed, with an empty plan after each step (edge case 12).
func TestSecondPlanIsEmpty(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("shop")
	vol := m{"environment": env, "key": "db-data", "size_bytes": gib}
	x.apply("kild_volume.db", vol, "create")
	db := m{"environment": env, "key": "db", "image": "postgres:17", "volumes": []any{m{"volume": "db-data", "mount_path": "/var/lib/postgresql/data"}},
		"variables": m{"POSTGRES_USER": "app"}, "secrets": m{"POSTGRES_PASSWORD": "hunter2"}, "secrets_version": 1, "cpu_limit": 1.25}
	x.apply("kild_database.db", db, "create")
	web := m{"environment": env, "key": "web", "name": "Web", "image": "nginx:1", "replicas": 2, "variables": m{"DB": "${{ db.POSTGRES_USER }}", "BUILD": "1"},
		"variable_scopes": m{"BUILD": "build"}, "icon": m{"kind": "emoji", "value": "🚀"}, "watch_paths": []any{"api/**"},
		"settings": m{"domains": []any{m{"kind": "generated"}, m{"kind": "custom", "host": "shop.example.com"}}},
		"files":    []any{m{"path": "/etc/app.conf", "content": "a\n"}, m{"path": "/etc/tls.key", "secret": "TLS"}}, "secrets": m{"TLS": "pem"}}
	x.apply("kild_service.web", web, "create")
	if h, _ := x.get("kild_service.web", "hosts").([]any); len(h) != 2 {
		t.Errorf("hosts %v", h)
	}
	for _, k := range []string{"function", "cron", "static", "bucket", "queue", "kv"} {
		c := m{"environment": env, "key": k}
		switch k {
		case "function", "cron":
			c["image"] = "busybox"
		case "static":
			c["repo"] = "acme/docs"
		}
		if k == "cron" {
			c["cron_schedule"] = "0 6 * * *"
		}
		if k == "static" { // a deployment reads the built site from the registry, which is off here
			z := newTF(t, m{"deploy": false})
			z.apply("kild_static.x", c, "create")
			x.states["kild_static.x"] = z.states["kild_static.x"]
			continue
		}
		x.apply("kild_"+k+".x", c, "create")
	}
	x.apply("kild_shared_variable.region", m{"environment": env, "name": "REGION", "value": "eu"}, "create")
	x.apply("kild_shared_variable.key", m{"environment": env, "name": "KEY", "secret": true, "secret_value": "hunter2", "secret_version": 1}, "create")
	x.apply("kild_domain.api", m{"environment": env, "service": "function", "host": "fn.example.com", "port": 8080}, "create")
	x.apply("kild_environment.staging", m{"project": x.get("kild_project.p", "id"), "name": "staging", "protected": true, "protection": m{"roles": []any{"editor"}}}, "create")

	// Changed: taken away, added, moved between plain and secret.
	web["replicas"], web["name"], web["icon"] = 3, nil, nil
	web["variables"], web["variable_scopes"] = m{"DB": "${{ db.POSTGRES_USER }}", "NEW": "2"}, nil
	web["secrets"], web["shared_variables"] = m{"TLS": "pem", "BUILD": "s"}, []any{"REGION"}
	web["volumes"] = []any{}
	x.apply("kild_service.web", web, "update")
	x.apply("kild_domain.api", m{"environment": env, "service": "function", "host": "fn.example.com"}, "update")
	x.apply("kild_shared_variable.region", m{"environment": env, "name": "REGION", "value": "us", "scope": "run"}, "update")

	// Imported into an empty state, by path and by id.
	project := str(x.get("kild_project.p", "name"))
	y := newTF(t, m{})
	for addr, id := range map[string]string{"kild_volume.db": env + "/db-data", "kild_database.db": project + "/production/db", "kild_service.web": str(x.get("kild_service.web", "id")),
		"kild_shared_variable.region": env + "/REGION", "kild_domain.api": env + "/function/fn.example.com", "kild_project.p": project, "kild_environment.staging": project + "/staging"} {
		if e := y.imports(addr, id); e != "" {
			t.Fatalf("%s: %s", addr, e)
		}
	}
	web["secrets"], web["variables"] = m{"FILE_ETC_TLS_KEY": nil, "BUILD": nil}, m{"DB": "${{ db.POSTGRES_USER }}", "NEW": "2"}
	delete(web, "volumes")
	files, _ := y.get("kild_service.web", "files").([]any)
	if len(files) != 2 || obj(files[1])["secret"] != "FILE_ETC_TLS_KEY" {
		t.Fatalf("files %v", files)
	}
	obj(web["files"].([]any)[1])["secret"] = "FILE_ETC_TLS_KEY"
	icon, settings := y.get("kild_service.web", "icon"), y.get("kild_service.web", "settings")
	web["icon"], web["settings"] = icon, settings
	db["secrets"], db["name"], db["icon"] = m{"POSTGRES_PASSWORD": nil}, y.get("kild_database.db", "name"), y.get("kild_database.db", "icon")
	delete(db, "secrets_version")
	vol["name"], vol["icon"] = y.get("kild_volume.db", "name"), y.get("kild_volume.db", "icon")
	for addr, cfg := range map[string]m{"kild_volume.db": vol, "kild_database.db": db, "kild_service.web": web, "kild_shared_variable.region": {"environment": env, "name": "REGION", "value": "us", "scope": "run"},
		"kild_domain.api": {"environment": env, "service": "function", "host": "fn.example.com"}, "kild_project.p": {"name": project}} {
		if o := y.run(addr, cfg, false); o.action != "none" || o.err != "" {
			t.Errorf("%s: not empty after the import: %s %v %s", addr, o.action, o.diff, o.err)
		}
	}

	// Destroyed, what holds data only when that was allowed before.
	x.apply("kild_service.web", nil, "delete")
	for _, s := range []struct {
		addr string
		cfg  m
	}{{"kild_database.db", m{"environment": env, "key": "db", "image": "postgres:17", "volumes": db["volumes"]}}, {"kild_volume.db", m{"environment": env, "key": "db-data", "size_bytes": gib}},
		{"kild_bucket.x", m{"environment": env, "key": "bucket"}}, {"kild_queue.x", m{"environment": env, "key": "queue"}}, {"kild_kv.x", m{"environment": env, "key": "kv"}}} {
		if o := x.run(s.addr, nil, false); !strings.Contains(o.err, "allow_data_loss = true") {
			t.Errorf("%s: %+v", s.addr, o)
		}
		s.cfg["allow_data_loss"] = true
		x.apply(s.addr, s.cfg, "update")
		x.apply(s.addr, nil, "delete")
	}
	if o := x.run("kild_project.p", nil, true); !strings.Contains(o.err, "still has cron, function, static") || !strings.Contains(o.err, "shared variable REGION") {
		t.Errorf("the project went with what is in it: %+v", o)
	}
	for _, a := range []string{"kild_shared_variable.region", "kild_shared_variable.key", "kild_domain.api", "kild_function.x", "kild_cron.x", "kild_static.x", "kild_environment.staging", "kild_project.p"} {
		x.apply(a, nil, "delete")
	}
}

// Edge case 17: what was made without Terraform is taken over as it is, and a
// wrong id says what a right one looks like.
func TestImport(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("import")
	at := "/v1/environments/" + env + "/iac/resources/"
	call(t, "PUT", at+"data", m{"resource": m{"kind": "volume", "spec": m{"config": m{"sizeBytes": gib}}}}, nil)
	call(t, "PUT", at+"api", m{"resource": m{"kind": "service", "spec": m{"source": m{"image": "nginx:1"}, "config": m{"replicas": 1}}, "variables": m{"A": "1", "S": m{"secret": true}},
		"volumes": []any{m{"volume": "data", "mountPath": "/data"}}}, "secrets": m{"S": "hunter2"}}, nil)
	if e := x.imports("kild_service.api", env+"/api"); e != "" {
		t.Fatal(e)
	}
	if s := dump(x.states["kild_service.api"].state); strings.Contains(s, "hunter2") {
		t.Errorf("state %s", s)
	}
	cfg := m{"environment": env, "key": "api", "image": "nginx:1", "replicas": 1, "variables": m{"A": "1"}, "secrets": m{"S": nil}, "volumes": []any{m{"volume": "data", "mount_path": "/data"}}}
	if o := x.run("kild_service.api", cfg, false); o.action != "none" || o.err != "" {
		t.Errorf("not empty after the import: %s %v %s", o.action, o.diff, o.err)
	}
	for id, want := range map[string]string{"api": "project/environment/key", env + "/data": "kild_volume", env + "/nope": "no service nope"} {
		if e := x.imports("kild_service.other", id); !strings.Contains(e, want) {
			t.Errorf("%s: %q", id, e)
		}
	}
}

// Edge case 9.
func TestDestroyDatabaseNeedsAllow(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("data")
	db := m{"environment": env, "key": "db", "image": "postgres:17"}
	x.apply("kild_database.db", db, "create")
	o := x.run("kild_database.db", nil, true)
	if !strings.Contains(o.err, "Nothing was deleted") || x.states["kild_database.db"] == nil {
		t.Errorf("delete: %+v", o)
	}
	// Replacing deletes as well, also when the switch comes in the same step.
	o = x.run("kild_database.db", m{"environment": "env_other", "key": "db", "image": "postgres:17", "allow_data_loss": true}, true)
	if !strings.Contains(o.err, "Nothing was deleted") {
		t.Errorf("replace: %+v", o)
	}
	// Marked as tainted, Terraform sends a plan that looks like a new one; the delete itself refuses then.
	x.states["kild_database.db"].tainted = true
	o = x.run("kild_database.db", db, true)
	if !strings.Contains(o.err, "untaint") || x.refresh("kild_database.db") != "" || x.states["kild_database.db"] == nil {
		t.Errorf("tainted: %+v", o)
	}
}

func TestDatabaseTemplate(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("tmpl")
	db := m{"environment": env, "key": "db", "template": "postgres"}
	if o := x.run("kild_database.db", db, true); !strings.Contains(o.err, `resource "kild_volume"`) || !strings.Contains(o.err, "mount_path = \"/") {
		t.Fatalf("no volume: %+v", o)
	}
	path := regexp.MustCompile(`mount_path = "([^"]+)"`).FindStringSubmatch(x.run("kild_database.db", db, false).err)[1]
	x.apply("kild_volume.db", m{"environment": env, "key": "data"}, "create")
	db["volumes"] = []any{m{"volume": "data", "mount_path": path}}
	x.apply("kild_database.db", db, "create")
	var got struct{ Resource m }
	call(t, "GET", "/v1/environments/"+env+"/iac/resources/db", nil, &got)
	if s := obj(obj(got.Resource["spec"])["source"]); !strings.Contains(str(s["image"]), "postgres") || len(obj(got.Resource["variables"])) == 0 {
		t.Errorf("made without its template: %v", got.Resource)
	}
	db["template"] = "mysql"
	if o := x.run("kild_database.db", db, false); !strings.Contains(o.err, "cannot change") {
		t.Errorf("%+v", o)
	}
	db["template"] = "nope"
	if o := x.run("kild_database.other", m{"environment": env, "key": "o", "template": "nope"}, false); !strings.Contains(o.err, "It has:") {
		t.Errorf("%+v", o)
	}
}

// Edge cases 5 and 6: what is taken out goes away, and a value that changed elsewhere stays unseen.
func TestSecretRemoved(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("secrets")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "secrets": m{"A": "one-value", "B": "two-value"}, "secrets_version": 1}
	x.apply("kild_service.web", web, "create")
	if s := dump(x.states["kild_service.web"].state); strings.Contains(s, "-value") || !strings.Contains(s, `"secret_names":["A","B"]`) {
		t.Fatalf("state %s", s)
	}
	names := func() (out []string) {
		var got struct{ Resource m }
		call(t, "GET", "/v1/environments/"+env+"/iac/resources/web", nil, &got)
		for n := range obj(got.Resource["variables"]) {
			out = append(out, n)
		}
		slices.Sort(out)
		return out
	}
	// Somebody adds one in the dashboard: Terraform neither shows nor deletes it.
	call(t, "PATCH", "/v1/environments/"+env+"/iac/resources/web", m{"resource": m{}, "secrets": m{"THEIRS": "x"}}, nil)
	web["secrets"] = m{"A": "one-value"}
	x.apply("kild_service.web", web, "update")
	if got := names(); !slices.Equal(got, []string{"A", "THEIRS"}) || !x.warnedOf("cannot be read back") {
		t.Errorf("%v, warnings %v", got, x.warned)
	}
	web["secrets"] = nil
	x.apply("kild_service.web", web, "update")
	if got := names(); !slices.Equal(got, []string{"THEIRS"}) {
		t.Errorf("%v", got)
	}
}

func TestSecretDriftIsSilent(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("drift")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "secrets": m{"A": "one"}, "secrets_version": 1, "replicas": 2}
	x.apply("kild_service.web", web, "create")
	call(t, "PATCH", "/v1/environments/"+env+"/iac/resources/web", m{"resource": m{"spec": m{"config": m{"replicas": 5, "memoryLimit": gib}}}, "secrets": m{"A": "theirs"}}, nil)
	x = again(x)
	o := x.run("kild_service.web", web, false)
	if o.action != "update" || len(o.diff) != 1 || !strings.Contains(o.diff[0], "replicas") {
		t.Errorf("%+v", o)
	}
}

// again is a new run of Terraform with the same state.
func again(x *tf) *tf {
	y := newTF(x.t, m{})
	y.states = x.states
	return y
}

// Edge case 7: said in the plan, refused in the apply.
func TestReferenceToMissing(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("refs")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "variables": m{"DB": "${{ db.POSTGRES_USER }}"}}
	if o := x.run("kild_service.web", web, false); o.err != "" || !x.warnedOf("depends_on") {
		t.Errorf("plan %+v %v", o, x.warned)
	}
	if o := x.run("kild_service.web", web, true); !strings.Contains(o.err, "depends_on") || x.states["kild_service.web"] != nil {
		t.Errorf("apply %+v", o)
	}
	y := newTF(t, m{})
	y.run("kild_database.db", m{"environment": env, "key": "db", "image": "postgres:17"}, false)
	if y.run("kild_service.web", web, false); y.warnedOf("depends_on") {
		t.Error("warned about what is planned before it")
	}
	web["variables"] = m{"DB_PASSWORD": "hunter2", "TOKEN_TTL": "60"}
	if o := y.run("kild_service.web", web, false); !y.warnedOf("DB_PASSWORD is stored in clear") || y.warnedOf("TOKEN_TTL") || o.err != "" {
		t.Errorf("%+v %v", o, y.warned)
	}
	web["variables"], web["replicas"] = nil, -1
	if o := y.run("kild_service.web", web, false); o.err == "" {
		t.Error("a wrong setting did not fail in the plan")
	}
	web["replicas"], web["settings"] = nil, m{"replicas": 2}
	if o := y.run("kild_service.web", web, false); !strings.Contains(o.err, "replicas = ") {
		t.Errorf("%+v", o)
	}
}

// Edge case 10: the resource stays.
func TestRenameKey(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("rename")
	x.apply("kild_database.db", m{"environment": env, "key": "db", "image": "postgres:17"}, "create")
	id := x.get("kild_database.db", "id")
	x.apply("kild_database.db", m{"environment": env, "key": "main-db", "image": "postgres:17"}, "update")
	if x.get("kild_database.db", "id") != id {
		t.Error("made anew")
	}
}

// Edge case 11.
func TestDeletedOutside(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("gone")
	web := m{"environment": env, "key": "web", "image": "nginx:1"}
	x.apply("kild_service.web", web, "create")
	call(t, "DELETE", "/v1/environments/"+env+"/iac/resources/web?confirmDestructive=true", nil, nil)
	x = again(x)
	if o := x.run("kild_service.web", web, false); o.action != "create" {
		t.Errorf("%+v", o)
	}
	x.apply("kild_service.web", web, "create")
	call(t, "DELETE", "/v1/projects/"+str(x.get("kild_project.p", "id"))+"?confirm="+url.QueryEscape(str(x.get("kild_project.p", "name"))), nil, nil)
	x = again(x)
	for _, a := range []string{"kild_service.web", "kild_project.p"} {
		if e := x.refresh(a); e != "" || x.states[a] != nil {
			t.Errorf("%s: %s", a, e)
		}
	}
}

// Another environment never takes the place of a project's own, which a plan would then rename and fill.
func TestFirstEnvironmentGone(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("first")
	p := m{"name": x.get("kild_project.p", "name"), "environment": "production"}
	call(t, "POST", "/v1/projects/"+str(x.get("kild_project.p", "id"))+"/environments", m{"name": "staging"}, nil)
	call(t, "DELETE", "/v1/environments/"+env+"?confirm=production", nil, nil)
	x = again(x)
	if o := x.run("kild_project.p", p, true); o.err != "" || o.action != "none" || x.get("kild_project.p", "environment_id") != env || !x.warnedOf("The first environment of") {
		t.Errorf("%+v %v", o, x.warned)
	}
	web := m{"environment": env, "key": "web", "image": "nginx:1"}
	if o := x.run("kild_service.web", web, true); o.err == "" {
		t.Errorf("made in no environment: %+v", o)
	}
}

// The first environment of a project can be protected, too.
func TestProtectedProject(t *testing.T) {
	x := newTF(t, m{})
	x.project("guarded")
	p := m{"name": x.get("kild_project.p", "name"), "protected": true, "protection": m{"roles": []any{"editor"}, "users": []any{}, "requireApproval": false}}
	x.apply("kild_project.p", p, "update")
	delete(p, "protection")
	delete(p, "protected")
	x.apply("kild_project.p", p, "update")
}

// What somebody set in the dashboard, and the configuration says nothing about,
// is not taken away: protection above all.
func TestSetInTheDashboard(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("theirs")
	p := m{"name": x.get("kild_project.p", "name")}
	st := m{"project": x.get("kild_project.p", "id"), "name": "staging"}
	x.apply("kild_environment.staging", st, "create")
	project := "/v1/projects/" + str(x.get("kild_project.p", "id"))
	envs := []string{"/v1/environments/" + env, "/v1/environments/" + str(x.get("kild_environment.staging", "id"))}
	call(t, "PATCH", project, m{"description": "Ours"}, nil)
	for _, e := range envs {
		call(t, "PATCH", e, m{"protected": true, "protection": m{"roles": []any{"owner"}}}, nil)
	}
	x = again(x)
	x.apply("kild_project.p", p, "none")
	x.apply("kild_environment.staging", st, "none")
	p["name"], st["name"] = str(p["name"])+"-b", "stage"
	x.apply("kild_project.p", p, "update")
	x.apply("kild_environment.staging", st, "update")
	var got struct{ Description string }
	if call(t, "GET", project, nil, &got); got.Description != "Ours" {
		t.Errorf("a new name took the description away: %+v", got)
	}
	for _, e := range envs {
		var row environmentRow
		if call(t, "GET", e, nil, &row); !row.Protected || len(row.Protection) == 0 {
			t.Errorf("a new name took the protection away: %+v", row)
		}
	}
	// Written down, it is managed: also when it says what is not so yet.
	p["protected"], p["description"] = false, ""
	x.apply("kild_project.p", p, "update")
	var row environmentRow
	got.Description = "" // an empty one is not in the answer
	call(t, "GET", envs[0], nil, &row)
	if call(t, "GET", project, nil, &got); row.Protected || got.Description != "" {
		t.Errorf("%+v %+v", row, got)
	}
}

// What the server writes in another way is no change.
func TestWrittenAnotherWay(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("ways")
	x.apply("kild_shared_variable.empty", m{"environment": env, "name": "EMPTY"}, "create")
	x.apply("kild_volume.data", m{"environment": env, "key": "data", "size_bytes": 8 * gib}, "create")
	x.apply("kild_volume.data", m{"environment": env, "key": "data"}, "update") // it keeps its size
	web := m{"environment": env, "key": "web", "image": "nginx:1", "volumes": []any{m{"volume": "data", "mount_path": "/data/"}}, "files": []any{m{"path": "/etc//a.conf", "content": "x"}},
		"watch_paths": []any{}, "egress_allow": []any{}, "settings": m{"domains": []any{m{"kind": "custom", "host": "Ways.Example.com"}}}}
	x.apply("kild_service.web", web, "create")
	web["settings"] = m{"domains": []any{}}
	x.apply("kild_service.web", web, "update")
	web["variable_scopes"] = m{"TYPO": "run"}
	if o := x.run("kild_service.web", web, false); !strings.Contains(o.err, "TYPO") {
		t.Errorf("%+v", o)
	}
}

// null is a value that was not written, and not the empty text. A name is a variable or a secret.
func TestNullVariable(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("null")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "variables": m{"A": "1", "B": nil}}
	has := func(want ...string) {
		t.Helper()
		var got struct{ Resource m }
		call(t, "GET", "/v1/environments/"+env+"/iac/resources/web", nil, &got)
		if names := slices.Sorted(maps.Keys(obj(got.Resource["variables"]))); !slices.Equal(names, want) {
			t.Errorf("%v, want %v", names, want)
		}
	}
	x.apply("kild_service.web", web, "create")
	has("A")
	web["variables"] = m{"A": nil}
	x.apply("kild_service.web", web, "update")
	has()
	web["variable_scopes"] = m{"A": "run"}
	if o := x.run("kild_service.web", web, false); !strings.Contains(o.err, "neither variables nor secrets") {
		t.Errorf("%+v", o)
	}
	web["variables"], web["variable_scopes"], web["secrets"] = m{"KEY": "x"}, nil, m{"KEY": "y"}
	if o := x.run("kild_service.web", web, false); !strings.Contains(o.err, "KEY in variables and in secrets") {
		t.Errorf("%+v", o)
	}
}

// Shared variables and domains say while planning what the apply would meet, as every other resource does.
func TestForetold(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("foretold")
	x.apply("kild_service.web", m{"environment": env, "key": "web", "image": "nginx:1"}, "create")
	call(t, "PUT", "/v1/environments/"+env+"/iac/shared-variables/THEIRS", m{"value": "1"}, nil)
	call(t, "PATCH", "/v1/environments/"+env+"/iac/resources/web", m{"domains": m{"theirs.example.com": m{"kind": "custom", "targetPort": 81}}}, nil)
	x = again(x)
	v := m{"environment": env, "name": "THEIRS", "value": "2"}
	d := m{"environment": env, "service": "web", "host": "theirs.example.com"}
	for addr, cfg := range map[string]m{"kild_shared_variable.v": v, "kild_domain.d": d} {
		if o := x.run(addr, cfg, false); o.err != "" || o.action != "create" {
			t.Errorf("%s: %+v", addr, o)
		}
		typ, _, _ := strings.Cut(addr, ".")
		if o := x.run(addr, cfg, true); !strings.Contains(o.err, "terraform import "+typ+".") {
			t.Errorf("%s: %+v", addr, o)
		}
	}
	if !x.warnedOf("THEIRS already exists") || !x.warnedOf("The domain already exists") {
		t.Errorf("the plan did not say so: %v", x.warned)
	}
	v["name"], v["value"] = "REF", "${{ nope.PORT }}"
	if o := x.run("kild_shared_variable.v", v, false); o.err != "" || !x.warnedOf("REF names something that is not there yet") {
		t.Errorf("%+v %v", o, x.warned)
	}
	base, _ := serverEnv(t)
	dev := newTF(t, m{"url": base, "token": os.Getenv("KILD_TF_TEST_EDITOR")})
	if o := dev.run("kild_shared_variable.v", m{"environment": os.Getenv("KILD_TF_TEST_PROTECTED"), "name": "FORETOLD", "value": "1"}, false); o.err != "" || !dev.warnedOf("Changes here need an approval") {
		t.Errorf("%+v %v", o, dev.warned)
	}
}

// Terraform plans a second time while it applies: with the values that were unknown before.
func TestPlansTwice(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("twice")
	web := func(more m) m {
		c := m{"environment": env, "key": "web", "image": "nginx:1", "secrets": m{"TLS": "pem", "A": "x"}}
		maps.Copy(c, more)
		return c
	}
	files := []any{m{"path": "/etc/tls.key", "secret": "TLS"}}
	x.settles("kild_service.web", web(m{"files": unknown{}}), web(m{"files": files}))
	x.settles("kild_service.web", web(m{"files": []any{m{"path": "/etc/tls.key", "secret": unknown{}}}}), web(m{"files": files}))
	x.apply("kild_service.web", web(m{"files": files}), "create")
	x.settles("kild_service.web", web(m{"files": files, "settings": unknown{}}), web(m{"files": files, "settings": m{"domains": []any{m{"kind": "generated"}}}}))
}

// A domain, or a public port, moves from one service to another in one apply.
func TestDomainMoves(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("moves")
	for _, k := range []string{"a", "b"} {
		x.apply("kild_service."+k, m{"environment": env, "key": k, "image": "nginx:1"}, "create")
	}
	d := m{"environment": env, "service": "a", "host": "moves.example.com"}
	x.apply("kild_domain.d", d, "create")
	d["service"] = "b"
	if o := x.run("kild_domain.d", d, false); o.err != "" || o.action != "replace" {
		t.Fatalf("%+v", o)
	}
	x.apply("kild_domain.d", d, "replace")
	// Another key for its service: the same domain is there already, and that is no reason to stop.
	x.apply("kild_service.b", m{"environment": env, "key": "c", "image": "nginx:1"}, "update")
	d["service"] = "c"
	if o := x.run("kild_domain.d", d, true); o.err != "" {
		t.Errorf("%+v", o)
	}
	// A public port moves too.
	port := m{"domains": []any{m{"kind": "tcp", "port": 80, "publicPort": 23457}}}
	x.apply("kild_service.a", m{"environment": env, "key": "a", "image": "nginx:1", "settings": port}, "update")
	if o := x.run("kild_service.new", m{"environment": env, "key": "new", "image": "nginx:1", "settings": port}, false); o.err != "" || !x.warnedOf("Public port taken") {
		t.Errorf("%+v %v", o, x.warned)
	}
}

// Edge case 13.
func TestProjectFileWarning(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("both")
	base := "/v1/projects/" + str(x.get("kild_project.p", "id")) + "/iac/"
	file := "version: 1\nresources:\n  api:\n    kind: service\n    spec: { source: { image: nginx } }\nenvironments: { production: {} }\n"
	var plan struct{ Hash string }
	call(t, "POST", base+"plan", m{"content": file}, &plan)
	call(t, "POST", base+"apply", m{"content": file, "hash": plan.Hash}, nil)
	if x.run("kild_service.web", m{"environment": env, "key": "web", "image": "nginx:1"}, false); !x.warnedOf("A project file manages this environment too") {
		t.Errorf("%v", x.warned)
	}
	if o := x.run("kild_service.api", m{"environment": env, "key": "api", "image": "nginx"}, true); !strings.Contains(o.err, "terraform import kild_service") {
		t.Errorf("%+v", o)
	}
	// Moved to Terraform: not said for ever.
	x.apply("kild_service.web", m{"environment": env, "key": "web", "image": "nginx:1"}, "create")
	x = again(x)
	if x.run("kild_service.two", m{"environment": env, "key": "two", "image": "nginx:1"}, false); x.warnedOf("A project file manages this environment too") {
		t.Error("said again after Terraform took over")
	}
}

// Edge case 16: it is there, in the state, and the log says why.
func TestFailedDeployKeepsState(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("fails")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "settings": m{"simulateBuildFailure": true}}
	o := x.run("kild_service.web", web, true)
	if !strings.Contains(o.err, "terraform untaint") || x.states["kild_service.web"] == nil || x.get("kild_service.web", "id") == nil {
		t.Fatalf("%+v", o)
	}
	x.states["kild_service.web"].tainted = false
	web["settings"] = nil
	x.apply("kild_service.web", web, "update")
}

// Edge case 3, from the provider's side. The harness gives a token whose owner may not approve.
func TestApprovalStopsAndGoesOn(t *testing.T) {
	base, _ := serverEnv(t)
	env := os.Getenv("KILD_TF_TEST_PROTECTED")
	dev := newTF(t, m{"url": base, "token": os.Getenv("KILD_TF_TEST_EDITOR")})
	web := m{"environment": env, "key": "web", "image": "nginx:1"}
	for range 2 {
		o := dev.run("kild_service.web", web, true)
		if !strings.Contains(o.err, "/e/"+env) || dev.states["kild_service.web"] != nil {
			t.Fatalf("%+v", o)
		}
	}
	if !dev.warnedOf("Changes here need an approval") {
		t.Errorf("the plan did not say so: %v", dev.warned)
	}
	var l []struct{ ID string }
	call(t, "GET", "/v1/environments/"+env+"/change-requests?state=open", nil, &l)
	if len(l) != 1 {
		t.Fatalf("%d requests", len(l))
	}
	call(t, "POST", "/v1/change-requests/"+l[0].ID+"/approve", m{}, nil)
	dev.apply("kild_service.web", web, "create")
}

func TestTokens(t *testing.T) {
	x := newTF(t, m{})
	env := x.project("tokens")
	ci := m{"type": "dep", "name": "ci", "environment": env, "expires_at": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)}
	x.apply("kild_token.ci", ci, "create")
	if !strings.HasPrefix(str(x.get("kild_token.ci", "secret")), "kild_") {
		t.Error("no secret")
	}
	// Somebody else's run cannot see it: it neither makes another one nor says that this one is gone.
	base, _ := serverEnv(t)
	y := newTF(t, m{"url": base, "token": os.Getenv("KILD_TF_TEST_EDITOR")})
	y.states["kild_token.ci"] = x.states["kild_token.ci"]
	if o := y.run("kild_token.ci", ci, false); o.action != "none" || o.err != "" || !y.warnedOf("belongs to somebody else") {
		t.Errorf("%+v %v", o, y.warned)
	}
	if o := y.run("kild_token.ci", nil, true); o.err != "" || !y.warnedOf("was not revoked") {
		t.Errorf("%+v %v", o, y.warned)
	}
	x.apply("kild_token.ci", nil, "delete")

	s := x.all.EphemeralResourceSchemas["kild_token"]
	o, err := x.srv.OpenEphemeralResource(context.Background(), &tfprotov6.OpenEphemeralResourceRequest{TypeName: "kild_token", Config: x.dyn(x.value(s, m{"name": "run", "lifetime": "5m"}))})
	must(t, o, err)
	noErr(t, o.Diagnostics)
	secret := str(fromTFMap(x.back(s, o.Result))["secret"])
	who := func() int {
		base, _ := serverEnv(t)
		req, _ := http.NewRequest("GET", base+"/v1/projects", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		res, err := http.DefaultClient.Do(req)
		must(t, res, err)
		_ = res.Body.Close()
		return res.StatusCode
	}
	if got := who(); got != 200 {
		t.Errorf("before: %d", got)
	}
	c, err := x.srv.CloseEphemeralResource(context.Background(), &tfprotov6.CloseEphemeralResourceRequest{TypeName: "kild_token", Private: o.Private})
	must(t, c, err)
	noErr(t, c.Diagnostics)
	if got := who(); got != 401 {
		t.Errorf("after: %d", got)
	}
}

func TestComponent(t *testing.T) {
	x := newTF(t, m{})
	c := m{"component": "c/fake", "name": "Extra", "config": m{"startSeconds": 0.1, "cpuCores": 4}, "secrets": m{"apiToken": "hunter2"}, "secrets_version": 1}
	x.apply("kild_component.c", c, "create")
	at := "/v1/components/" + str(x.get("kild_component.c", "id"))
	type view struct {
		Instance struct {
			Config     m
			SecretsSet []string
		}
	}
	var v view
	call(t, "GET", at, nil, &v)
	v.Instance.Config["memoryGiB"] = 32 // somebody else's setting stays theirs
	call(t, "PUT", at+"/config", m{"config": v.Instance.Config}, nil)
	x = again(x)
	if o := x.run("kild_component.c", c, false); o.action != "none" {
		t.Errorf("%+v", o)
	}
	c["name"], c["config"] = "More", m{"startSeconds": 0.2}
	x.apply("kild_component.c", c, "update")
	v = view{}
	if call(t, "GET", at, nil, &v); v.Instance.Config["memoryGiB"] != 32.0 || v.Instance.Config["startSeconds"] != 0.2 || v.Instance.Config["cpuCores"] == 4.0 || len(v.Instance.SecretsSet) != 1 {
		t.Errorf("%+v", v)
	}
	y := newTF(t, m{})
	if e := y.imports("kild_component.c", str(x.get("kild_component.c", "id"))); e != "" || len(strs(y.get("kild_component.c", "secret_names"))) != 1 {
		t.Errorf("import: %s %v", e, y.get("kild_component.c", "secret_names"))
	}
	delete(c, "secrets")
	x.apply("kild_component.c", c, "update")
	v = view{}
	if call(t, "GET", at, nil, &v); len(v.Instance.SecretsSet) != 0 {
		t.Errorf("the secret is still there: %v", v)
	}
	x.apply("kild_component.c", nil, "delete")
	x.apply("kild_component.none", m{"component": "c/fake", "name": "None", "secrets": m{"apiToken": nil}}, "create") // null keeps a value, and there is none
	x.apply("kild_component.none", nil, "delete")
}

// Edge case 15: the answer to a change gets lost, and the change is made once.
func TestLostAnswer(t *testing.T) {
	base, token := serverEnv(t)
	u, _ := url.Parse(base)
	proxy := httputil.NewSingleHostReverseProxy(u)
	var drop atomic.Bool
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodPut && !strings.Contains(peek(r), "dryRun") || r.URL.Path == "/v1/me/tokens" && r.Method == http.MethodPost) && drop.CompareAndSwap(true, false) {
			proxy.ServeHTTP(httptest.NewRecorder(), r) // it arrives, and nobody hears of it
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer hs.Close()
	x := newTF(t, m{"url": hs.URL, "token": token})
	env := x.project("lost")
	drop.Store(true)
	x.apply("kild_service.web", m{"environment": env, "key": "web", "image": "nginx:1"}, "create")
	if drop.Load() {
		t.Error("nothing was dropped")
	}
	// Of a token there is one after it, too.
	drop.Store(true)
	name := "lost " + env
	ci := m{"name": name, "scopes": []any{"read"}, "expires_at": time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339)}
	x.apply("kild_token.lost", ci, "create")
	var l []tokenRow
	call(t, "GET", "/v1/me/tokens", nil, &l)
	n := 0
	for _, r := range l {
		if r.Name == name && r.RevokedAt == "" {
			n++
		}
	}
	if n != 1 || drop.Load() {
		t.Errorf("%d tokens", n)
	}
	// Cut off before its secret reached the state: the next apply names the one before.
	x.apply("kild_token.again", ci, "create")
	if !x.warnedOf("There was a token") {
		t.Errorf("%v", x.warned)
	}
}

func peek(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(b)))
	return string(b)
}

// Edge case 14.
func TestOldServer(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/schemas/") {
			_, _ = w.Write([]byte(`{"version":"0.1.4"}`))
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"status":404,"code":"not_found","title":"No such endpoint","detail":"PUT /v1/x is not part of the API. See /v1/docs."}`))
	}))
	defer hs.Close()
	x := newTF(t, m{"url": hs.URL, "token": "t"})
	web := m{"environment": "env_1", "key": "web", "image": "nginx:1"}
	if o := x.run("kild_service.web", web, false); !strings.Contains(o.err, "runs Kild 0.1.4") || !strings.Contains(o.err, "sudo kild update") {
		t.Errorf("%+v", o)
	}
	// An old server is no deleted resource.
	x.states["kild_service.web"] = &instance{typ: "kild_service", state: x.value(x.schemas["kild_service"], m{"environment": "env_1", "key": "web", "id": "res_1"})}
	if e := x.refresh("kild_service.web"); !strings.Contains(e, "too old") || x.states["kild_service.web"] == nil {
		t.Errorf("%q", e)
	}
}

// After a redirect Go sends a change as a GET, whose answer looks like success.
func TestRedirect(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://kild.example.com"+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	defer hs.Close()
	x := newTF(t, m{"url": hs.URL, "token": "t"})
	if o := x.run("kild_project.p", m{"name": "p"}, true); !strings.Contains(o.err, "Set url (or KILD_URL) to https://kild.example.com") || strings.Contains(o.err, "/v1/") || x.states["kild_project.p"] != nil {
		t.Errorf("%+v", o)
	}
}

// Edge case: the address or token of the provider comes from the same apply.
func TestUnknownProvider(t *testing.T) {
	x := newTF(t, m{"url": unknown{}, "token": "t"})
	x.states["kild_service.web"] = &instance{typ: "kild_service", state: x.value(x.schemas["kild_service"], m{"environment": "env_1", "key": "web", "id": "res_1", "image": "nginx:1"})}
	if e := x.refresh("kild_service.web"); e != "" || x.states["kild_service.web"] == nil {
		t.Errorf("%q", e)
	}
	if o := x.run("kild_service.new", m{"environment": "env_1", "key": "new", "image": "nginx:1"}, false); o.err != "" {
		t.Errorf("plan: %+v", o)
	}
	if e := x.imports("kild_service.x", "shop/production/web"); !strings.Contains(e, "not known yet") {
		t.Errorf("import: %q", e)
	}
	s := x.all.DataSourceSchemas["kild_project"]
	r, err := x.srv.ReadDataSource(context.Background(), &tfprotov6.ReadDataSourceRequest{TypeName: "kild_project", Config: x.dyn(x.value(s, m{"name": "shop"}))})
	must(t, r, err)
	if e := errorsOf(r.Diagnostics); !strings.Contains(e, "not known yet") {
		t.Errorf("data source: %q", e)
	}
}

// A change whose deployment nobody waited for to the end is made: an error would have it made anew.
func TestStoppedWaiting(t *testing.T) {
	x := newTF(t, m{"poll_interval_ms": 60000})
	env := x.project("slow")
	web := m{"environment": env, "key": "web", "image": "nginx:1", "timeouts": m{"create": "2s"}}
	if o := x.run("kild_service.web", web, true); o.err != "" || !x.warnedOf("Not known whether web runs") || x.states["kild_service.web"].tainted {
		t.Errorf("%+v %v", o, x.warned)
	}
}

// What waits for a person or a date ends the wait of an apply, in the words the server has for it.
func TestDecided(t *testing.T) {
	var src []byte
	for _, f := range []string{"gates/check.go", "gates/windows.go", "deploy/release_drive.go"} {
		b, err := os.ReadFile("../../../../core/" + f)
		src = append(src, must(t, b, err)...)
	}
	for _, words := range strings.Split(decided.String(), "|") {
		if !strings.Contains(string(src), words) {
			t.Errorf("no deployment waits with the words %q any more", words)
		}
	}
	for msg, want := range map[string]bool{
		"Waiting for scanner to be healthy (queued), and freezer to be healthy (starting).":                             false,
		"Waiting for the image scan (this project's scan policy is block at high).":                                     false,
		"Waiting for approval (0 of 1 so far): approve it in Change requests, with `kild approve crq_1`, or on GitHub.": true,
		"Waiting for db to be healthy (queued). The freeze “Holidays” holds deploys until Mon 4 Jan 09:00.":             true,
		"Deploys happen only inside the window “Nights”, which opens tomorrow at 22:00.":                                true,
		"Waiting for the release of rls_1 to end (release.on_new_deploy is wait): promote or abort it to go on.":        true,
		"Waiting for db to be healthy (paused: resume it to let this deploy go on).":                                    true,
	} {
		if decided.MatchString(msg) != want {
			t.Errorf("%q: %v", msg, !want)
		}
	}
}

// Neither is the 404 page of a proxy in front of Kild.
func TestProxyNotFound(t *testing.T) {
	hs := httptest.NewServer(http.NotFoundHandler())
	defer hs.Close()
	x := newTF(t, m{"url": hs.URL, "token": "t"})
	x.states["kild_service.web"] = &instance{typ: "kild_service", state: x.value(x.schemas["kild_service"], m{"environment": "env_1", "key": "web", "id": "res_1"})}
	if e := x.refresh("kild_service.web"); !strings.Contains(e, "proxy") || x.states["kild_service.web"] == nil {
		t.Errorf("%q", e)
	}
}

func TestNotConfigured(t *testing.T) {
	t.Setenv("KILD_URL", "")
	t.Setenv("KILD_TOKEN", "")
	x := newTF(t, m{"url": "http://127.0.0.1:1", "token": "t", "max_retries": 0})
	s := x.all
	for cfg, want := range map[string]string{`{}`: "KILD_URL", `{"url":"kild.example.com","token":"t"}`: "https://"} {
		var c m
		_ = json.Unmarshal([]byte(cfg), &c)
		r, err := x.srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: x.dyn(x.value(s.Provider, c))})
		must(t, r, err)
		if e := errorsOf(r.Diagnostics); !strings.Contains(e, want) {
			t.Errorf("%s: %q", cfg, e)
		}
	}
}

// Edge case 18: a state written by an earlier version still loads. Add a file
// here when an attribute changes its type, together with the upgrade.
func TestStateUpgrade(t *testing.T) {
	x := newTF(t, m{"url": "http://127.0.0.1:1", "token": "t"})
	for typ, state := range map[string]string{
		"kild_service":  `{"id":"res_1","environment":"env_1","key":"web","image":"nginx:1","replicas":2,"secret_names":["A"],"settings":{"value":{"release":{"steps":[10,50]}},"type":["object",{"release":["object",{"steps":["tuple",["number","number"]]}]}]},"an_attribute_that_is_gone":true}`,
		"kild_database": `{"id":"res_2","environment":"env_1","key":"db","allow_data_loss":true,"timeouts":{"create":"1h"}}`,
		"kild_token":    `{"id":"tok_1","name":"ci","expires_at":"2999-01-01T00:00:00Z","secret":"s"}`,
	} {
		r, err := x.srv.UpgradeResourceState(context.Background(), &tfprotov6.UpgradeResourceStateRequest{TypeName: typ, Version: 0, RawState: &tfprotov6.RawState{JSON: []byte(state)}})
		must(t, r, err)
		noErr(t, r.Diagnostics)
		if got := fromTFMap(x.back(x.schemas[typ], r.UpgradedState)); !strings.Contains(state, str(got["id"])) || got["id"] == nil {
			t.Errorf("%s: %v", typ, got)
		}
	}
}

// Everything Kild's export writes is an attribute here (core/iac/terraform.go).
func TestExportHasOnlyAttributes(t *testing.T) {
	b, err := os.ReadFile("../../../../core/iac/testdata/project.tf")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]*def{}
	for _, d := range defs() {
		have["kild_"+d.name] = d
	}
	blocks := regexp.MustCompile(`(?ms)^resource "(\w+)" "\w+" \{\n(.*?)^\}`).FindAllStringSubmatch(strings.ReplaceAll(string(b), "\r\n", "\n"), -1)
	if len(blocks) < 8 {
		t.Fatalf("%d resources", len(blocks))
	}
	for _, bl := range blocks {
		for _, a := range regexp.MustCompile(`(?m)^  (\w+) +=`).FindAllStringSubmatch(bl[2], -1) {
			if have[bl[1]] == nil || have[bl[1]].attrs[a[1]] == nil && a[1] != "depends_on" {
				t.Errorf("%s has no %s", bl[1], a[1])
			}
		}
	}
	if fileSecret("/etc/tls.key") != "FILE_ETC_TLS_KEY" {
		t.Error("the name of a file's secret differs from the export's")
	}
}

func TestValues(t *testing.T) {
	for _, c := range []struct {
		mine, server any
		want         bool
	}{
		{m{"a": m{"b": 1.0}}, m{"a": m{"b": 1.0, "c": 2.0}}, true},
		{m{"a": 1.0}, m{"a": 2.0}, false},
		{[]any{m{"kind": "generated"}}, []any{m{"kind": "generated", "host": "x"}}, true},
		{[]any{1.0}, []any{1.0, 2.0}, false},
		{[]any{}, nil, true}, {m{}, nil, true}, {"", nil, true}, {"x", nil, false}, {false, nil, false}, {nil, 3.0, true},
	} {
		if got := contained(c.mine, c.server); got != c.want {
			t.Errorf("contained(%v, %v) = %v", c.mine, c.server, got)
		}
	}
	p, _ := json.Marshal(patchOf(m{"a": 1.0, "b": m{"x": 1.0, "y": 2.0}, "c": 3.0}, m{"a": 1.0, "b": m{"y": 5.0}}))
	if string(p) != `{"a":1,"b":{"x":null,"y":5},"c":null}` {
		t.Errorf("patch %s", p)
	}
}
