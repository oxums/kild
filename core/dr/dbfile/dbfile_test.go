package dbfile_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/dr/dbfile"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/store/sqlite/enginetest"
)

var ctx = store.WithActor(context.Background(), "usr_test")

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fill writes at least one row into most tables through store operations,
// with the awkward values: NULLs, blobs, floats, big ints, unicode, quotes.
func fill(t *testing.T, s *sqlite.Store) {
	t.Helper()
	u := &domain.User{Email: "ada@example.com", Name: "Ada \"Countess\" Lovelace ✨"}
	must(t, s.CreateUser(ctx, u))
	ws := &domain.Workspace{Name: "Team"}
	must(t, s.CreateWorkspace(ctx, ws, u.ID))
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, s.CreateProject(ctx, p))
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	must(t, s.CreateEnvironment(ctx, e, nil))
	cs, err := s.OpenChangeset(ctx, e.ID, u.ID)
	must(t, err)
	res, _ := json.Marshal(domain.Resource{Kind: domain.KindService, Name: "api", Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}})
	_, err = s.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: "res_api", Op: domain.PatchPut, Value: res})
	must(t, err)
	_, err = s.ApplyChangeset(ctx, cs.ID)
	must(t, err)
	must(t, s.SetPositions(ctx, p.ID, map[string]domain.Position{"res_api": {X: 12.5, Y: -0.1}}))
	d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_api", Revision: 2}
	must(t, s.CreateDeployment(ctx, d))
	_, err = s.TransitionDeployment(ctx, d.ID, domain.DeployQueued, domain.DeployBuilding, "build", "it's building")
	must(t, err)
	must(t, s.RecordWireTraffic(ctx, []domain.WireTraffic{{EnvironmentID: e.ID, A: "res_a", B: "res_b", LastSeen: time.Now(), BytesAToB: 1 << 40, BytesBToA: 7}}))
	ci := &domain.ComponentInstance{Kind: "c", Component: "docker", Name: "Docker", Config: json.RawMessage(`{"socket":"/var/run/docker.sock"}`)}
	must(t, s.CreateComponentInstance(ctx, ci))
	must(t, s.PutComponentGrant(ctx, &domain.ComponentGrant{InstanceID: ci.ID, SubjectKind: "workspace", SubjectID: ws.ID}))
	_, _, err = s.EnqueueJob(ctx, &domain.Job{Kind: "build", MaxAttempts: 3, Args: json.RawMessage(`{"a":1}`), UniqueKey: "build:res_api"})
	must(t, err)
	must(t, s.SetOverride(ctx, config.Override{Ref: config.Ref{Scope: config.ScopeProject, ID: p.ID}, Key: "store.page.default_limit", Value: json.RawMessage(`25`)}))
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim := &store.IdempotencyKey{Owner: u.ID, Key: "k1", Fingerprint: "fp", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
	_, _, err = s.ClaimIdempotencyKey(ctx, claim)
	must(t, err)
	claim.Status, claim.Body, claim.Header = 201, []byte{0, 1, 2, 0xff, '\n'}, map[string][]string{"X": {"y"}}
	must(t, s.FinishIdempotencyKey(ctx, claim))
	must(t, s.PutRecord(ctx, &store.Record{Kind: "webhook", Scope: "project", ScopeID: p.ID, Data: json.RawMessage(`{"url":"https://example.com/?a=1&b=<2>"}`)}))
	must(t, s.CreateSession(ctx, &domain.Session{UserID: u.ID, TokenHash: "h1", ExpiresAt: now.Add(time.Hour), LastSeenAt: now}))
	_, err = s.InsertDataKey(ctx, &secrets.DataKey{ID: "dk_1", Scope: "project", ScopeID: p.ID, MasterKeyID: "mk", Wrapped: []byte("\x00ciphertext\xfe"), CreatedAt: now})
	must(t, err)
}

func export(t *testing.T, s *sqlite.Store) (string, *dbfile.Manifest) {
	t.Helper()
	dir := t.TempDir()
	m, err := dbfile.Export(ctx, s, dbfile.DirWriter(dir), "test")
	must(t, err)
	return dir, m
}

func load(t *testing.T, s *sqlite.Store, dir string) {
	t.Helper()
	_, err := dbfile.Import(ctx, s, dbfile.DirReader(dir), dbfile.ImportOptions{})
	must(t, err)
}

