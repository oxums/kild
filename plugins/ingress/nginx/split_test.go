package nginx

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
)

// TestRenderSplit (D196): a route with a release split renders one upstream
// per live group, and files that still parse.
func TestRenderSplit(t *testing.T) {
	r, err := tmpl.NewForTest(Flavor, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := r.Render(tmpl.SplitTable(250), "/conf")
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for name, data := range files {
		all.Write(data)
		if strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml") {
			var v any
			if err := yaml.Unmarshal(data, &v); err != nil {
				t.Errorf("%s is not valid YAML: %v\n%s", name, err, data)
			}
		}
	}
	for _, want := range []string{"_g1 {", "Release split (D196)", "server 10.0.3.9:8080", "auth_request"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("rendered files lack %q", want)
		}
	}
	if t.Failed() {
		for name, data := range files {
			t.Logf("--- %s\n%s", name, data)
		}
	}
}
