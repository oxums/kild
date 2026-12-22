package vars

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

func TestResolveEnvironment(t *testing.T) {
	d := testDoc()
	api := d.Resources["res_api"]
	api.Variables["PORT"] = domain.Variable{Value: "3000"}
	api.Variables["BUILD_ONLY"] = domain.Variable{Value: "b", Scope: domain.VarBuild}
	api.Variables["MISSING"] = domain.Variable{Value: "x${{ ghost.NOPE }}y"}
	api.SharedVariables = []string{"REGION", "GONE"}
	d.Resources["res_db"].Variables = map[string]domain.Variable{
		"POSTGRES_USER": {Value: "app"}, "POSTGRES_DB": {Value: "main"},
		"POSTGRES_PASSWORD": {Value: "sealed-blob", Sealed: true},
	}
	open := func(_ context.Context, owner, name, sealed string) (string, error) {
		if owner != "res_db" || name != "POSTGRES_PASSWORD" || sealed != "sealed-blob" {
			t.Fatalf("open %s %s %s", owner, name, sealed)
		}
		return "s3cret", nil
	}
	platform := func(id string) map[string]string {
		host := map[string]string{"res_api": "api", "res_web": "web-app", "res_db": "db"}[id]
		return map[string]string{"KILD": "1", "KILD_PRIVATE_DOMAIN": host + ".internal", "PORT": "8080", "KILD_DEPLOYMENT_ID": "dep_1"}
	}
	r, err := Resolve(context.Background(), Input{Doc: d, ResourceID: "res_api", Platform: platform, Open: open, RailwayAliases: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"DATABASE_URL":           "postgresql://app:s3cret@db.internal:5432/main",
		"HOST":                   "web-app.internal",
		"PORT":                   "3000", // the user's PORT wins
		"REGION":                 "eu",
		"KILD_PRIVATE_DOMAIN":    "api.internal",
		"RAILWAY_PRIVATE_DOMAIN": "api.internal",
		"KILD_DEPLOYMENT_ID":     "dep_1",
		"MISSING":                "xy",
	}
	for k, v := range want {
		if r.Run[k] != v {
			t.Errorf("run %s = %q, want %q", k, r.Run[k], v)
		}
	}
	if _, ok := r.Run["BUILD_ONLY"]; ok || r.Build["BUILD_ONLY"] != "b" {
		t.Error("build scope")
	}
	if _, ok := r.Build["KILD_DEPLOYMENT_ID"]; ok {
		t.Error("deployment id is run time only")
	}
	if !r.Secret["DATABASE_URL"] || r.Secret["HOST"] {
		t.Errorf("taint %v", r.Secret)
	}
	if len(r.Warnings) != 2 || !strings.Contains(strings.Join(r.Warnings, "\n"), "ghost.NOPE") {
		t.Errorf("warnings %q", r.Warnings)
	}

	// No aliases when switched off.
	r, _ = Resolve(context.Background(), Input{Doc: d, ResourceID: "res_api", Platform: platform, Open: open})
	if _, ok := r.Run["RAILWAY_PRIVATE_DOMAIN"]; ok {
		t.Error("alias without RailwayAliases")
	}

	// A cycle is an error naming the path.
	api.Variables["A"] = domain.Variable{Value: "${{ B }}"}
	api.Variables["B"] = domain.Variable{Value: "${{ A }}"}
	_, err = Resolve(context.Background(), Input{Doc: d, ResourceID: "res_api", Platform: platform, Open: open})
	if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), "API.A → API.B → API.A") {
		t.Fatalf("cycle: %v", err)
	}
}

func TestSealRoundTrip(t *testing.T) {
	ctx := context.Background()
	kr := secrets.NewEphemeral()
	ks := &memKeys{rows: map[string]*secrets.DataKey{}}
	s, err := Seal(ctx, kr, ks, "prj_1", "env_1", "res_1", "TOKEN", "hunter2")
	if err != nil || !secrets.IsSealed(s) || strings.Contains(s, "hunter2") {
		t.Fatalf("seal %q %v", s, err)
	}
	if pt, err := NewOpener(kr, ks, "env_1")(ctx, "res_1", "TOKEN", s); err != nil || pt != "hunter2" {
		t.Fatalf("open %q %v", pt, err)
	}
	// Bound to environment, owner and name.
	if _, err := NewOpener(kr, ks, "env_2")(ctx, "res_1", "TOKEN", s); err == nil {
		t.Fatal("opened in another environment")
	}
	if _, err := NewOpener(kr, ks, "env_1")(ctx, "res_1", "OTHER", s); err == nil {
		t.Fatal("opened under another name")
	}
}

