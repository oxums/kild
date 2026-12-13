package dr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// fixture is a source instance: a database with a sealed secret, an
// instance.yaml with a secret setting and some component state.
type fixture struct {
	dir, archive string
	master       []byte
	instanceID   string
	sealed       string
}

const secretAD = "test.secret/v"

func newFixture(t *testing.T, pass []byte) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{dir: t.TempDir(), master: secrets.NewKey()}
	keys, _ := secrets.New(f.master)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(f.dir, "kild.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	in, _ := st.GetInstance(ctx)
	in.Name = "Acme Prod"
	if err := st.UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	f.instanceID = in.ID
	if f.sealed, err = keys.Seal(ctx, st, secrets.Project("prj_1"), secretAD, []byte("hunter2")); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"v": f.sealed})
	if err := st.PutRecord(ctx, &store.Record{Kind: "test.secret", ID: "s1", Data: raw}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRecord(ctx, &store.Record{Kind: RecordKind, ID: "iex_old", Data: []byte(`{"state":"succeeded"}`)}); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(f.dir, "instance.yaml"), []byte("# ops notes\nserver:\n  public_url: https://kild.example.com\nstore:\n  url: postgres://kild:pw@db/kild\nnotify:\n  smtp_password: x\n"), 0o600))
	must(t, writeFile(filepath.Join(f.dir, "components", "cmp_1", "caddy", "certs", "a.crt"), []byte("CERT")))
	must(t, writeFile(filepath.Join(f.dir, "components", "cmp_1", "cache", "big.bin"), []byte("CACHE")))

	f.archive = filepath.Join(t.TempDir(), "x"+Ext)
	out, err := os.Create(f.archive)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := Export(ctx, out, ExportOptions{Store: st, Keys: Keys{Master: f.master, Passphrase: pass}, DataDir: f.dir, KildVersion: "1.2.3", ScryptLogN: 10})
	must(t, out.Close())
	if err != nil {
		t.Fatal(err)
	}
	h := sum.Header
	if h.InstanceName != "Acme Prod" || h.SchemaVersion == 0 || h.Sizes.Rows == 0 || strings.Join(h.Includes, ",") != "db,config,components" ||
		strings.Join(h.Redacted, ",") != "store.url,notify.smtp_password" || sum.SHA256 == "" {
		t.Fatalf("header %+v", h)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.dir, "tmp")); len(entries) != 0 {
		t.Fatal("the plaintext staging copy was left behind")
	}
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) opts(dir string) ImportOptions {
	return ImportOptions{Archive: f.archive, DataDir: dir, Keys: Keys{Master: f.master}, KildVersion: "1.2.3",
		InUse: func(string) (string, bool) { return "", false }}
}

// verify checks a restored data directory.
func (f *fixture) verify(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	k, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil || secrets.MasterKeyID(k) != secrets.MasterKeyID(f.master) {
		t.Fatalf("master key: %v", err)
	}
	keys, _ := secrets.New(k)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "kild.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	must(t, keys.Verify(ctx, st))
	in, _ := st.GetInstance(ctx)
	if in.ID != f.instanceID || in.Name != "Acme Prod" {
		t.Fatalf("instance %+v", in)
	}
	r, err := st.GetRecord(ctx, "test.secret", "s1")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]string
	_ = json.Unmarshal(r.Data, &v)
	if pt, err := keys.Open(ctx, st, secretAD, v["v"]); err != nil || string(pt) != "hunter2" {
		t.Fatalf("secret: %q %v", pt, err)
	}
	if _, err := st.GetRecord(ctx, RecordKind, "iex_old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old host's export records must be dropped: %v", err)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, "instance.yaml"))
	if !strings.Contains(string(cfg), "public_url: https://kild.example.com") || strings.Contains(string(cfg), "pw@db") || strings.Contains(string(cfg), "smtp_password: x") {
		t.Fatalf("instance.yaml:\n%s", cfg)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "components", "cmp_1", "caddy", "certs", "a.crt")); string(b) != "CERT" {
		t.Fatal("router certificate not restored")
	}
	if _, err := os.Stat(filepath.Join(dir, "components", "cmp_1", "cache")); err == nil {
		t.Fatal("component cache must not be exported by default")
	}
	if _, err := os.Stat(filepath.Join(dir, stagingDir)); err == nil {
		t.Fatal("staging dir left behind")
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	f := newFixture(t, nil)
	dir := filepath.Join(t.TempDir(), "kild")
	res, err := Import(context.Background(), f.opts(dir))
	if err != nil {
		t.Fatal(err)
	}
	if res.Journal.FinishedAt == nil || len(res.Journal.Done) != len(steps) {
		t.Fatalf("journal %+v", res.Journal)
	}
	f.verify(t, dir)
	// A rerun after success is a no-op.
	res, err = Import(context.Background(), f.opts(dir))
	if err != nil || !res.AlreadyDone {
		t.Fatalf("rerun: %+v %v", res, err)
	}
	// --check verifies without writing.
	o := f.opts("")
	o.Check = true
	if res, err := Import(context.Background(), o); err != nil || !res.Checked || res.Files == 0 {
		t.Fatalf("check: %+v %v", res, err)
	}
}

