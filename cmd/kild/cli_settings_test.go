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
