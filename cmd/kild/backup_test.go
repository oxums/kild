package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKild serves the backup API from handlers keyed by "METHOD /path" and
// records every request body.
type fakeKild struct {
	mu     sync.Mutex
	bodies map[string][]string // "METHOD /path" → request bodies, in order
	srv    *httptest.Server
}

func newFakeKild(t *testing.T, routes map[string]http.HandlerFunc) *fakeKild {
	t.Helper()
	f := &fakeKild{bodies: map[string][]string{}}
	mux := http.NewServeMux()
	for pattern, h := range routes {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.bodies[pattern] = append(f.bodies[pattern], string(b))
			f.mu.Unlock()
			h(w, r)
		})
	}
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKild) body(t *testing.T, pattern string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	bs := f.bodies[pattern]
	if len(bs) == 0 {
		t.Fatalf("no request to %s", pattern)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(bs[len(bs)-1]), &m); err != nil {
		t.Fatalf("%s body %q: %v", pattern, bs[len(bs)-1], err)
	}
	return m
}

func (f *fakeKild) count(pattern string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies[pattern])
}

func reply(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(v) }
}

func rawReply(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) }
}

// runBackup runs `kild backup <args>` in a directory linked to production/db on the
// fake server and returns what it wrote to stdout and stderr.
func runBackup(t *testing.T, f *fakeKild, jsonOut, yes bool, args ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := writeLink(dir, &link{Server: f.srv.URL, ProjectID: "prj_1", ProjectName: "shop", EnvironmentID: "env_prod", EnvironmentName: "production", ServiceID: "res_db", ServiceName: "db"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	loadedConfig, flagJSON, flagYes = nil, jsonOut, yes
	var ob, eb bytes.Buffer
	oldOut, oldErr, oldFile := stdout, stderr, os.Stdout
	stdout, stderr = &tw{w: &ob, width: 100, uni: true}, &tw{w: &eb, width: 100, uni: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = pw
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(pr); got <- b }()
	defer func() {
		os.Stdout, stdout, stderr = oldFile, oldOut, oldErr
		loadedConfig, flagJSON, flagYes = nil, false, false
	}()
	cmd := backupCmd()
	cmd.SetArgs(append(args, "--server", f.srv.URL, "--token", "kild_pat_test"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err = cmd.Execute()
	_ = pw.Close()
	raw := <-got
	return ob.String() + string(raw), eb.String(), err
}

var hoursAgo = time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)

func TestBackupList(t *testing.T) {
	page1 := `{"items":[
	  {"id":"bak_01jaaaaaaaaaaaaaaaaaaaaaa1","resourceId":"res_db","resourceName":"db","state":"succeeded","trigger":"schedule","storedBytes":12000000,"durationMs":4200,"tiers":["daily"],"pinned":true,"createdAt":"` + hoursAgo + `","futureField":"kept"},
	  {"id":"bak_01jaaaaaaaaaaaaaaaaaaaaaa2","resourceId":"res_db","resourceName":"db","state":"failed","trigger":"manual","createdAt":"` + hoursAgo + `"}
	],"next":"c1"}`
	page2 := `{"items":[{"id":"bak_01jaaaaaaaaaaaaaaaaaaaaaa3","resourceName":"db","state":"queued","trigger":"manual","createdAt":"` + hoursAgo + `"}],"next":""}`
	var queries []string
	var mu sync.Mutex
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/backups": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			queries = append(queries, r.URL.RawQuery)
			mu.Unlock()
			if r.URL.Query().Get("after") == "c1" {
				_, _ = io.WriteString(w, page2)
				return
			}
			_, _ = io.WriteString(w, page1)
		},
	})
	for _, c := range []struct {
		name   string
		json   bool
		args   []string
		want   []string
		reject []string
	}{
		{"human", false, []string{"list"}, []string{"bak_01jaaaaaaaaaaaaaaaaaaaaaa1", "✔ succeeded", "12 MB", "3h ago", "pinned, daily", "✖ failed", "manual", "--all lists every one"}, []string{"aaaa3"}},
		{"json passthrough", true, []string{"list"}, []string{`"futureField": "kept"`, `"next": "c1"`}, nil},
		{"json all pages", true, []string{"list", "--all"}, []string{`"futureField": "kept"`, "aaaa3", `"next": ""`}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, _, err := runBackup(t, f, c.json, false, c.args...)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
			for _, w := range c.reject {
				if strings.Contains(out, w) {
					t.Errorf("output has %q:\n%s", w, out)
				}
			}
			if c.json && !json.Valid([]byte(out)) {
				t.Errorf("not one JSON document:\n%s", out)
			}
		})
	}
	if !strings.Contains(queries[0], "environmentId=env_prod") || strings.Contains(queries[0], "resourceId") {
		t.Errorf("list must default to the linked environment, all resources: %s", queries[0])
	}
}