func TestImportResumesAfterCrashAtEveryStep(t *testing.T) {
	f := newFixture(t, nil)
	crash := errors.New("simulated crash")
	for _, step := range steps[:len(steps)-1] {
		t.Run(step, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "kild")
			crashAfter = func(s string) error {
				if s == step {
					return crash
				}
				return nil
			}
			_, err := Import(context.Background(), f.opts(dir))
			crashAfter = nil
			if !errors.Is(err, crash) {
				t.Fatalf("want crash, got %v", err)
			}
			if _, err := Import(context.Background(), f.opts(dir)); code(err) != "import_incomplete" {
				t.Fatalf("rerun without --resume: %v", err)
			}
			o := f.opts(dir)
			o.Resume = true
			if _, err := Import(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			f.verify(t, dir)
		})
	}
}

func TestImportRollback(t *testing.T) {
	f := newFixture(t, nil)
	dir := filepath.Join(t.TempDir(), "kild")
	must(t, os.MkdirAll(dir, 0o750))
	must(t, os.WriteFile(filepath.Join(dir, "kild.db"), []byte("old instance"), 0o600))

	if _, err := Import(context.Background(), f.opts(dir)); code(err) != "target_not_empty" {
		t.Fatalf("non-empty target: %v", err)
	}
	o := f.opts(dir)
	o.InUse = func(string) (string, bool) { return "4242", true }
	o.Force = true
	if _, err := Import(context.Background(), o); code(err) != "server_running" {
		t.Fatalf("running server: %v", err)
	}
	crashAfter = func(s string) error {
		if s == StepDB {
			return errors.New("simulated crash")
		}
		return nil
	}
	o = f.opts(dir)
	o.Force = true
	res, err := Import(context.Background(), o)
	crashAfter = nil
	if err == nil || res.Journal == nil || res.Journal.MovedAside == "" {
		t.Fatalf("forced import: %+v %v", res, err)
	}
	o = f.opts(dir)
	o.Rollback = true
	if _, err := Import(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "kild.db")); string(b) != "old instance" {
		t.Fatal("rollback did not put the old directory back")
	}
	if _, err := os.Stat(res.Journal.MovedAside); err == nil {
		t.Fatal("moved-aside directory still there")
	}
}

func TestImportRefusals(t *testing.T) {
	pass := []byte("correct horse battery")
	f := newFixture(t, pass)
	ctx := context.Background()

	o := f.opts(t.TempDir())
	o.SchemaVersion = 1
	if _, err := Import(ctx, o); code(err) != "newer_schema" || !strings.Contains(err.Error(), "install.sh | sh -s -- --version 1.2.3") {
		t.Fatalf("newer schema: %v", err)
	}
	o = f.opts(t.TempDir())
	o.Keys = Keys{Master: secrets.NewKey()}
	if _, err := Import(ctx, o); code(err) != "wrong_key" {
		t.Fatalf("wrong key: %v", err)
	}
	o = f.opts(t.TempDir())
	o.Keys = Keys{Passphrase: pass}
	if _, err := Import(ctx, o); code(err) != "no_master_key" {
		t.Fatalf("passphrase only: %v", err)
	}
	o.Check = true
	if _, err := Import(ctx, o); err != nil {
		t.Fatalf("passphrase opens the archive for --check: %v", err)
	}
	o = f.opts(filepath.Join(t.TempDir(), "kild"))
	o.FreeSpace = func(string) (int64, error) { return 1024, nil }
	if _, err := Import(ctx, o); code(err) != "low_disk" {
		t.Fatalf("low disk: %v", err)
	}
	// An existing different master key is never overwritten.
	dir := filepath.Join(t.TempDir(), "kild")
	must(t, writeFile(filepath.Join(dir, "keys", "master.key"), []byte(base64.StdEncoding.EncodeToString(secrets.NewKey()))))
	o = f.opts(dir)
	if _, err := Import(ctx, o); code(err) != "target_not_empty" {
		t.Fatalf("existing key: %v", err)
	}
}

func TestRedactConfig(t *testing.T) {
	out, removed, err := redactConfig([]byte("store.url: mysql://a:b@h/k\napi:\n  token: t\n  base: https://user@h\nlisten: \":7680\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, ",") != "store.url,api.token" || strings.Contains(string(out), "a:b@") || !strings.Contains(string(out), "https://user@h") {
		t.Fatalf("%v\n%s", removed, out)
	}
}
