package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/events"
	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// iacServer starts a real API server in-process with a signed-in owner and
// points the CLI's client flags at it with a fresh personal token.
func iacServer(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(st.ConfigStore(), nil)
	for k, v := range map[string]any{"auth.argon2.memory": 8 * 1024, "auth.argon2.time": 1, "live.flush.interval": 5, "jobs.poll.interval": 50,
		"ai.prices.url": ""} { // never fetch models.dev in tests
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	bus, err := events.New(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	runner := jobs.New(st, cfg)
	host := component.New(component.Options{Store: api.ComponentStore{St: st}, Config: cfg, StateDir: filepath.Join(dir, "components"), Logger: slog.New(slog.DiscardHandler)})
	srv, err := api.New(api.Options{Store: st, Config: cfg, Bus: bus, Jobs: runner, Host: host, Version: "test", Logger: slog.New(slog.DiscardHandler), Keys: keys, DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	runner.Start(ctx)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	srv.Start(ctx)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		hs.Close()
		_ = runner.Stop(sctx)
		_ = host.Close(sctx)
		cancel()
		bus.Close()
		_ = st.Close()
	})

	setup, err := srv.Auth.EnsureSetupToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	post := func(path string, body, out any) {
		raw, _ := json.Marshal(body)
		res, err := hc.Post(hs.URL+path, "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 300 {
			t.Fatalf("POST %s: %d %s", path, res.StatusCode, b)
		}
		if out != nil {
			_ = json.Unmarshal(b, out)
		}
	}
	post("/v1/setup", map[string]string{"token": setup, "name": "Ada", "email": "ada@example.com", "password": "correct horse battery"}, nil)
	var tok struct{ Secret string }
	post("/v1/me/tokens", map[string]any{"type": "pat", "name": "iac-test", "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339)}, &tok)
	if tok.Secret == "" {
		t.Fatal("no token")
	}
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	loadedConfig = nil
	cf.server, cf.token, cf.timeout = hs.URL, tok.Secret, 30*time.Second
	t.Cleanup(func() { cf.server, cf.token, loadedConfig = "", "", nil })
	return hs.URL
}

// iacCmd resets the IaC flags and returns a command with a context.
func iacCmd(file string) *cobra.Command {
	iacf.file, iacf.project, iacf.out, iacf.output, iacf.message = file, "", "", "", ""
	iacf.envs, iacf.ts, iacf.terraform, iacf.command = nil, false, false, ""
	iacf.confirmDestructive, iacf.createEnvs, iacf.createProject, iacf.deploy, iacf.force = false, false, false, false, false
	flagJSON, flagYes = false, true
	c := &cobra.Command{}
	c.SetContext(context.Background())
	return c
}

// planCode runs kild plan and returns its exit code.
func planCode(t *testing.T, file string) int {
	t.Helper()
	err := runPlan(iacCmd(file))
	var code exitCode
	switch {
	case err == nil:
		return 0
	case errors.As(err, &code):
		return int(code)
	}
	t.Fatalf("kild plan %s: %v", file, err)
	return 1
}

// TestExamplesRoundTrip is the P2 exit "kild plan clean after kild pull for
// every example": a fresh project per example, kild apply (creating the
// project and environments), kild plan of the example (clean), kild pull,
// kild plan of the pulled file (exit 0), and a second pull byte-identical.
func TestExamplesRoundTrip(t *testing.T) {
	iacServer(t)
	examples, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*", ".kild", "project.yaml"))
	if len(examples) < 4 {
		t.Fatalf("expected at least 4 examples, found %v", examples)
	}
	for _, ex := range examples {
		name := filepath.Base(filepath.Dir(filepath.Dir(ex)))
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(ex)
			if err != nil {
				t.Fatal(err)
			}
			p, err := iac.Parse(src)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range p.FromEnvNames() {
				t.Setenv(n, "value-of-"+n)
			}
			file := filepath.Join(t.TempDir(), ".kild", "project.yaml")
			if err := writeFileAtomic(file, src); err != nil {
				t.Fatal(err)
			}
			// Before apply the project does not exist: plan must not report "no changes".
			if err := runPlan(iacCmd(file)); err == nil {
				t.Fatal("kild plan before the project exists reported no changes")
			}
			c := iacCmd(file)
			iacf.createProject, iacf.createEnvs = true, true
			if err := runApply(c, nil); err != nil {
				t.Fatalf("kild apply: %v", err)
			}
			if code := planCode(t, file); code != 0 {
				t.Fatalf("kild plan of the example right after apply: exit %d, want 0", code)
			}
			c = iacCmd(file)
			iacf.output = file
			if err := runPull(c); err != nil {
				t.Fatalf("kild pull: %v", err)
			}
			first, _ := os.ReadFile(file)
			if code := planCode(t, file); code != 0 {
				t.Fatalf("kild plan after kild pull: exit %d, want 0\n%s", code, first)
			}
			c = iacCmd(file)
			iacf.output = file
			if err := runPull(c); err != nil {
				t.Fatalf("second kild pull: %v", err)
			}
			second, _ := os.ReadFile(file)
			if !bytes.Equal(first, second) {
				t.Fatalf("second pull differs:\n%s\n---\n%s", first, second)
			}
			if bytes.Contains(first, []byte("value-of-")) || bytes.Contains(first, []byte("k1.")) {
				t.Fatalf("pull wrote a secret:\n%s", first)
			}
			if p.HasPR() && !bytes.Contains(first, []byte("\npr:")) {
				t.Fatalf("pull dropped the pr block:\n%s", first)
			}
		})
	}
}

// TestPullTerraform writes kild.tf, and never over what somebody changed in it.
func TestPullTerraform(t *testing.T) {
	iacServer(t)
	src, err := os.ReadFile(filepath.Join("..", "..", "examples", "web-db", ".kild", "project.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := iac.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range p.FromEnvNames() {
		t.Setenv(n, "value-of-"+n)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "project.yaml")
	if err := writeFileAtomic(file, src); err != nil {
		t.Fatal(err)
	}
	c := iacCmd(file)
	iacf.createProject, iacf.createEnvs = true, true
	if err := runApply(c, nil); err != nil {
		t.Fatal(err)
	}
	tf := filepath.Join(dir, "kild.tf")
	pull := func(force bool) error {
		c := iacCmd("")
		iacf.terraform, iacf.output, iacf.project, iacf.force = true, tf, p.File.Project, force
		return runPull(c)
	}
	if err := pull(false); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(tf)
	if !bytes.Contains(first, []byte("resource \"kild_")) || !bytes.Contains(first, []byte("import {")) || bytes.Contains(first, []byte("value-of-")) {
		t.Fatalf("kild.tf:\n%s", first)
	}
	if err := pull(false); err != nil {
		t.Errorf("the same file again: %v", err)
	}
	_ = os.WriteFile(tf, []byte("# mine\n"), 0o644)
	if err := pull(false); !hasCode(err, "local_changes") {
		t.Errorf("over a changed file: %v", err)
	}
	if err := pull(true); err != nil {
		t.Error(err)
	}
	if again, _ := os.ReadFile(tf); !bytes.Equal(first, again) {
		t.Errorf("--force wrote\n%s", again)
	}
	c = iacCmd("")
	iacf.terraform, iacf.output = true, "kild.yaml"
	if err := runPull(c); !hasCode(err, "usage") {
		t.Errorf("a .yaml: %v", err)
	}
}

// TestApplyRefusesStaleAndDestructive covers exit code 2, the 428 for
// deletions without confirmation, and the 409 for a stale saved plan.
func TestApplyRefusesStaleAndDestructive(t *testing.T) {
	base := iacServer(t)
	dir := t.TempDir()
	file := filepath.Join(dir, ".kild", "project.yaml")
	src := "version: 1\nproject: stale\nresources:\n  web: { kind: service, name: Web }\n  api: { kind: service, name: API }\nenvironments:\n  production: {}\n"
	if err := writeFileAtomic(file, []byte(src)); err != nil {
		t.Fatal(err)
	}
	c := iacCmd(file)
	iacf.createProject = true
	if err := runApply(c, nil); err != nil {
		t.Fatal(err)
	}
	// Removing api: plan exits 2; apply with --yes alone refuses (D8).
	if err := writeFileAtomic(file, []byte(strings.Replace(src, "  api: { kind: service, name: API }\n", "", 1))); err != nil {
		t.Fatal(err)
	}
	if code := planCode(t, file); code != 2 {
		t.Fatalf("plan with a removal: exit %d, want 2", code)
	}
	var ce *cliError
	if err := runApply(iacCmd(file), nil); !errors.As(err, &ce) || ce.Code != "confirmation_required" {
		t.Fatalf("apply without --confirm-destructive: %v", err)
	}
	// The server refuses too (428), whatever the client does.
	tg, err := loadTarget(iacCmd(file), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := tg.plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"content": string(tg.content), "hash": pl.Hash}
	if err := tg.c.do(context.Background(), http.MethodPost, "/v1/projects/"+tg.project.ID+"/iac/apply", nil, body, nil); !errors.As(err, &ce) || ce.Code != "confirmation_required" {
		t.Fatalf("server apply without confirmDestructive: %v", err)
	}
	// Save the plan, change the project behind its back, then apply the saved plan: 409.
	saved := filepath.Join(dir, "plan.json")
	c = iacCmd(file)
	iacf.out = saved
	if err := runPlan(c); err == nil {
		t.Fatal("plan with changes must exit 2")
	}
	other := filepath.Join(dir, "other.yaml")
	if err := writeFileAtomic(other, []byte(strings.Replace(src, "name: Web", "name: Website", 1))); err != nil {
		t.Fatal(err)
	}
	if err := runApply(iacCmd(other), nil); err != nil {
		t.Fatal(err)
	}
	c = iacCmd("")
	iacf.confirmDestructive = true
	if err := runApply(c, []string{saved}); !errors.As(err, &ce) || ce.Code != "plan_stale" || !strings.Contains(ce.Why, "production moved from r") {
		t.Fatalf("stale saved plan: %v", err)
	}
	// The schema is public and parses.
	res, err := http.Get(base + iac.SchemaPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var schema map[string]any
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&schema) != nil || schema["$defs"] == nil {
		t.Fatalf("schema: %d", res.StatusCode)
	}
	// Pull refuses to overwrite unapplied edits.
	if err := writeFileAtomic(file, []byte(strings.Replace(src, "name: API", "name: Api server", 1))); err != nil {
		t.Fatal(err)
	}
	c = iacCmd(file)
	iacf.output = file
	if err := runPull(c); !errors.As(err, &ce) || ce.Code != "local_changes" {
		t.Fatalf("pull over local edits: %v", err)
	}
}
