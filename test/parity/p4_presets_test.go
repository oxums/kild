package parity

import (
	"encoding/json"
	"strings"
	"testing"
)

// P4 function languages (D361) through the public API, with kild dev's fake
// builder and containers. What really builds and answers is proven for all
// nine in plugins/function/source (just test-presets).

func TestFunctionsLanguages(t *testing.T) {
	c := item(t, "functions.languages")
	p := newProject(t, c)
	id, _, _ := runnerOf(t, c, "f/source")
	if id == "" {
		var cv struct{ ID string }
		c.ok(t, "POST", "/v1/components", map[string]any{"component": "f/source", "name": "parity source"}, &cv)
		id = cv.ID
		t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+id, nil, nil) })
	}

	type spec struct {
		Preset, Entry string
		Files         []struct{ Path, Content string }
	}
	var last fnView
	for preset, entry := range map[string]string{"go": "function.go", "rust": "src/lib.rs", "php": "index.php", "ruby": "function.rb", "java": "Function.java", "dotnet": "Function.cs"} {
		var made fnSaved
		c.ok(t, "POST", p.envPath()+"/functions", map[string]any{"name": "in " + preset, "runner": id, "preset": preset}, &made)
		var sp spec
		if err := json.Unmarshal(made.Function.Spec, &sp); err != nil || sp.Preset != preset || sp.Entry != entry || len(sp.Files) < 2 {
			t.Fatalf("%s starts with %v %+v", preset, err, sp)
		}
		if preset == "go" {
			last = waitServing(t, c, made.Function.ID, "")
		}
	}

	// More files than a Dockerfile or a command line could hold.
	last = saveSpec(t, c, last, func(sp map[string]any) {
		sp["files"] = append(sp["files"].([]any), map[string]any{"path": "data/it's large.txt", "content": strings.Repeat("0123456789abcde\n", 25_000)})
	})

	// A handler with another name is refused at once, with what is there and what is expected.
	var sp map[string]any
	if err := json.Unmarshal(last.Spec, &sp); err != nil {
		t.Fatal(err)
	}
	sp["files"] = []any{map[string]any{"path": "function.go", "content": "package function\n\nfunc Serve() {}\n"}}
	err := c.call("PUT", "/v1/functions/"+last.ID, map[string]any{"spec": sp, "baseRevision": last.Revision}, nil)
	if err == nil || !strings.Contains(err.Error(), "Serve") || !strings.Contains(err.Error(), "func Handle(") {
		t.Errorf("a function without a handler: %v", err)
	}
}