func TestBackupDeleteConfirm(t *testing.T) {
	backups := map[string]string{
		"bak_01jok0000000000000XYZ123": "succeeded",
		"bak_01jfail000000000000FAIL1": "failed",
	}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/backups/{id}": func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "resourceName": "db", "state": backups[id], "storedBytes": 5 << 20, "createdAt": hoursAgo})
		},
		"DELETE /v1/backups/{id}": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
	})

	_, _, err := runBackup(t, f, false, false, "delete", "bak_01jok0000000000000XYZ123")
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "confirmation_required" || !strings.Contains(ce.Cmd, "--yes") || f.count("DELETE /v1/backups/{id}") != 0 {
		t.Fatalf("without a TTY or --yes nothing may be deleted: %v", err)
	}
	if _, _, err := runBackup(t, f, false, true, "delete", "bak_01jok0000000000000XYZ123"); err != nil {
		t.Fatal(err)
	}
	if got := f.body(t, "DELETE /v1/backups/{id}")["confirm"]; got != "XYZ123" {
		t.Errorf("confirm = %v, want the last 6 characters XYZ123", got)
	}
	if _, _, err := runBackup(t, f, false, false, "delete", "bak_01jfail000000000000FAIL1"); err != nil {
		t.Fatalf("a failed backup needs no confirmation: %v", err)
	}
	if got, ok := f.body(t, "DELETE /v1/backups/{id}")["confirm"]; ok {
		t.Errorf("failed backup sent confirm %v", got)
	}
}

func TestBackupRestoreSwap(t *testing.T) {
	polls := 0
	var mu sync.Mutex
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/backups/{id}": reply(map[string]any{"id": "bak_1", "environmentId": "env_prod", "resourceId": "res_db", "resourceName": "db", "state": "succeeded", "sizeBytes": 1 << 20, "createdAt": hoursAgo}),
		"GET /v1/projects": reply(map[string]any{"projects": []any{map[string]any{"id": "prj_1", "name": "shop"}},
			"environments": []any{map[string]any{"id": "env_prod", "projectId": "prj_1", "name": "production"}, map[string]any{"id": "env_stg", "projectId": "prj_1", "name": "staging"}}}),
		"GET /v1/environments/env_stg/view": reply(map[string]any{"environment": map[string]any{"id": "env_stg", "name": "staging"},
			"resources": []any{map[string]any{"id": "res_db", "kind": "database", "name": "db"}}}),
		"POST /v1/restores": reply(map[string]any{"id": "rst_1", "backupId": "bak_1", "targetEnvironmentId": "env_stg", "targetResourceId": "res_db", "targetResourceName": "db", "state": "preparing",
			"steps": []any{map[string]any{"name": "download", "state": "running"}, map[string]any{"name": "restore", "state": "pending"}}}),
		"GET /v1/restores/{id}": func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			polls++
			n := polls
			mu.Unlock()
			state, s1, s2 := "restoring", "done", "running"
			if n > 1 {
				state, s2 = "ready", "done"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rst_1", "backupId": "bak_1", "targetEnvironmentId": "env_stg", "targetResourceName": "db", "state": state,
				"steps": []any{map[string]any{"name": "download", "state": s1}, map[string]any{"name": "restore", "state": s2}}})
		},
		"POST /v1/restores/{id}/swap": reply(map[string]any{"restore": map[string]any{"id": "rst_1", "state": "swapped"}, "changesetId": "chg_1"}),
	})
	_, errOut, err := runBackup(t, f, false, true, "restore", "bak_1", "--to-env", "staging", "--swap", "--poll", "1ms")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if b := f.body(t, "POST /v1/restores"); b["targetEnvironmentId"] != "env_stg" || b["targetResourceId"] != "res_db" || b["backupId"] != "bak_1" {
		t.Errorf("restore body %v", b)
	}
	mu.Lock()
	n := polls
	mu.Unlock()
	if n < 2 {
		t.Errorf("swapped before the restore was ready (%d polls)", n)
	}
	if got := f.body(t, "POST /v1/restores/{id}/swap")["confirm"]; got != "db" {
		t.Errorf("swap confirm = %v, want the target resource name", got)
	}
	for _, w := range []string{"Download", "Restore", "chg_1", "/p/prj_1/e/env_stg"} {
		if !strings.Contains(errOut, w) {
			t.Errorf("stderr lacks %q:\n%s", w, errOut)
		}
	}
}

