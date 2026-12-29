package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const cliShop = `{"projects":[{"id":"prj_1","name":"shop"}],"environments":[{"id":"env_1","projectId":"prj_1","name":"production"}],"resources":[{"id":"res_1","environmentId":"env_1","kind":"service","name":"web"}]}`

// TestCLIIssueKey: the DSN is on a line of its own, and only what was asked for is changed.
func TestCLIIssueKey(t *testing.T) {
	const at = "/v1/services/res_1/errors-key"
	f := newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/tree": rawReply(cliShop),
		"GET " + at:  rawReply(`{"enabled":false,"origins":[],"warnings":[],"counts":{}}`),
		"POST " + at: rawReply(`{"enabled":true,"dsn":"https://k@kild.example.com/1000000001","origins":["https://shop.example.com"],"oldKeyUntil":"2026-12-30T12:00:00Z","warnings":["mixed content"],"counts":{"received":3,"limited":1}}`)})
	run := func(yes bool, args ...string) (string, error) {
		c := issueKeyCmd()
		envRefFlags(c)
		return runCmd(t, verb(c), f, yes, args...)
	}
	if out, err := run(false, "web"); err != nil || !strings.Contains(out, "takes no errors from SDKs") || !strings.Contains(out, "kild issues key web --on") {
		t.Errorf("%v\n%s", err, out)
	}
	out, err := run(false, "web", "--on", "--origins", "https://shop.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nSENTRY_DSN=https://k@kild.example.com/1000000001\n", "only https://shop.example.com", "3 taken", "1 told to wait", "works until", "mixed content"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing:\n%s", want, out)
		}
	}
	if b := f.body(t, "POST "+at); len(b) != 2 || b["enabled"] != true {
		t.Errorf("%v", b)
	}
	if _, err := run(false, "web", "--on", "--off"); codeOf(err) != "usage" {
		t.Error(err)
	}
	if _, err := run(false, "web", "--renew", "--end-old"); codeOf(err) != "confirmation_required" || !strings.Contains(err.(*cliError).Cmd, "--renew") { //nolint:errorlint // codeOf looked
		t.Error(err)
	}
	if _, err := run(true, "web", "--renew", "--end-old"); err != nil || f.body(t, "POST "+at)["endOld"] != true || f.body(t, "POST "+at)["renew"] != true {
		t.Error(err)
	}
	if _, err := run(false, "web", "--any-origin"); err != nil || len(f.body(t, "POST "+at)["origins"].([]any)) != 0 {
		t.Error(err)
	}
}

// TestCLISourceMaps: what is in the folder goes to the newest deployment, under the address a browser asks for.
func TestCLISourceMaps(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	f := newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/tree": rawReply(cliShop),
		"GET /v1/resources/res_1/deployments": rawReply(`{"items":[{"id":"dep_9"}]}`),
		"POST /v1/deployments/dep_9/sourcemaps": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Query().Get("path"))
			mu.Unlock()
			rawReply(`{"path":"x","bytes":1}`)(w, r)
		}})
	dir := t.TempDir()
	for name, body := range map[string]string{"assets/a-1.js.map": `{"version":3}`, "assets/a-1.js": "x", "style.css.map": "{}", "node_modules/b/b.js.map": "{}"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runCmd(t, issueMapsCmd(), f, false, "upload", dir, "--service", "web", "--prefix", "/static")
	if err != nil || len(paths) != 1 || paths[0] != "/static/assets/a-1.js.map" || !strings.Contains(out, "1 source map for dep_9") {
		t.Errorf("%v %v\n%s", err, paths, out)
	}
	f = newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/tree": rawReply(cliShop), "GET /v1/resources/res_1/deployments": rawReply(`{"items":[{"id":"dep_9"}]}`),
		"GET /v1/deployments/dep_9/sourcemaps": rawReply(`{"items":[{"path":"/assets/a-1.js","bytes":2048}],"read":true,"note":"3 were left out"}`),
		"GET /v1/deployments/dep_8/sourcemaps": rawReply(`{"items":[],"read":false}`)})
	if out, err := runCmd(t, issueMapsCmd(), f, false, "list", "web"); err != nil || !strings.Contains(out, "/assets/a-1.js") || !strings.Contains(out, "3 were left out") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := runCmd(t, issueMapsCmd(), f, false, "list", "--deployment", "dep_8"); err != nil || !strings.Contains(out, "not looked at yet") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := runCmd(t, issueMapsCmd(), f, false, "upload", t.TempDir(), "--service", "web"); codeOf(err) != "not_found" {
		t.Error(err)
	}
}
