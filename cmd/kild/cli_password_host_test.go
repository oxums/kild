//go:build !usercli

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// TestCLIPasswordResetOnHost: the owner gets back in with the data directory alone, without the server, a session or
// the master key. It says whose password it is and which database, keeps to the rules that are set, and leaves
// word for the server.
func TestCLIPasswordResetOnHost(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := filepath.Join(dir, "kild.db")
	reset := func(pw string) (string, error) {
		t.Helper()
		typed(t, pw+"\n")
		return runCmd(t, passwordCmd(), nil, false, "reset", "--data", dir, "--password-stdin")
	}
	if _, err := reset("a new password"); codeOf(err) != "no_database" || !strings.Contains(err.Error(), db) {
		t.Errorf("%v", err)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("it made an empty database there")
	}
	boot, err := bootConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := openConfiguredStore(ctx, dir, boot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reset("a new password"); codeOf(err) != "setup_pending" {
		t.Errorf("without an owner: %v", err)
	}
	cfg := config.NewResolver(st.ConfigStore(), nil)
	for key, v := range map[string]any{"auth.argon2.memory": 8 * 1024, "auth.argon2.time": 1, "auth.password.min_length": 12} {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	a := auth.New(auth.Options{Store: st, Config: cfg})
	tok, err := a.EnsureSetupToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner, session, err := a.Setup(ctx, auth.SetupInput{Token: tok, Name: "Ada", Email: "ada@example.com", Password: "correct horse battery"}, auth.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reset("only eleven"); codeOf(err) != "weak_password" || !strings.Contains(err.Error(), "at least 12 characters") {
		t.Errorf("the rules are settings of the instance: %v", err)
	}
	if _, err := runCmd(t, passwordCmd(), nil, false, "reset", "--data", dir); codeOf(err) != "input_required" {
		t.Errorf("no terminal to ask in: %v", err)
	}
	if _, err := a.AuthenticateSecret(ctx, session, ""); err != nil {
		t.Errorf("a refused one ended the session: %v", err)
	}

	out, err := reset("a new password") // open beside the command, as a running server has it
	if err != nil || !strings.Contains(out, "A new password for the owner, ada@example.com") || !strings.Contains(out, "Database: "+db) || strings.Contains(out, notInUse) || !strings.Contains(out, "Browsers signed out: 1.") || strings.Contains(out, "a new password\n") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := a.AuthenticateSecret(ctx, session, ""); err == nil {
		t.Error("the old session still opens")
	}
	if _, err := a.CheckLogin(ctx, "ada@example.com", "a new password", ""); err != nil {
		t.Errorf("the new one: %v", err)
	}
	left, err := st.ClaimJobs(ctx, "test", []string{auth.JobPasswordReset}, 5, time.Now().Add(time.Second), time.Minute)
	if err != nil || len(left) != 1 || !strings.Contains(string(left[0].Args), owner.User.ID) {
		t.Errorf("the server that runs beside it hears of %+v %v", left, err)
	}
	log, err := st.ListAudit(ctx, audit.Filter{Action: "auth.password_reset"}, store.Page{Limit: 5})
	if err != nil || len(log.Items) != 1 || !strings.Contains(string(log.Items[0].Meta), "kild password reset on the server's host") {
		t.Errorf("%+v %v", log, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := reset("one more password"); err != nil || !strings.Contains(out, notInUse) {
		t.Errorf("nobody uses this one: %v\n%s", err, out)
	}

	// What it says about the way to run it.
	h := &hostStore{dir: "/var/lib/kild", command: resetCommand}
	if err := h.problem(fs.ErrPermission); codeOf(err) != "permission_denied" || !strings.Contains(err.Error(), "Not allowed to open /var/lib/kild") {
		t.Errorf("%v", err)
	}
	t.Setenv("KILD_STORE_ENGINE", "postgres")
	t.Setenv("KILD_STORE_URL", "postgres://kild:very-secret@127.0.0.1:1/kild?connect_timeout=1")
	if out, err := reset("a new password"); err == nil || strings.Contains(out+err.Error(), "very-secret") {
		t.Errorf("a database that does not answer: %v\n%s", err, out)
	}
}
