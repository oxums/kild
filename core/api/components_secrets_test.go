package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/plugins/ai/openai"
)

func TestComponentSecretsSealedAtRest(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cs := api.ComponentStore{St: st}

	rec := component.Record{ID: "ci_1", Component: "c/fake", Name: "x", Enabled: true,
		Config: json.RawMessage(`{"host":"db","token":"hunter2"}`), SecretPaths: []string{"/token"}}
	if err := cs.PutInstance(ctx, rec); err != nil {
		t.Fatal(err)
	}
	raw, _ := st.GetComponentInstance(ctx, "ci_1")
	if strings.Contains(string(raw.Config), "hunter2") || !strings.Contains(string(raw.Config), `"host":"db"`) {
		t.Fatalf("stored config: %s", raw.Config)
	}
	// Saved again without a known schema: the secret stays sealed.
	rec.SecretPaths, rec.Name = nil, "y"
	if err := cs.PutInstance(ctx, rec); err != nil {
		t.Fatal(err)
	}
	raw, _ = st.GetComponentInstance(ctx, "ci_1")
	if strings.Contains(string(raw.Config), "hunter2") {
		t.Fatalf("secret unsealed by a schemaless save: %s", raw.Config)
	}
	recs, err := cs.ListInstances(ctx)
	if err != nil || len(recs) != 1 || string(recs[0].Config) != `{"host":"db","token":"hunter2"}` {
		t.Fatalf("list: %+v %v", recs, err)
	}

	// A plaintext row from before encryption is sealed on start, once.
	if err := st.CreateComponentInstance(ctx, &domain.ComponentInstance{ID: "ci_2", Kind: "c", Component: "c/fake", Name: "old",
		Config: json.RawMessage(`{"token":"legacy"}`)}); err != nil {
		t.Fatal(err)
	}
	paths := func(context.Context, string) ([]string, error) { return []string{"/token"}, nil }
	if n, err := cs.SealPlaintextSecrets(ctx, paths); err != nil || n != 1 {
		t.Fatalf("migrate: %d %v", n, err)
	}
	if n, _ := cs.SealPlaintextSecrets(ctx, paths); n != 0 {
		t.Fatalf("second migration sealed %d", n)
	}
	raw, _ = st.GetComponentInstance(ctx, "ci_2")
	if strings.Contains(string(raw.Config), "legacy") {
		t.Fatalf("legacy secret still plaintext: %s", raw.Config)
	}
}

func TestReplaceRemovedComponentKeepsSealedKey(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cs := api.ComponentStore{St: st}
	rec := component.Record{ID: "ci_old", Component: openai.CompatID, Name: "ollama", Enabled: true,
		Config: json.RawMessage(`{"baseUrl":"http://gpu:11434/v1","apiKey":"sk-fake-1","defaultModel":"qwen3"}`), SecretPaths: []string{"/apiKey"}}
	if err := cs.PutInstance(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if n, err := cs.Replace(ctx, openai.CompatID, openai.ID, openai.FromCompat); err != nil || n != 1 {
		t.Fatalf("replace: %d %v", n, err)
	}
	if n, _ := cs.Replace(ctx, openai.CompatID, openai.ID, openai.FromCompat); n != 0 {
		t.Fatalf("second run replaced %d", n)
	}
	raw, _ := st.GetComponentInstance(ctx, "ci_old")
	if strings.Contains(string(raw.Config), "sk-fake-1") {
		t.Fatalf("key unsealed by the move: %s", raw.Config)
	}
	recs, err := cs.ListInstances(ctx)
	if err != nil || len(recs) != 1 {
		t.Fatalf("list: %+v %v", recs, err)
	}
	var cfg map[string]any
	_ = json.Unmarshal(recs[0].Config, &cfg)
	if recs[0].Component != openai.ID || recs[0].Name != "ollama" || cfg["apiKey"] != "sk-fake-1" || cfg["api"] != "chat-completions" || cfg["baseUrl"] != "http://gpu:11434/v1" {
		t.Fatalf("moved: %s %s", recs[0].Component, recs[0].Config)
	}
}

func TestDeletingAProviderDeletesPeoplesOwnKeys(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cs := api.ComponentStore{St: st}
	for _, id := range []string{"cmp_a", "cmp_b"} {
		if err := cs.PutInstance(ctx, component.Record{ID: id, Component: "ai/openai", Name: id, Config: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	keys := ai.New(&ai.Service{Store: st})
	for _, k := range [][2]string{{"usr_1", "cmp_a"}, {"usr_2", "cmp_a"}, {"usr_1", "cmp_b"}} {
		if err := keys.SetOwnKey(ctx, k[0], k[1], "sk-fake"); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := ai.OwnKeyCounts(ctx, st); err != nil || n["cmp_a"] != 2 || n["cmp_b"] != 1 {
		t.Fatalf("counts before: %v %v", n, err)
	}
	if err := cs.DeleteInstance(ctx, "cmp_a"); err != nil {
		t.Fatal(err)
	}
	if n, _ := ai.OwnKeyCounts(ctx, st); n["cmp_a"] != 0 || n["cmp_b"] != 1 {
		t.Fatalf("counts after deleting cmp_a: %v (want only cmp_b's key left)", n)
	}
	if k, _ := keys.OwnKey(ctx, "usr_1", "cmp_b"); k != "sk-fake" {
		t.Fatalf("another provider's key was touched: %q", k)
	}
	if err := cs.DeleteInstance(ctx, "cmp_a"); err != nil { // already gone: no error
		t.Fatal(err)
	}
}
