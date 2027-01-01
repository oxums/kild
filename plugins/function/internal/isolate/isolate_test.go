package isolate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

func files(kv ...string) []*functionv1.File {
	var out []*functionv1.File
	for i := 0; i < len(kv); i += 2 {
		out = append(out, &functionv1.File{Path: kv[i], Content: []byte(kv[i+1])})
	}
	return out
}

func TestBuildBundlesBootstrapAndFiles(t *testing.T) {
	b, err := Build(files(
		"index.ts", `import { greet } from "./lib/greet"; import data from "./data.json"; import { z } from "npm:zod@3.23.8";
export default { fetch(req: Request): Response { return new Response(greet(data.name) + String(z)) } };`,
		"lib/greet.ts", `export const greet = (n: string): string => "hi " + n;`,
		"data.json", `{"name":"kild"}`,
	), "index.ts", []string{"API_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	code := string(b.Code)
	for _, want := range []string{`"hi "`, "kild", "x-kild-trigger", `"API_KEY"`, `"KILD_TRIGGER_TOKEN"`} {
		if !strings.Contains(code, want) {
			t.Errorf("bundle lacks %s", want)
		}
	}
	if strings.Contains(code, ": string") {
		t.Error("TypeScript types were not stripped")
	}
	if !slices.Contains(b.External, "npm:zod@3.23.8") {
		t.Errorf("externals %v: want npm:zod@3.23.8 left to the runtime", b.External)
	}
}

func TestNetFlags(t *testing.T) {
	cfg := &Config{EgressDefault: []string{"*"}}
	m := func(perm, ceiling []string) *functionv1.Manifest {
		return &functionv1.Manifest{Permissions: &functionv1.Permissions{Net: perm}, EgressAllow: ceiling}
	}
	cases := []struct {
		name  string
		m     *functionv1.Manifest
		cfg   *Config
		all   bool
		hosts []string
	}{
		{"runner default", m(nil, nil), cfg, true, nil},
		{"own list", m([]string{"api.example.com"}, nil), cfg, false, []string{"api.example.com"}},
		{"project ceiling", m(nil, []string{"api.stripe.com"}), cfg, false, []string{"api.stripe.com"}},
		{"own list narrowed to the ceiling", m([]string{"api.stripe.com:443", "evil.example"}, []string{"api.stripe.com"}), cfg, false, []string{"api.stripe.com:443"}},
		{"own * stays within the ceiling", m([]string{"*"}, []string{"a.example"}), cfg, false, []string{"a.example"}},
		{"ceiling that allows nothing", m([]string{"*"}, []string{NoEgress}), cfg, false, nil},
		{"closed default", m(nil, nil), &Config{}, false, nil},
	}
	for _, c := range cases {
		all, hosts := NetFlags(c.m, c.cfg)
		if all != c.all || !slices.Equal(hosts, c.hosts) {
			t.Errorf("%s: got all=%v hosts=%v, want all=%v hosts=%v", c.name, all, hosts, c.all, c.hosts)
		}
	}
}

func TestBaseEnvKeepsNoServerSecrets(t *testing.T) {
	t.Setenv("KILD_SECRET_THING", "x")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "y")
	for k := range BaseEnv() {
		if strings.HasPrefix(k, "KILD_") || strings.HasPrefix(k, "AWS_") {
			t.Errorf("BaseEnv passes the server's %s to functions", k)
		}
	}
}

func TestBuildAssets(t *testing.T) {
	fs := []*functionv1.File{
		{Path: "index.ts", Content: []byte(`import mod from "./pkg/add.wasm"; import raw from "./data.bin";
export default { fetch() { return new Response(String(mod) + String(raw)) } };`)},
		{Path: "pkg/add.wasm", Content: []byte{0, 'a', 's', 'm', 0xff}},
		{Path: "data.bin", Content: []byte{0xfe, 0xff}},
	}
	b, err := BuildWith(fs, "index.ts", nil, AssetsModules)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"./pkg/add.wasm"`, `"./data.bin"`} {
		if !strings.Contains(string(b.Code), want) {
			t.Errorf("workerd bundle lacks the module import %s", want)
		}
	}
	if len(b.External) != 0 {
		t.Errorf("externals %v: assets are the function's own modules, not imports to check", b.External)
	}
	b, err = BuildWith(fs, "index.ts", nil, AssetsFiles)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"WebAssembly.compile", "Deno.readFile", `"./pkg/add.wasm"`, `"./data.bin"`} {
		if !strings.Contains(string(b.Code), want) {
			t.Errorf("deno bundle lacks %s", want)
		}
	}
	dir := t.TempDir()
	if err := WriteAssets(dir, fs); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "pkg", "add.wasm")); err != nil || string(got) != string(fs[1].Content) {
		t.Errorf("pkg/add.wasm written as %q (%v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.ts")); err == nil {
		t.Error("code files are bundled, not written")
	}
	if _, err := BuildWith(fs, "pkg/add.wasm", nil, AssetsFiles); err == nil {
		t.Error("a binary entry was accepted")
	}
	if _, err := BuildWith(append(fs, &functionv1.File{Path: "config.capnp"}), "index.ts", nil, AssetsModules); err == nil {
		t.Error("a file named like the runner's own config was accepted")
	}
}
