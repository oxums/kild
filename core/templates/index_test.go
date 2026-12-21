package templates

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// TestTemplateIndexCurrent: templates/index.json is what the templates say
// (edge case 11: a stale index fails the build). Rebuild it with `just gen`,
// or KILD_UPDATE_TEMPLATES_INDEX=1 go test ./core/templates -run TestTemplateIndexCurrent.
func TestTemplateIndexCurrent(t *testing.T) {
	want, err := BuildIndex(os.DirFS("../../templates"))
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("KILD_UPDATE_TEMPLATES_INDEX") == "1" {
		if err := os.WriteFile("../../templates/index.json", want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile("../../templates/index.json")
	if err != nil {
		t.Fatalf("templates/index.json: %v (run `just gen`)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
		t.Fatal("templates/index.json is stale: run `just gen` (or kild gen-templates-index) and commit it")
	}
	idx, err := ReadIndex(got)
	if err != nil || len(idx) < 80 {
		t.Fatalf("index: %d entries, %v", len(idx), err)
	}
	if idx[0].ID != "postgres" || idx[0].Category != "database" || len(idx[0].Services) != 1 || idx[0].Volumes != 1 {
		t.Errorf("first entry: %+v", idx[0])
	}

	// A template without a title or a category fails the index, naming the file and the fix.
	for name, src := range map[string]string{
		"untitled.yaml":   "services:\n  web:\n    image: nginx\nx-kild:\n  version: 1\n  category: tool\n",
		"uncategory.yaml": "services:\n  web:\n    image: nginx\nx-kild:\n  version: 1\n  title: Web\n",
	} {
		_, err := BuildIndex(fstest.MapFS{name: {Data: []byte(src)}})
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "x-kild.") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
