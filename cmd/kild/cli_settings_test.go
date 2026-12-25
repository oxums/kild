package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

func TestSettingValueAndScope(t *testing.T) {
	for _, c := range []struct {
		kind, arg, want string
	}{
		{"string", "true", `"true"`}, // a string stays a string even when it looks like JSON
		{"enum", "nightly", `"nightly"`},
		{"duration", "5s", `"5s"`},
		{"duration", "1500", `1500`},
		{"bool", "false", `false`},
		{"int", "42", `42`},
		{"json", `["a"]`, `["a"]`},
		{"int", "lots", `"lots"`}, // the server explains why it doesn't fit
	} {
		if got := string(settingValue(apiSettingDef{Kind: c.kind}, c.arg)); got != c.want {
			t.Errorf("%s %q = %s, want %s", c.kind, c.arg, got, c.want)
		}
	}
	instanceOnly := apiSettingDef{Key: "update.channel"}
	perUser := apiSettingDef{Key: "ui.motion.speed", Scopes: []string{"user"}}
	if s, _ := settingScope(instanceOnly, ""); s != "instance" {
		t.Errorf("an instance-only setting must default to the instance, got %s", s)
	}
	if s, _ := settingScope(perUser, ""); s != "user" {
		t.Errorf("a per-user setting must default to you, got %s", s)
	}
	if _, err := settingScope(instanceOnly, "user"); err == nil {
		t.Error("--scope user on an instance-only setting must be refused")
	}
	if _, err := scopeQuery("project", ""); err == nil {
		t.Error("--scope project without --id must be refused")
	}
}

// TestFixesNameRealSettings: a fix that says "kild config set x.y" is no fix when there is no x.y.
func TestFixesNameRealSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("it opens 3,500 files, which a new program does slowly here; CI runs it")
	}
	named := regexp.MustCompile(`kild config (?:set|get|unset) ([a-z][\w-]*(?:\.[\w-]+)+)(\.[%<])?`) // x.y.%s gets its last word later
	for _, dir := range []string{"../../core", "../../cmd", "../../plugins", "../../web/src", "../../site/src/content"} {
		err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !slices.Contains([]string{".go", ".ts", ".tsx", ".md", ".mdx"}, filepath.Ext(path)) || strings.Contains(filepath.Base(path), "test.") {
				return err
			}
			b, err := os.ReadFile(path)
			for _, m := range named.FindAllSubmatch(b, -1) {
				if _, ok := config.Lookup(string(m[1])); !ok && len(m[2]) == 0 {
					t.Errorf("%s names the setting %s, which does not exist", path, m[1])
				}
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
	}
}