func TestExpandFunctions(t *testing.T) {
	out, err := ExpandFunctions("pw=${{ secret(12, ab) }} n=${{ randomInt(5, 5) }} keep=${{ API.X }}")
	if err != nil {
		t.Fatal(err)
	}
	pw, _, _ := strings.Cut(strings.TrimPrefix(out, "pw="), " ")
	if len(pw) != 12 || strings.Trim(pw, "ab") != "" || !strings.Contains(out, "n=5 ") || !strings.HasSuffix(out, "keep=${{ API.X }}") {
		t.Fatalf("got %q", out)
	}
	for _, bad := range []string{"${{ secret(0) }}", "${{ randomInt(3, 1) }}", "${{ nope() }}"} {
		if _, err := ExpandFunctions(bad); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"PORT", "RAILWAY_X", "_a1"} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "1A", "A-B", "KILD_X", "KILD"} {
		if ValidateName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSuggest(t *testing.T) {
	r := &domain.Resource{Variables: map[string]domain.Variable{"HAVE": {Value: "1"}}}
	got := Suggest(r, map[string]string{
		".env":               "REAL_SECRET=nope",
		".env.example":       "# comment\nexport DATABASE_URL=\"postgres://x\"\nHAVE=2\nSTRIPE_SECRET_KEY= # set me\nKILD_X=1",
		"docker-compose.yml": "services:\n  web:\n    environment:\n      - NODE_ENV=production\n  db:\n    environment:\n      POSTGRES_DB: app\n",
	})
	names := []string{}
	for _, s := range got {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "DATABASE_URL,NODE_ENV,POSTGRES_DB,STRIPE_SECRET_KEY" {
		t.Fatalf("got %v", names)
	}
	if got[0].Value != "postgres://x" || !got[3].Sealed || got[3].Value != "" || got[1].Source != "docker-compose.yml" {
		t.Errorf("details %+v", got)
	}
}

// memKeys is an in-memory secrets.KeyStore.
type memKeys struct{ rows map[string]*secrets.DataKey }

func (m *memKeys) GetDataKey(_ context.Context, id string) (*secrets.DataKey, error) {
	return m.rows[id], nil
}
func (m *memKeys) ScopeDataKey(_ context.Context, scope, scopeID string) (*secrets.DataKey, error) {
	for _, k := range m.rows {
		if k.Scope == scope && k.ScopeID == scopeID {
			return k, nil
		}
	}
	return nil, nil
}
func (m *memKeys) InsertDataKey(ctx context.Context, k *secrets.DataKey) (*secrets.DataKey, error) {
	if old, _ := m.ScopeDataKey(ctx, k.Scope, k.ScopeID); old != nil {
		return old, nil
	}
	m.rows[k.ID] = k
	return k, nil
}
func (m *memKeys) ListDataKeys(context.Context) ([]*secrets.DataKey, error)        { return nil, nil }
func (m *memKeys) UpdateDataKeyWrap(context.Context, string, string, []byte) error { return nil }

// A connection string that is on without a value fails the deployment; one that is off is a warning.
func TestResolveBrokenConnectionString(t *testing.T) {
	d := testDoc()
	d.Resources["res_kv"] = &domain.Resource{Kind: domain.KindKV, Name: "Sessions"}
	d.Resources["res_api"].Variables = map[string]domain.Variable{"CACHE": {Value: "${{ Sessions.REDIS_URL }}"}}
	why := ""
	in := Input{Doc: d, ResourceID: "res_api", Platform: func(string) map[string]string { return nil }, Broken: func(id string) string {
		if id != "res_kv" {
			t.Errorf("asked about %s", id)
		}
		return why
	}}
	if r, err := Resolve(context.Background(), in); err != nil || len(r.Warnings) != 1 {
		t.Fatalf("off: %v %+v", err, r)
	}
	why = "the key cannot be read"
	if _, err := Resolve(context.Background(), in); err == nil || !strings.Contains(err.Error(), "Sessions.REDIS_URL") || !strings.Contains(err.Error(), why) {
		t.Fatalf("on: %v", err)
	}
}
