package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// memKeys is an in-memory KeyStore.
type memKeys struct {
	mu   sync.Mutex
	rows map[string]*DataKey
}

func newMemKeys() *memKeys { return &memKeys{rows: map[string]*DataKey{}} }

func (m *memKeys) GetDataKey(_ context.Context, id string) (*DataKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k, ok := m.rows[id]; ok {
		c := *k
		return &c, nil
	}
	return nil, nil
}
func (m *memKeys) ScopeDataKey(_ context.Context, scope, scopeID string) (*DataKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.rows {
		if k.Scope == scope && k.ScopeID == scopeID {
			c := *k
			return &c, nil
		}
	}
	return nil, nil
}
func (m *memKeys) InsertDataKey(ctx context.Context, k *DataKey) (*DataKey, error) {
	if old, _ := m.ScopeDataKey(ctx, k.Scope, k.ScopeID); old != nil {
		return old, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := *k
	m.rows[k.ID] = &c
	return k, nil
}
func (m *memKeys) ListDataKeys(context.Context) ([]*DataKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*DataKey
	for _, k := range m.rows {
		c := *k
		out = append(out, &c)
	}
	return out, nil
}
func (m *memKeys) UpdateDataKeyWrap(_ context.Context, id, master string, wrapped []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[id].MasterKeyID, m.rows[id].Wrapped = master, wrapped
	return nil
}

func TestRoundTripAndBinding(t *testing.T) {
	ctx := context.Background()
	ks := newMemKeys()
	kr := NewEphemeral()
	sealed, err := kr.Seal(ctx, ks, Project("p1"), "config:project:p1:token", []byte(`"hunter2"`))
	if err != nil {
		t.Fatal(err)
	}
	if !IsSealed(sealed) || strings.Contains(sealed, "hunter2") {
		t.Fatalf("not sealed: %s", sealed)
	}
	pt, err := kr.Open(ctx, ks, "config:project:p1:token", sealed)
	if err != nil || string(pt) != `"hunter2"` {
		t.Fatalf("open: %q %v", pt, err)
	}
	// Bound to its owner and field: another key name cannot open it.
	if _, err := kr.Open(ctx, ks, "config:project:p1:other", sealed); !errors.Is(err, ErrOpen) {
		t.Fatalf("wrong AD opened: %v", err)
	}
	// Tampering with one byte of the ciphertext fails.
	i := len(sealed) - 5
	c := byte('A')
	if sealed[i] == 'A' {
		c = 'B'
	}
	if _, err := kr.Open(ctx, ks, "config:project:p1:token", sealed[:i]+string(c)+sealed[i+1:]); !errors.Is(err, ErrOpen) {
		t.Fatalf("tampered value opened: %v", err)
	}
	// One data key per scope, reused.
	if _, err := kr.Seal(ctx, ks, Project("p1"), "x", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Seal(ctx, ks, Instance, "x", nil); err != nil {
		t.Fatal(err)
	}
	if len(ks.rows) != 2 {
		t.Fatalf("want 2 data keys, got %d", len(ks.rows))
	}
}

func TestRewrapAndVerify(t *testing.T) {
	ctx := context.Background()
	ks := newMemKeys()
	oldKey, newKey := NewKey(), NewKey()
	old, _ := New(oldKey)
	sealed, err := old.Seal(ctx, ks, Instance, "ad", []byte("v"))
	if err != nil {
		t.Fatal(err)
	}
	fresh, _ := New(newKey)
	if err := fresh.Verify(ctx, ks); err == nil {
		t.Fatal("verify passed with the wrong master key")
	}
	rot, _ := New(newKey, oldKey)
	if n, err := rot.Rewrap(ctx, ks); err != nil || n != 1 {
		t.Fatalf("rewrap: %d %v", n, err)
	}
	after, _ := New(newKey) // old key gone
	if err := after.Verify(ctx, ks); err != nil {
		t.Fatal(err)
	}
	if pt, err := after.Open(ctx, ks, "ad", sealed); err != nil || string(pt) != "v" {
		t.Fatalf("open after rewrap: %q %v", pt, err)
	}
}

func TestSealJSON(t *testing.T) {
	ctx := context.Background()
	ks := newMemKeys()
	kr := NewEphemeral()
	doc := []byte(`{"host":"db","auth":{"password":"pw","n":12345678901234567890},"token":null}`)
	out, n, err := SealJSON(ctx, kr, ks, Instance, "component:ci_1:", doc, []string{"/auth/password", "/auth/n", "/token", "/missing"})
	if err != nil || n != 2 {
		t.Fatalf("seal: %d %v", n, err)
	}
	if strings.Contains(string(out), `"pw"`) || !strings.Contains(string(out), `"host":"db"`) {
		t.Fatalf("sealed doc: %s", out)
	}
	if got := SealedPointers(out); len(got) != 2 {
		t.Fatalf("sealed pointers: %v", got)
	}
	again, n, _ := SealJSON(ctx, kr, ks, Instance, "component:ci_1:", out, []string{"/auth/password"})
	if n != 0 || string(again) != string(out) {
		t.Fatal("sealing twice changed the doc")
	}
	plain, err := OpenJSON(ctx, kr, ks, "component:ci_1:", out)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"auth":{"n":12345678901234567890,"password":"pw"},"host":"db","token":null}`
	if string(plain) != want {
		t.Fatalf("got %s\nwant %s", plain, want)
	}
	// Bound to the instance: another instance's prefix cannot open it.
	if _, err := OpenJSON(ctx, kr, ks, "component:ci_2:", out); !errors.Is(err, ErrOpen) {
		t.Fatalf("swapped row opened: %v", err)
	}
}

func TestLoadMasterKey(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }

	key, src, gen, err := LoadMasterKey(dir, getenv)
	if err != nil || !gen || len(key) != KeySize || !strings.Contains(src, "generated") {
		t.Fatalf("generate: %v %v %q", err, gen, src)
	}
	p := filepath.Join(dir, "keys", "master.key")
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("key file mode %v", st.Mode().Perm())
		}
		if d, _ := os.Stat(filepath.Dir(p)); d.Mode().Perm() != 0o700 {
			t.Fatalf("key dir mode %v", d.Mode().Perm())
		}
	}
	again, src, gen, err := LoadMasterKey(dir, getenv)
	if err != nil || gen || string(again) != string(key) || !strings.HasPrefix(src, "file ") {
		t.Fatalf("reload: %v %v %q", err, gen, src)
	}

	// The systemd credential beats the file.
	cred := t.TempDir()
	credKey := NewKey()
	if err := os.WriteFile(filepath.Join(cred, CredentialName), credKey, 0o600); err != nil { // raw bytes
		t.Fatal(err)
	}
	env["CREDENTIALS_DIRECTORY"] = cred
	got, src, _, err := LoadMasterKey(dir, getenv)
	if err != nil || string(got) != string(credKey) || !strings.HasPrefix(src, "systemd credential") {
		t.Fatalf("credential: %v %q", err, src)
	}

	// The environment beats both.
	envKey := NewKey()
	env[EnvMasterKey] = base64.StdEncoding.EncodeToString(envKey)
	got, src, _, err = LoadMasterKey(dir, getenv)
	if err != nil || string(got) != string(envKey) || src != "env "+EnvMasterKey {
		t.Fatalf("env: %v %q", err, src)
	}
	env[EnvMasterKey] = "too short"
	if _, _, _, err := LoadMasterKey(dir, getenv); err == nil {
		t.Fatal("bad env key accepted")
	}
}
