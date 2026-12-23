package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComponentsNew(t *testing.T) {
	for lang, want := range map[string]map[string]string{ // file → what it must contain
		"rust": {"Cargo.toml": `kild-component = { git = "https://github.com/lu2000luk/kild", tag = "v1.2.3", features = ["egress"] }`,
			"src/main.rs": `"e/my-proxy"`, "manifest.yaml": "bin/my-proxy-linux-arm64", "pack.sh": "Cargo.toml", ".gitattributes": "eol=lf", ".gitignore": "target"},
		"python": {"pyproject.toml": `"kild-component @ git+https://github.com/lu2000luk/kild@v1.2.3#subdirectory=sdk/python"`,
			"main.py": `"e/my-proxy"`, "manifest.yaml": "id: e/my-proxy", "pack.sh": "my-proxy", ".gitattributes": "eol=lf", ".gitignore": "dist"},
	} {
		t.Run(lang, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "my-proxy")
			if err := newComponent(dir, lang, "v1.2.3"); err != nil {
				t.Fatal(err)
			}
			for f, text := range want {
				b, err := os.ReadFile(filepath.Join(dir, f))
				if err != nil || !strings.Contains(string(b), text) {
					t.Errorf("%s does not contain %s (%v)", f, text, err)
				}
			}
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				b, _ := os.ReadFile(p)
				for _, left := range []string{"hello-egress", "Hello egress", `path = ".."`, "\r"} {
					if strings.Contains(p+string(b), left) {
						t.Errorf("%s still has %q", p, left)
					}
				}
				return nil
			})
			var ce *cliError
			if err := newComponent(dir, lang, ""); !errors.As(err, &ce) || ce.Code != "exists" {
				t.Errorf("a second time: %v", err)
			}
		})
	}
	for args, code := range map[[2]string]string{{"my-proxy", "cobol"}: "unknown_language", {"my-proxy", ""}: "unknown_language",
		{"My_Proxy", "rust"}: "bad_name", {"-x", "rust"}: "bad_name", {"deps", "rust"}: "bad_name", {"a--b", "rust"}: "bad_name", {strings.Repeat("a", 41), "rust"}: "bad_name"} {
		var ce *cliError
		if err := newComponent(filepath.Join(t.TempDir(), args[0]), args[1], ""); !errors.As(err, &ce) || ce.Code != code {
			t.Errorf("%v: %v, want %s", args, err, code)
		}
	}
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var ce *cliError
	if err := newComponent(filepath.Join(file, "my-proxy"), "rust", ""); !errors.As(err, &ce) || ce.Code != "not_writable" || ce.Fix == "" {
		t.Errorf("a folder that cannot be made: %v", err)
	}
}
