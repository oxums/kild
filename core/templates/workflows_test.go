package templates_test

import (
	"os"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/templates"
)

// TestWorkflowsTemplate: the starter of workflows turns them on and mounts today's SDK. Its copy is
// written again with KILD_UPDATE_TEMPLATE=1.
func TestWorkflowsTemplate(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	const file = "../../templates/workflows.yaml"
	sdk := read("../../sdk/workflows/ts/src/index.ts")
	if os.Getenv("KILD_UPDATE_TEMPLATE") == "1" {
		begin, end := "-run TestWorkflowsTemplate\n", "    x-kild:\n"
		head, rest, _ := strings.Cut(read(file), begin)
		_, tail, ok := strings.Cut(rest, end)
		if !ok {
			t.Fatal("the place of the SDK in the template was not found")
		}
		var b strings.Builder
		for l := range strings.Lines(strings.ReplaceAll(sdk, "$", "$$")) {
			if l != "\n" {
				b.WriteString("          ")
			}
			b.WriteString(l)
		}
		if err := os.WriteFile(file, []byte(head+begin+b.String()+end+tail), 0o644); err != nil { //nolint:gosec // a source file
			t.Fatal(err)
		}
	}
	tp, err := templates.Load([]byte(read(file)), "workflows")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Resources) != 1 || p.Resources[0].Config["workflows"] != true || len(p.Resources[0].Files) != 2 {
		t.Fatalf("%+v", p.Resources)
	}
	for _, f := range p.Resources[0].Files {
		switch f.Path {
		case "/app/kild-workflows.ts":
			if f.Content != sdk {
				t.Error("the SDK in templates/workflows.yaml is an old one: KILD_UPDATE_TEMPLATE=1 go test ./core/templates -run TestWorkflowsTemplate")
			}
		case "/app/server.ts":
			if !strings.Contains(f.Content, "`Hello ${name}, ") {
				t.Errorf("the app is not as it was written:\n%s", f.Content)
			}
		default:
			t.Errorf("an unknown file %s", f.Path)
		}
	}
}
