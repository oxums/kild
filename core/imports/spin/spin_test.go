package spin

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/router"
)

// Published manifests, copied verbatim:
//
//   - http-outbound.toml: github.com/spinframework/spin-go-sdk, examples/http-outbound/spin.toml at
//     f2d68e67816b51e3c8c97d3216fa3c94b688c00e, Apache-2.0
//   - multi-trigger.toml: github.com/spinframework/containerd-shim-spin, images/spin-multi-trigger-app/spin.toml at
//     4f63874f88d2becad6160ee3978937a897e0cf34, Apache-2.0
//   - finicky-whiskers.toml: github.com/fermyon/finicky-whiskers, spin.toml (version 1) at
//     ed317bada4536842ae69ba9edd6e1ade332b8008, Apache-2.0

var limits = Limits{MaxBytes: 256 << 10, MaxComponents: 100, MaxEntries: 500}

func fixture(t *testing.T, name string) *App {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return parsed(t, string(b))
}

func parsed(t *testing.T, s string) *App {
	t.Helper()
	a, err := Parse([]byte(s), limits)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// plan maps a with everything the caller can decide left as it is.
func plan(a *App, change ...func(*Options)) *Plan {
	o := Options{Out: map[string]bool{}, Binds: a.Binds(),
		Value:  func(string) (string, bool) { return "", false },
		Shared: func(v string) string { return "APP_" + strings.ToUpper(v) },
		Store:  func(l string) string { return "app-" + l },
		DB:     func(e string) string { return DatabaseOf(e).Title },
		Rules:  func(string, []router.Rule) error { return nil }}
	for _, c := range a.Components {
		reason, _ := a.Unstartable(c.ID)
		o.Out[c.ID] = reason != ""
	}
	for _, f := range change {
		f(&o)
	}
	return a.Map(o)
}

func fn(t *testing.T, p *Plan, id string) *Function {
	t.Helper()
	i := slices.IndexFunc(p.Functions, func(f Function) bool { return f.ID == id })
	if i < 0 {
		t.Fatalf("no function %s in %+v", id, p.Functions)
	}
	return &p.Functions[i]
}

func lost(p *Plan, part string) *Lost {
	for i := range p.Lost {
		if strings.Contains(p.Lost[i].Component+": "+p.Lost[i].Item, part) {
			return &p.Lost[i]
		}
	}
	return nil
}

func TestPublishedManifests(t *testing.T) {
	a := fixture(t, "http-outbound.toml")
	p := plan(a)
	if got := fn(t, p, "hello").Net; !slices.Equal(got, []string{"random-data-api.fermyon.app:443", "postman-echo.com:443"}) {
		t.Errorf("hosts: %v", got)
	}
	if l := lost(p, "http://self"); l == nil || !slices.Equal(fn(t, p, "http-to-same-app").Net, []string{NoHost}) {
		t.Errorf("self: %+v", p.Lost)
	}
	if h := fn(t, p, "hello"); !h.Domain || len(h.Rules) != 1 || h.Rules[0].Then.Service != "http-to-same-app" {
		t.Errorf("routes: %+v", h)
	}

	a = fixture(t, "finicky-whiskers.toml")
	if a.Version != 1 || len(a.Components) != 7 {
		t.Fatalf("version 1: %+v", a)
	}
	p = plan(a)
	if reason, _ := a.Unstartable("redirect-to-index"); !strings.Contains(reason, "wagi") {
		t.Errorf("wagi: %q", reason)
	}
	if !slices.Equal(p.Stores, []string{"default"}) || fn(t, p, "tally").Vars["SPIN_KV_DEFAULT"] != "${{ app-default.KV_URL }}" {
		t.Errorf("stores: %v %v", p.Stores, fn(t, p, "tally").Vars)
	}
	if front := fn(t, p, "fileserver"); !front.Domain || len(front.Rules) != 5 {
		t.Errorf("front: %+v", front)
	}
	if lost(p, "highscore: SQLite") == nil || lost(p, "fileserver: Files") == nil {
		t.Errorf("lost: %+v", p.Lost)
	}
}

func TestSpinUnknownTrigger(t *testing.T) {
	a := fixture(t, "multi-trigger.toml")
	reason, fix := a.Unstartable("spin-redis-trigger")
	if !strings.Contains(reason, "redis trigger") || fix == "" {
		t.Fatalf("redis: %q %q", reason, fix)
	}
	p := plan(a)
	if len(p.Functions) != 1 || p.Functions[0].ID != "spin-http-trigger" || len(p.Databases) != 0 || len(p.Shared) != 0 || len(p.Unused) != 2 {
		t.Fatalf("everything else imports: %+v", p)
	}

	a = parsed(t, `spin_manifest_version = 2
[application]
name = "a"
[[trigger.http]]
route = "/..."
component = "x"
[[trigger.telepathy]]
component = "x"
[component.x]
source = "x.wasm"
`)
	p = plan(a)
	if l := lost(p, "x: telepathy trigger"); l == nil || l.Fix == "" || l.Line != 7 || len(p.Functions) != 1 {
		t.Fatalf("unknown: %+v", p)
	}
}

func TestVariablesAndDatabase(t *testing.T) {
	a := parsed(t, `spin_manifest_version = 2
[application]
name = "a"
[variables]
db_url = { default = "" }
db_host = { required = true }
greeting = { default = "hi" }
own_pg_url = { default = "postgres://u@db.example.com/x" }
bad = { default = "${{ Postgres.PGPASSWORD }}" }
unused = { default = "1" }
[[trigger.http]]
route = "/..."
component = "x"
[component.x]
source = "x.wasm"
allowed_outbound_hosts = ["postgres://{{ db_host }}:5432", "https://{{ greeting }}", "https://a.example:443..446", "http://10.0.0.0/8", "https://b.example:1..9000"]
key_value_stores = ["my-store", "my_store"]
environment = { PLAIN = "1", BAD = "${{ Postgres.PGPASSWORD }}", "KILD_X" = "1", "a-b" = "1" }
[component.x.variables]
url = "{{ db_url }}"
host = "{{ db_host }}"
text = "$${{ greeting }}, {{greeting}}"
own = "{{ own_pg_url }}"
bad = "{{ bad }}"
[component.y]
source = "y.wasm"
allowed_outbound_hosts = ["postgres://p.example", "mysql://m.example"]
variables = { which = "{{ db_url }}" }
[[trigger.http]]
route = "/y"
component = "y"
`)
	p := plan(a, func(o *Options) { o.Value = func(string) (string, bool) { return "api.example", true } })
	f := fn(t, p, "x")
	for k, want := range map[string]string{"SPIN_VARIABLE_URL": "${{ Postgres.DATABASE_URL }}", "SPIN_VARIABLE_HOST": "${{ Postgres.PGHOST }}", "SPIN_VARIABLE_TEXT": "$$${{ shared.APP_GREETING }}, ${{ shared.APP_GREETING }}",
		"SPIN_VARIABLE_OWN": "${{ shared.APP_OWN_PG_URL }}", "SPIN_KV_MY_STORE": "${{ app-my-store.KV_URL }}", "PLAIN": "1"} {
		if f.Vars[k] != want {
			t.Errorf("%s = %q, want %q", k, f.Vars[k], want)
		}
	}
	for _, k := range []string{"BAD", "KILD_X", "a-b"} {
		if _, ok := f.Vars[k]; ok || lost(p, "Variable "+k) == nil {
			t.Errorf("%s is not listed: %+v", k, p.Lost)
		}
	}
	if want := []string{"api.example:443", "a.example:443", "a.example:444", "a.example:445", "10.0.0.0/8:80"}; !slices.Equal(f.Net, want) {
		t.Errorf("net %v, want %v", f.Net, want)
	}
	// The notes and what is lost go into a file the user keeps: a variable's value has no place there.
	if n := strings.Join(f.Notes, " "); !strings.Contains(n, "https://{{ greeting }} is allowed") || strings.Contains(n+fmt.Sprint(p.Lost), "api.example") {
		t.Errorf("a value in %v %v", n, p.Lost)
	}
	for _, part := range []string{"my_store", "b.example", "m.example"} {
		if lost(p, part) == nil {
			t.Errorf("%s is not listed: %+v", part, p.Lost)
		}
	}
	if len(p.Unused) != 1 || !slices.Equal(p.Databases, []string{"postgres"}) {
		t.Errorf("unused %v, databases %v", p.Unused, p.Databases)
	}
}

func TestSchedules(t *testing.T) {
	for in, want := range map[string]string{"0 */5 * * * *": "*/5 * * * *", "0 0 3 * * 7": "0 3 * * 0", "30 * * * * *": "", "* * * * *": "", "0 0 0 L * *": "", "0 0 9 1-7 * 1": "", "0 0 9 1-7 * ?": "0 9 1-7 * ?"} {
		got, why := schedule(in)
		if got != want || (want == "") != (why != "") {
			t.Errorf("%q: %q %q", in, got, why)
		}
	}
}

// The rules send every path where Spin's own router would.
func TestRoutes(t *testing.T) {
	var b strings.Builder
	b.WriteString("spin_manifest_version = 2\n[application]\nname = \"a\"\n")
	for id, routes := range map[string][]string{"front": {"/...", "/users/me", "/a/:x/c"}, "users": {"/users/:id", "/users/:id/posts/..."}, "a": {"/a/..."}, "exact": {"/exact.html"}} {
		fmt.Fprintf(&b, "[component.%s]\nsource = \"x.wasm\"\n", id)
		for _, r := range routes {
			fmt.Fprintf(&b, "[[trigger.http]]\nroute = %q\ncomponent = %q\n", r, id)
		}
	}
	b.WriteString("[component.hidden]\nsource = \"x.wasm\"\n[[trigger.http]]\nroute = { private = true }\ncomponent = \"hidden\"\n[[trigger.http]]\nroute = \"/teapot\"\nstatic_response = { status_code = 418 }\n")
	p := plan(parsed(t, b.String()))
	front := fn(t, p, "front")
	if err := router.Validate(front.Rules, router.Limits{MaxRules: 50, MaxConditions: 20, MaxPattern: 512}, router.Caps{}, nil); err != nil {
		t.Fatal(err)
	}
	match := func(c router.Cond, path string) bool { return regexp.MustCompile(c.Value).MatchString(path) != c.Not }
	for path, want := range map[string]string{"/": "front", "/users": "front", "/users/7": "users", "/users/7/": "users", "/users/me": "front", "/users/7/posts": "users", "/users/7/posts/1/2": "users",
		"/a": "a", "/a/b": "a", "/a/b/c": "front", "/ab": "front", "/exact.html": "exact", "/exactXhtml": "front", "/users/7/x": "front"} {
		got := "front"
		for _, r := range front.Rules {
			ok := true
			for _, c := range append(slices.Clone(r.When.All), *r.When) {
				ok = ok && (c.Value == "" || match(c, path))
			}
			if ok {
				got = r.Then.Service
			}
		}
		if got != want {
			t.Errorf("%s goes to %s, want %s", path, got, want)
		}
	}
	if h := fn(t, p, "hidden"); h.Public || h.Domain {
		t.Errorf("private: %+v", h)
	}
	if l := lost(p, "Fixed answer at /teapot"); l == nil || !strings.Contains(l.Fix, "418") {
		t.Errorf("static: %+v", p.Lost)
	}
	p = plan(parsed(t, b.String()), func(o *Options) { o.Rules = func(string, []router.Rule) error { return errors.New("no route rules") } })
	if u := fn(t, p, "users"); !u.Domain || len(u.Notes) == 0 || len(fn(t, p, "front").Rules) != 0 {
		t.Errorf("without rules each has its own address: %+v", u)
	}
}

func TestHostileManifests(t *testing.T) {
	head := "spin_manifest_version = 2\n[application]\nname = \"a\"\n"
	comp := head + "[component.x]\nsource = \"x.wasm\"\n"
	many := func(n int, format string) string {
		var b strings.Builder
		b.WriteString(head)
		for i := range n {
			fmt.Fprintf(&b, format, i)
		}
		return b.String()
	}
	for name, c := range map[string]struct{ in, want string }{
		"empty":          {"", "no spin_manifest_version"},
		"not toml":       {"spin_manifest_version = 2\nname =", "line 2"},
		"version":        {"spin_manifest_version = 9", "is not one Kild knows"},
		"huge":           {strings.Repeat("#", limits.MaxBytes+1), "imports.spin.max_bytes"},
		"not text":       {"\xff\xfe", "UTF-8"},
		"deep arrays":    {head + "x = " + strings.Repeat("[", 9000) + strings.Repeat("]", 9000), "nested"},
		"deeper arrays":  {head + "x = " + strings.Repeat("[", 100_000), "TOML"},
		"deep keys":      {head + strings.Repeat("a.", 50_000) + "a = 1", "nested"},
		"components":     {many(10_000, "[component.c%d]\n"), "imports.spin.max_components"},
		"variables":      {many(5_000, "[variables.v%d]\ndefault = \"\"\n"), "ariables"},
		"no source":      {head + "[component.x]\n", "has no source"},
		"wrong type":     {comp + "files = 1\nkey_value_stores = \"default\"\n", "line 7"},
		"unknown target": {comp + "[[trigger.http]]\nroute = \"/\"\ncomponent = \"y\"\n", "does not have"},
		"no component":   {comp + "[[trigger.http]]\nroute = \"/\"\n", "either a component or a static_response"},
		"wildcard":       {comp + "[[trigger.http]]\nroute = \"/.../x\"\ncomponent = \"x\"\n", "before its end"},
		"route dots":     {comp + "[[trigger.http]]\nroute = \"/a/../b\"\ncomponent = \"x\"\n", ".. in it"},
		"control":        {comp + "[[trigger.http]]\nroute = \"/a\\u0007\"\ncomponent = \"x\"\n", "no path can have"},
		"nul":            {comp + "environment = { A = \"a\\u0000b\" }\n", "NUL"},
		"undefined":      {comp + "variables = { a = \"{{ nope }}\" }\n", "not under [variables]"},
		"open template":  {comp + "variables = { a = \"{{ nope\" }\n", "without the other one"},
	} {
		_, err := Parse([]byte(c.in), limits)
		var e *Error
		if !errors.As(err, &e) || !strings.Contains(err.Error(), c.want) || e.Fix == "" {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if err != nil && (len(err.Error()) > 1000 || strings.ContainsFunc(err.Error(), func(r rune) bool { return r < ' ' })) {
			t.Errorf("%s: the error is not one clean line: %q", name, err)
		}
	}
	// A default that is a template is text: it is not filled in a second time.
	a := parsed(t, comp+"variables = { v = \"{{ a }}\" }\n[variables]\na = { default = \"{{ b }}\" }\nb = { default = \"{{ a }}\" }\n[[trigger.http]]\nroute = \"/\"\ncomponent = \"x\"\n")
	if got := fn(t, plan(a), "x").Vars["SPIN_VARIABLE_V"]; got != "${{ shared.APP_A }}" {
		t.Errorf("templates: %q", got)
	}
	if got := Clean("a\x1b[31m\u202eb\nc"); got != "a[31mb c" {
		t.Errorf("clean: %q", got)
	}
}
