package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store/sqlite"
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
