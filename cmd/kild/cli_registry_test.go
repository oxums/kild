package main

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
)

// The token comes from standard input, there is no flag for it, and removing asks.
func TestRegistryCommand(t *testing.T) {
	login := obj{"id": "rlg_1", "scope": "instance", "host": "ghcr.io", "username": "octocat", "hint": "…6789", "place": "This Kild",
		"check": obj{"ok": true, "code": "ok", "title": "ghcr.io takes this login", "at": "2026-12-20T03:00:00Z"},
		"uses":  []obj{{"projectName": "shop", "environmentName": "production", "name": "web"}}}
	list := obj{"items": []obj{}, "presets": []obj{}, "for": obj{"host": "ghcr.io"}}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/registry-logins":              func(w http.ResponseWriter, r *http.Request) { reply(list)(w, r) },
		"POST /v1/registry-logins":             reply(obj{"login": login}),
		"PATCH /v1/registry-logins/rlg_1":      reply(login),
		"DELETE /v1/registry-logins/rlg_1":     reply(obj{}),
		"POST /v1/registry-logins/rlg_1/check": reply(obj{"ok": false, "code": "wrong_token", "title": "ghcr.io refused this login", "message": "Make a new token."}),
	})
	pipe := func(s string) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.WriteString(s)
		_ = w.Close()
		was := os.Stdin
		os.Stdin = r
		t.Cleanup(func() { os.Stdin = was; _ = r.Close() })
	}
	run := func(yes bool, args ...string) (string, error) {
		t.Helper()
		out, errs, err := runPlacement(t.Context(), t, f, false, yes, registryCommand(), args...)
		if strings.Contains(out+errs, "ghp_secret") {
			t.Errorf("%v shows the token", args)
		}
		return out, err
	}
	pipe("ghp_secret\n")
	if _, err := run(false, "add", "ghcr.io", "--username", "octocat", "--stdin"); err != nil {
		t.Fatal(err)
	}
	if b := f.body(t, "POST /v1/registry-logins"); b["token"] != "ghp_secret" || b["host"] != "ghcr.io" || b["username"] != "octocat" || b["scope"] != "instance" {
		t.Errorf("%v", b)
	}
	pipe("ghp_secret")
	if _, err := run(false, "add", "https://ghcr.io/acme/app:1", "--username", "octocat", "--stdin"); err != nil {
		t.Fatal(err)
	}
	if b := f.body(t, "POST /v1/registry-logins"); b["host"] != "ghcr.io" || b["path"] != "acme/app" {
		t.Errorf("a path in the host: %v", b)
	}
	pipe("")
	var ce *cliError
	if _, err := run(false, "add", "ghcr.io", "--username", "octocat", "--stdin"); !errors.As(err, &ce) || ce.Code != "input_required" {
		t.Errorf("an empty pipe: %v", err)
	}

	list["items"] = []obj{login}
	pipe("ghp_secret")
	if out, err := run(false, "add", "ghcr.io", "--stdin"); err != nil || !strings.Contains(out, "replaced") {
		t.Errorf("a second time: %v", err)
	}
	if b := f.body(t, "PATCH /v1/registry-logins/rlg_1"); b["token"] != "ghp_secret" {
		t.Errorf("%v", b)
	}
	if out, err := run(false, "ls"); err != nil || !strings.Contains(out, "octocat") || !strings.Contains(out, "1 service") {
		t.Errorf("ls: %v", err)
	}
	if _, err := run(false, "check", "ghcr.io"); !errors.As(err, &ce) || ce.Code != "wrong_token" {
		t.Errorf("check: %v", err)
	}
	if _, err := run(false, "check", "quay.io:443"); !errors.As(err, &ce) || ce.Code != "not_found" {
		t.Errorf("check of a host without a login: %v", err)
	}
	pipe(`{"auths":{}}`)
	if _, err := run(false, "add", "ghcr.io", "--stdin"); !errors.As(err, &ce) || ce.Code != "usage" {
		t.Errorf("a Docker config with a host: %v", err)
	}
	if _, err := run(false, "rm", "ghcr.io"); !errors.As(err, &ce) || ce.Code != "confirmation_required" || f.count("DELETE /v1/registry-logins/rlg_1") != 0 {
		t.Errorf("rm without a yes: %v", err)
	}
	if _, err := run(true, "rm", "ghcr.io"); err != nil || f.count("DELETE /v1/registry-logins/rlg_1") != 1 {
		t.Errorf("rm --yes: %v", err)
	}
	if _, err := run(false, "rm", "quay.io"); !errors.As(err, &ce) || ce.Code != "not_found" {
		t.Errorf("rm of none: %v", err)
	}
}