// same fails unless two dumps hold the same tables, columns and rows.
func same(t *testing.T, a, b string, ma, mb *dbfile.Manifest) {
	t.Helper()
	if ma.SchemaVersion != mb.SchemaVersion || len(ma.Tables) != len(mb.Tables) {
		t.Fatalf("manifests differ: %d tables v%d vs %d tables v%d", len(ma.Tables), ma.SchemaVersion, len(mb.Tables), mb.SchemaVersion)
	}
	for i, ta := range ma.Tables {
		tb := mb.Tables[i]
		if ta.Name != tb.Name || strings.Join(ta.Columns, ",") != strings.Join(tb.Columns, ",") || ta.Rows != tb.Rows {
			t.Errorf("table %d: %s %v (%d rows) vs %s %v (%d rows)", i, ta.Name, ta.Columns, ta.Rows, tb.Name, tb.Columns, tb.Rows)
			continue
		}
		fa, _ := os.ReadFile(filepath.Join(a, ta.Name+".ndjson"))
		fb, _ := os.ReadFile(filepath.Join(b, tb.Name+".ndjson"))
		if !bytes.Equal(fa, fb) {
			t.Errorf("%s differs:\n%s\nvs\n%s", ta.Name, fa, fb)
		}
	}
}

func TestSQLiteRoundTrip(t *testing.T) {
	src := enginetest.OpenSQLite(t)
	fill(t, src)
	dir, m := export(t, src)
	if m.Rows() < 15 {
		t.Fatalf("export too small: %d rows", m.Rows())
	}
	dst := enginetest.OpenSQLite(t)
	load(t, dst, dir)
	dir2, m2 := export(t, dst)
	same(t, dir, dir2, m, m2)
	// The loaded store works: ids, sequences and the outbox continue.
	head, _ := src.HeadSeq(ctx)
	if h2, _ := dst.HeadSeq(ctx); h2 != head {
		t.Errorf("HeadSeq %d after load, want %d", h2, head)
	}
	must(t, dst.Tx(ctx, func(tx store.Tx) error { return tx.Emit(store.NewEvent(ctx, "instance", "x", "", nil)) }))
	if h3, _ := dst.HeadSeq(ctx); h3 != head+1 {
		t.Errorf("HeadSeq %d after a new event, want %d", h3, head+1)
	}
}

func TestImportRefusals(t *testing.T) {
	src := enginetest.OpenSQLite(t)
	fill(t, src)
	dir, _ := export(t, src)

	// A non-empty target.
	if _, err := dbfile.Import(ctx, src, dbfile.DirReader(dir), dbfile.ImportOptions{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("non-empty target: %v", err)
	}
	// A damaged file.
	p := filepath.Join(dir, "users.ndjson")
	raw, _ := os.ReadFile(p)
	must(t, os.WriteFile(p, bytes.Replace(raw, []byte("Ada"), []byte("Eve"), 1), 0o600))
	if _, err := dbfile.Import(ctx, enginetest.OpenSQLite(t), dbfile.DirReader(dir), dbfile.ImportOptions{}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("damaged file: %v", err)
	}
	must(t, os.WriteFile(p, raw, 0o600))
	// A newer schema.
	m, err := dbfile.ReadManifest(dbfile.DirReader(dir))
	must(t, err)
	m.SchemaVersion += 100
	b, _ := json.Marshal(m)
	must(t, os.WriteFile(filepath.Join(dir, dbfile.ManifestFile), b, 0o600))
	if _, err := dbfile.Import(ctx, enginetest.OpenSQLite(t), dbfile.DirReader(dir), dbfile.ImportOptions{}); err == nil || !strings.Contains(err.Error(), "upgrade kild") {
		t.Errorf("newer schema: %v", err)
	}
}

// SQLite → engine → SQLite, row for row.
func crossEngine(t *testing.T, open func(*testing.T) *sqlite.Store) {
	src := enginetest.OpenSQLite(t)
	fill(t, src)
	dir, m := export(t, src)
	eng := open(t)
	load(t, eng, dir)
	dir2, m2 := export(t, eng)
	same(t, dir, dir2, m, m2)
	head, _ := src.HeadSeq(ctx)
	if h, _ := eng.HeadSeq(ctx); h != head {
		t.Errorf("%s HeadSeq %d after load, want %d", eng.Engine(), h, head)
	}
	// The engine keeps working after a load: identity columns continue past the loaded rows.
	must(t, eng.Tx(ctx, func(tx store.Tx) error { return tx.Emit(store.NewEvent(ctx, "instance", "x", "", nil)) }))
	back := enginetest.OpenSQLite(t)
	load(t, back, dir2)
	dir3, m3 := export(t, back)
	same(t, dir, dir3, m, m3)
}

func TestPostgresRoundTrip(t *testing.T) { crossEngine(t, enginetest.OpenPostgres) }
func TestMariaDBRoundTrip(t *testing.T)  { crossEngine(t, enginetest.OpenMariaDB) }
