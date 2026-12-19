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

func TestInstanceArgs(t *testing.T) {
	withInstances(t, "", map[string]string{"prod": "https://kild.example.com", "status": "https://s.example.com", "lab": "https://lab.acme.io"})
	for _, tc := range []struct{ in, want string }{
		{"prod list", "--instance=prod list"},
		{"@prod list", "--instance=prod list"},
		{"@nope list", "--instance=nope list"}, // @ always means an instance: the lookup explains
		{"prod service web logs -f", "--instance=prod service web logs -f"},
		{"--json prod list", "--json --instance=prod list"},
		{"--mode user prod list", "--mode user --instance=prod list"},
		{"-i prod list", "-i prod list"},
		{"list", "list"},
		{"status", "status"}, // a command wins over an instance of the same name
		{"@status list", "--instance=status list"},
		{"example list", "--instance=prod list"}, // a teammate's name: the ID the address suggests
		{"https://kild.example.com shell res_1", "--instance=https://kild.example.com shell res_1"},
		{"nosuch list", "nosuch list"}, // cobra's unknown command, with suggestions
		{"__complete prod ", "__complete --instance=prod "},
		{"__complete pr", "__complete pr"},
		{"-- prod", "-- prod"},
	} {
		got := strings.Join(instanceArgs(strings.Split(tc.in, " ")), " ")
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUnknownCommandSuggestsInstances(t *testing.T) {
	withInstances(t, "", map[string]string{"prod": "https://kild.example.com"})
	e := unknownCommand(root, "prd")
	if !strings.Contains(e.Cmd+e.Fix, "prod <command>") {
		t.Fatalf("%+v", e)
	}
}

func TestValidInstanceID(t *testing.T) {
	for id, ok := range map[string]bool{"prod": true, "local_2": true, "a": true, strings.Repeat("a", 32): true,
		"": false, "Prod": false, "pro-d": false, "pro.d": false, strings.Repeat("a", 33): false, "é": false} {
		if got := validInstanceID(id) == nil; got != ok {
			t.Errorf("%q: valid %v, want %v", id, got, ok)
		}
	}
	for _, w := range []string{"list", "ls", "link", "status", "help", "completion", "attach"} {
		if !reservedWord(w) {
			t.Errorf("%q should be reserved", w)
		}
	}
	if reservedWord("prod") {
		t.Error("prod is no command")
	}
}

func TestHostID(t *testing.T) {
	for in, want := range map[string]string{
		"https://kild.example.com":                    "example",
		"kild.example.com":                            "example",
		"https://prod.acme.io":                        "prod",
		"https://www.app.my-co.dev":                   "my_co",
		"https://example.com":                         "example",
		"localhost:7680":                              "local",
		"http://127.0.0.1:7680":                       "local",
		"http://10.0.0.5:7680":                        "10_0_0_5",
		"https://Kild.EXAMPLE.com/x/":                 "example",
		"https://" + strings.Repeat("a", 40) + ".com": strings.Repeat("a", 32),
	} {
		if got := hostID(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	cfg := withInstances(t, "", map[string]string{"example": "https://x"})
	if got := cfg.freeID("example"); got != "example_2" {
		t.Errorf("freeID: %q", got)
	}
	if got := cfg.freeID("status"); got != "status_2" {
		t.Errorf("freeID of a command word: %q", got)
	}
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

func TestPlanLink(t *testing.T) {
	none := &cliConfig{Instances: map[string]*instance{}}
	some := &cliConfig{Instances: map[string]*instance{"prod": {URL: "https://kild.example.com"}}}
	for _, tc := range []struct {
		name     string
		args     []string
		o        linkOpts
		cfg      *cliConfig
		instMode bool
		want     linkPlan
	}{
		{"bare", nil, linkOpts{}, none, false, linkPlan{}},
		{"url", []string{"https://kild.example.com"}, linkOpts{}, none, false, linkPlan{url: "https://kild.example.com"}},
		{"host", []string{"kild.example.com"}, linkOpts{}, some, false, linkPlan{url: "kild.example.com"}},
		{"id url", []string{"prod", "https://kild.example.com"}, linkOpts{}, none, false, linkPlan{id: "prod", url: "https://kild.example.com"}},
		{"new id", []string{"lab"}, linkOpts{}, none, false, linkPlan{id: "lab"}},
		{"relink", []string{"prod"}, linkOpts{}, some, false, linkPlan{id: "prod"}},
		{"old service", []string{"web"}, linkOpts{}, some, false, linkPlan{attach: true, service: "web"}},
		{"old flags", nil, linkOpts{attachProject: "shop"}, none, false, linkPlan{attach: true}},
		{"instance mode", []string{"https://kild.example.com"}, linkOpts{}, none, true, linkPlan{url: "https://kild.example.com", refuse: true}},
		{"instance mode service", []string{"web"}, linkOpts{}, none, true, linkPlan{attach: true, service: "web"}},
		{"instance mode login", nil, linkOpts{login: true}, none, true, linkPlan{}},
		{"login id", []string{"web"}, linkOpts{login: true}, some, false, linkPlan{id: "web"}},
	} {
		if got := planLink(tc.args, "", tc.o, tc.cfg, tc.instMode); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if got := planLink(nil, "https://x.example.com", linkOpts{}, none, false); got.url != "https://x.example.com" {
		t.Errorf("--server: %+v", got)
	}
}

func TestPickInstance(t *testing.T) {
	cfg := withInstances(t, "", map[string]string{"prod": "https://kild.example.com", "lab": "https://lab.acme.io"})
	flagJSON = true // no picker
	defer func() { flagJSON = false }()
	if _, _, err := pickInstance(root, cfg); err == nil || !strings.Contains(err.Error(), "Which instance") {
		t.Fatalf("two linked, no default: %v", err)
	}
	cfg.Default = "lab"
	if id, _, err := pickInstance(root, cfg); err != nil || id != "lab" {
		t.Fatalf("default: %q %v", id, err)
	}
	flagInstance = "prod"
	if id, _, err := pickInstance(root, cfg); err != nil || id != "prod" {
		t.Fatalf("--instance: %q %v", id, err)
	}
	flagInstance = "prd"
	if _, _, err := pickInstance(root, cfg); err == nil || !strings.Contains(err.(*cliError).Cmd, "kild prod") {
		t.Fatalf("typo: %v", err)
	}
	flagInstance = "https://lab.acme.io/"
	if id, _, err := pickInstance(root, cfg); err != nil || id != "lab" {
		t.Fatalf("by URL: %q %v", id, err)
	}
	flagInstance = "https://new.example.org"
	if _, _, err := pickInstance(root, cfg); err == nil || err.(*cliError).Cmd != "kild link https://new.example.org" {
		t.Fatalf("unlinked URL: %v", err)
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
