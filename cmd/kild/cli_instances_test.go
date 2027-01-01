package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps every test away from the real CLI config (a load migrates
// and saves it) and this machine's install markers.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kild-cli-test")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	_ = os.Setenv("KILD_INSTANCE_MARKER_DIR", filepath.Join(dir, "markers"))
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// withInstances points the CLI at a temporary config holding these instances
// (and no local installs).
func withInstances(t *testing.T, def string, ids map[string]string) *cliConfig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	t.Setenv("KILD_INSTANCE_MARKER_DIR", filepath.Join(dir, "none"))
	t.Setenv("KILD_UNIT_DIR", filepath.Join(dir, "none"))
	t.Setenv("KILD_MODE", "user")
	cfg := &cliConfig{Version: 2, path: filepath.Join(dir, "cli.json"), Default: def, Instances: map[string]*instance{}}
	for id, u := range ids {
		cfg.Instances[id] = &instance{URL: u, Token: "kild_pat_x"}
	}
	loadedConfig = cfg
	t.Cleanup(func() { loadedConfig, flagInstance, pickedInstance = nil, "", "" })
	return cfg
}

func TestConfigMigration(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cli.json")
	v1 := `{"current":"work","profiles":{
		"default":{"server":"https://kild.example.com","token":"kild_pat_a","tokenId":"tok_a","user":{"id":"u1","email":"ada@example.com"}},
		"work":{"server":"https://kild.acme.io","token":"kild_pat_b","caFile":"ca.pem","insecure":true},
		"Bad Name":{"server":"http://127.0.0.1:7680"},
		"status":{"server":"https://s.example.com"}
	},"settings":{"timeout":"1m"},"mode":"user"}`
	if err := os.WriteFile(p, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := parseConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Version != 2 || c.Profiles != nil || c.Current != "" || !c.dirty {
		t.Fatalf("not migrated: %+v", c)
	}
	want := map[string]string{"example": "https://kild.example.com", "work": "https://kild.acme.io", "local": "http://127.0.0.1:7680", "s": "https://s.example.com"}
	if len(c.Instances) != len(want) {
		t.Fatalf("instances: %v", c.ids())
	}
	for id, u := range want {
		if c.Instances[id] == nil || c.Instances[id].URL != u {
			t.Errorf("%s: %+v", id, c.Instances[id])
		}
	}
	if c.Default != "work" || c.Instances["work"].CAFile != "ca.pem" || !c.Instances["work"].Insecure || c.Instances["example"].TokenID != "tok_a" {
		t.Errorf("fields lost: default %q %+v", c.Default, c.Instances["work"])
	}
	if c.Settings["timeout"] != "1m" || c.Mode != "user" {
		t.Errorf("settings lost: %+v", c)
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), "profiles") || !strings.Contains(string(raw), `"version": 2`) {
		t.Errorf("saved: %s", raw)
	}
	again, err := parseConfig(p)
	if err != nil || again.dirty || again.Instances["example"].Token != "kild_pat_a" {
		t.Fatalf("reload: %v %+v", err, again)
	}
}

func TestPinVerifier(t *testing.T) {
	cert := []byte("not really DER, only hashed")
	v := pinVerifier("sha256:" + strings.Repeat("0", 64))
	if v([][]byte{cert}, nil) == nil {
		t.Fatal("a different certificate passed")
	}
	if err := pinVerifier(certPinRaw(cert))([][]byte{cert}, nil); err != nil {
		t.Fatal(err)
	}
}
