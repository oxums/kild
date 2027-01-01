package envoy

import (
	"context"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "ingress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: tmpl.TestConfig})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// The built-in templates render the sample table (every branch) into
// files that parse, with the directives each feature needs.
func TestRender(t *testing.T) {
	r, err := tmpl.NewForTest(Flavor, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := r.Render(tmpl.SampleTable(), "/conf")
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
	for _, want := range []string{"cluster_header: x-kild-upstream", "ext_authz", "priority: 1", "https_redirect: true", "100%%"} {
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