func TestBackupPolicySetOnlyGivenFlags(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/resources/res_db/backup-policy": rawReply(`{"enabled":true,"inherited":true,"schedule":"0 3 * * *","timezone":"UTC",
			"retention":{"keepLast":7,"hourly":0,"daily":7,"weekly":4,"monthly":0},"destinationId":"bkd_1","method":"auto",
			"restoreTest":{"enabled":false,"schedule":""},"nextRunAt":"2026-12-14T03:00:00Z","detected":{"engine":"postgres","method":"dump","reason":"x"},"futureField":1}`),
		"PUT /v1/environments/env_prod/resources/res_db/backup-policy": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"enabled":false,"schedule":"0 3 * * *","retention":{"keepLast":7,"daily":14,"weekly":4}}`)
		},
		"GET /v1/backup-destinations": reply(map[string]any{"items": []any{}}),
	})
	if _, _, err := runBackup(t, f, false, false, "policy", "set", "--daily", "14", "--disable", "--restore-test"); err != nil {
		t.Fatal(err)
	}
	b := f.body(t, "PUT /v1/environments/env_prod/resources/res_db/backup-policy")
	ret, _ := b["retention"].(map[string]any)
	rt, _ := b["restoreTest"].(map[string]any)
	switch {
	case b["enabled"] != false, ret["daily"] != 14.0, rt["enabled"] != true:
		t.Errorf("given flags not applied: %v", b)
	case ret["keepLast"] != 7.0, ret["weekly"] != 4.0, b["schedule"] != "0 3 * * *", b["destinationId"] != "bkd_1", b["futureField"] != 1.0:
		t.Errorf("fields that were not given changed or were dropped: %v", b)
	case b["inherited"] != nil, b["nextRunAt"] != nil, b["detected"] != nil:
		t.Errorf("read-only fields sent back: %v", b)
	}
	_, _, err := runBackup(t, f, false, false, "policy", "set")
	var ce *cliError
	if !errors.As(err, &ce) || ce.What != "Nothing to change" {
		t.Errorf("no flags: %v", err)
	}
	_, _, err = runBackup(t, f, false, false, "policy", "set", "--enable", "--disable")
	if !errors.As(err, &ce) || ce.What != "Conflicting flags" {
		t.Errorf("--enable --disable: %v", err)
	}
}

func TestBackupNowWaitShowsViewError(t *testing.T) {
	failed := map[string]any{"id": "bak_9", "resourceName": "db", "state": "failed", "createdAt": hoursAgo,
		"error": map[string]any{"code": "disk_full", "what": "The destination is full", "why": "nas has 0 B free.", "fix": "Free space or pick another destination: kild backup policy set --destination r2"}}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"POST /v1/backups":     reply(map[string]any{"id": "bak_9", "resourceName": "db", "state": "queued", "createdAt": hoursAgo}),
		"GET /v1/backups/{id}": reply(failed),
	})
	_, errOut, err := runBackup(t, f, false, false, "now", "--wait", "--poll", "1ms", "--note", "pre-migration")
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "disk_full" || ce.What != "The destination is full" {
		t.Fatalf("got %v", err)
	}
	for _, w := range []string{"The destination is full", "nas has 0 B free.", "kild backup policy set --destination r2"} {
		if !strings.Contains(errOut, w) {
			t.Errorf("stderr lacks %q:\n%s", w, errOut)
		}
	}
	if b := f.body(t, "POST /v1/backups"); b["environmentId"] != "env_prod" || b["resourceId"] != "res_db" || b["note"] != "pre-migration" {
		t.Errorf("POST body %v", b)
	}
	// the same error object renders in show
	var buf bytes.Buffer
	tt := &tw{w: &buf, width: 100}
	b := apiBackup{ID: "bak_9", State: "failed", Error: &apiErr{What: "W", Why: "Y", Fix: "F"}}
	printBackup(tt, &b)
	if s := buf.String(); !strings.Contains(s, "W") || !strings.Contains(s, "why") || !strings.Contains(s, "F") {
		t.Errorf("show without what/why/fix:\n%s", s)
	}
}

func TestBackupDownload(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/backups/{id}/download": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Disposition", `attachment; filename="../../evil.kbk"`)
			_, _ = io.WriteString(w, "ciphertext")
		},
	})
	if _, _, err := runBackup(t, f, false, false, "download", "bak_1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile("evil.kbk"); err != nil || string(b) != "ciphertext" {
		t.Fatalf("saved %q %v (the server's name must lose its directories)", b, err)
	}
	wd, _ := os.Getwd()
	mine := filepath.Join(wd, "db.kbk")
	_ = os.WriteFile(mine, []byte("mine"), 0o600)
	_, _, err := runBackup(t, f, false, false, "download", "bak_1", "-o", mine)
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "file_exists" {
		t.Errorf("overwrote without --force: %v", err)
	}
}

func TestSwapIntoGroup(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": reply(map[string]any{"environment": map[string]any{"id": "env_prod", "name": "production"},
			"resources": []any{map[string]any{"id": "res_db", "kind": "database", "name": "db", "ha": map[string]any{"of": "res_db", "part": "database"}}}}),
		"GET /v1/restores/{id}":       reply(map[string]any{"id": "rst_1", "targetEnvironmentId": "env_prod", "targetResourceId": "res_db", "targetResourceName": "db", "state": "ready"}),
		"POST /v1/restores/{id}/swap": reply(map[string]any{"restore": map[string]any{"id": "rst_1", "state": "swapped"}, "changesetId": ""}),
	})
	_, _, err := runBackup(t, f, false, false, "restores", "swap", "rst_1")
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "confirmation_required" || !strings.Contains(ce.Why, "at once") {
		t.Fatalf("it does not say that a group restarts at once: %+v", err)
	}
	_, errOut, err := runBackup(t, f, false, true, "restores", "swap", "rst_1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errOut, "changeset") || !strings.Contains(errOut, "restarts from the restored copy now") {
		t.Fatalf("it says that something is staged:\n%s", errOut)
	}
}
