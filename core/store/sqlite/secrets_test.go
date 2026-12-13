package sqlite

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
)

var setTestSecret = config.NewString("test.sqlite.secret", "", config.IsSecret(), config.In(config.ScopeProject))

func rawOverride(t *testing.T, s *Store, ref config.Ref, key string) string {
	t.Helper()
	var v string
	if err := s.w.QueryRow(`SELECT value FROM config_overrides WHERE scope = ? AND scope_id = ? AND key = ?`, ref.Scope, ref.ID, key).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSecretSettingsAreSealedAtRest(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "kild.db")
	master := secrets.NewKey()
	keys, _ := secrets.New(master)
	s, err := Open(ctx, Options{Path: path, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	ref := config.Ref{Scope: config.ScopeProject, ID: "prj_1"}
	if err := s.SetOverride(ctx, config.Override{Ref: ref, Key: setTestSecret.Key, Value: json.RawMessage(`"hunter2"`)}); err != nil {
		t.Fatal(err)
	}
	raw := rawOverride(t, s, ref, setTestSecret.Key)
	if strings.Contains(raw, "hunter2") || !strings.HasPrefix(raw, `"`+secrets.Prefix) {
		t.Fatalf("stored in plaintext: %s", raw)
	}
	evs, _ := s.EventsAfter(ctx, 0, nil, 0)
	for _, e := range evs {
		if strings.Contains(string(e.Payload), "hunter2") || strings.Contains(string(e.Payload), secrets.Prefix) {
			t.Fatalf("secret in event: %s", e.Payload)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// A fresh process with the same master key reads it back.
	keys2, _ := secrets.New(master)
	s, err = Open(ctx, Options{Path: path, Secrets: keys2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := keys2.Verify(ctx, s); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListOverrides(ctx, []config.Ref{ref})
	if err != nil || len(got) != 1 || string(got[0].Value) != `"hunter2"` {
		t.Fatalf("read back: %+v %v", got, err)
	}

	// A plaintext row from before encryption is sealed once, idempotently.
	inst := config.Ref{Scope: config.ScopeInstance}
	if _, err := s.w.Exec(`INSERT INTO config_overrides (scope, scope_id, key, value, updated_at) VALUES ('instance', '', ?, '"legacy"', 0)`, setTestSecret.Key); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SealPlaintextSettings(ctx); err != nil || n != 1 {
		t.Fatalf("migrate: %d %v", n, err)
	}
	if n, _ := s.SealPlaintextSettings(ctx); n != 0 {
		t.Fatalf("second migration sealed %d rows", n)
	}
	if raw := rawOverride(t, s, inst, setTestSecret.Key); strings.Contains(raw, "legacy") {
		t.Fatalf("legacy row still plaintext: %s", raw)
	}
	if got, err := s.ConfigStore().ListOverrides([]config.Ref{inst}); err != nil || len(got) != 1 || string(got[0].Value) != `"legacy"` {
		t.Fatalf("read back legacy: %+v %v", got, err)
	}
}

func TestComponentEventsCarryNoConfig(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ci := &domain.ComponentInstance{Kind: "c", Component: "c/fake", Name: "x", Config: json.RawMessage(`{"token":"hunter2"}`)}
	if err := s.CreateComponentInstance(ctx, ci); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateComponentInstance(ctx, ci); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.EventsAfter(ctx, 0, nil, 0)
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	for _, e := range evs {
		if strings.Contains(string(e.Payload), "hunter2") {
			t.Fatalf("config in %s event: %s", e.Kind, e.Payload)
		}
	}
}

func TestDeletingAProjectShredsItsDataKey(t *testing.T) {
	ctx := context.Background()
	keys := secrets.NewEphemeral()
	s, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "kild.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ws := &domain.Workspace{Name: "W", Slug: "w"}
	if err := s.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "P"}
	if err := s.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	sealed, err := keys.Seal(ctx, s, secrets.Project(p.ID), "ad", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if dk, err := s.ScopeDataKey(ctx, "project", p.ID); err != nil || dk != nil {
		t.Fatalf("data key still stored: %v %v", dk, err)
	}
	if _, err := keys.Open(ctx, s, "ad", sealed); err == nil {
		t.Fatal("a value of a deleted project still decrypts")
	}
}
