package parity

import (
	"encoding/json"
	"testing"
)

// P4 WASM functions, phase W4 (D363), through the public API with kild dev's
// fake builder. What really compiles and answers is proven for every language
// in the job languages of f-wasm.yml (just test-wasm-presets).

func TestFunctionsWasmLanguages(t *testing.T) {
	c := item(t, "functions.wasm_languages")
	p := newProject(t, c)
	id := wasmRunner(t, c)

	var tools []struct {
		Language, State, Image string
		SizeBytes              int64
	}
	c.ok(t, "GET", "/v1/function-toolchains", nil, &tools)
	if len(tools) != 4 {
		t.Fatalf("toolchains: %+v", tools)
	}
	type result struct {
		Outcome     string
		Diagnostics []struct{ File, Severity, Message, Hint string }
	}
	for _, tool := range tools {
		if tool.SizeBytes == 0 || tool.Image == "" {
			t.Errorf("%s says neither its size nor its image: %+v", tool.Language, tool)
		}
		var made fnSaved
		c.ok(t, "POST", p.envPath()+"/functions", map[string]any{"name": "wasm in " + tool.Language, "runner": id, "preset": tool.Language}, &made)
		var sp struct {
			Preset, Entry string
			Files         []struct{ Path string }
			Artifact      *struct{}
		}
		if err := json.Unmarshal(made.Function.Spec, &sp); err != nil || sp.Preset != tool.Language || sp.Entry == "" || len(sp.Files) < 2 || sp.Artifact != nil {
			t.Fatalf("%s starts with %v %+v", tool.Language, err, sp)
		}
		// Found before anything is built: the entry is no file of the language.
		var res result
		c.ok(t, "POST", "/v1/functions/"+made.Function.ID+"/compile", map[string]any{"entry": "notes.txt", "files": []map[string]any{{"path": "notes.txt", "content": "hello\n"}}}, &res)
		if res.Outcome != "errors" || len(res.Diagnostics) == 0 || res.Diagnostics[0].Message == "" {
			t.Errorf("%s with a text file as its entry: %+v", tool.Language, res)
		}
	}

	// What the ready made component asks for, compared with what the runner has.
	v := newFunction(t, p, "ready", id, false)
	var comp struct {
		Component struct {
			Imports []struct{ State string }
			Exports []struct{ Name string }
		}
	}
	c.ok(t, "GET", "/v1/functions/"+v.ID+"/component", nil, &comp)
	if len(comp.Component.Imports) == 0 || len(comp.Component.Exports) == 0 {
		t.Errorf("the starter's component: %+v", comp)
	}
	for _, i := range comp.Component.Imports {
		if i.State == "missing" {
			t.Errorf("the runner lacks what its own starter imports: %+v", comp.Component.Imports)
		}
	}
}
