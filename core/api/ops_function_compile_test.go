package api_test

// Compiling functions through the API. What is pinned:
//
//   - a new function in a language starts with its source files and no component
//   - a compile answers with the compiler's messages, streamed or as one result, and changes nothing
//   - nothing to compile, too much code, a broken body, no sign-in, no right to deploy: refused with the fix
//   - everybody sees the toolchains, only admins stop or remove one
//   - the component endpoint reads what the function has now

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/functions"
)

func TestFunctionCompileAPI(t *testing.T) {
	h, runner := artifactHarness(t)
	owner := h.setupOwner()
	project := owner.project("shop")
	env := "/v1/environments/" + project.Environment.ID
	bob := h.user(owner, "bob@example.com", "user")

	var tools []functions.Toolchain
	bob.ok("GET", "/v1/function-toolchains", nil, &tools)
	if len(tools) != 4 || tools[0].Language != "rust" || tools[0].State != functions.ToolchainMissing || tools[0].SizeBytes == 0 || tools[0].Image == "" {
		t.Errorf("toolchains: %+v", tools)
	}
	var starter struct {
		Preset, Entry string
		Files         []functions.File
	}
	bob.ok("GET", "/v1/function-toolchains/python/starter?name=Mail", nil, &starter)
	if readme := starter.Files[len(starter.Files)-1]; starter.Preset != "python" || starter.Entry != "main.py" || !strings.Contains(readme.Content, "Mail") {
		t.Errorf("the starter: %+v", starter)
	}
	bob.fails(403, "", "DELETE", "/v1/function-toolchains/rust", nil)
	bob.fails(403, "", "POST", "/v1/function-toolchains/rust/cancel", nil)
	if p := owner.fails(422, "", "POST", "/v1/function-toolchains/cobol/get", nil); !strings.Contains(p.Detail, "rust") {
		t.Errorf("an unknown language: %+v", p)
	}

	var made struct {
		Function struct {
			ID   string
			Spec functions.Spec
		}
	}
	owner.ok("POST", env+"/functions", map[string]any{"name": "app", "runner": runner["f/parts"], "preset": "go"}, &made)
	sp, base := made.Function.Spec, "/v1/functions/"+made.Function.ID
	if sp.Preset != "go" || sp.Entry != "function.go" || len(sp.Files) < 3 || sp.Artifact != nil {
		t.Fatalf("a new function in Go: %+v", sp)
	}

	if p := owner.fails(422, "invalid", "POST", base+"/compile", map[string]any{"entry": "main.go", "files": []map[string]any{{"path": "other.go", "content": "package main\n"}}}); !strings.Contains(p.Detail, "main.go") {
		t.Errorf("an entry that is not there: %+v", p)
	}
	// The entry is no Go file: found without the toolchain.
	broken := map[string]any{"language": "go", "entry": "notes.txt", "files": []map[string]any{{"path": "notes.txt", "content": "package main\n"}}}
	var out functions.CompileResult
	owner.ok("POST", base+"/compile", broken, &out, "Accept: application/json")
	if out.Outcome != functions.CompileErrors || len(out.Diagnostics) == 0 || out.Artifact != nil {
		t.Errorf("the result: %+v", out)
	}
	res := owner.do("POST", base+"/compile", broken, nil)
	var last functions.CompileEvent
	for dec := json.NewDecoder(res.Body); dec.More(); {
		last = functions.CompileEvent{}
		if err := dec.Decode(&last); err != nil {
			t.Fatal(err)
		}
	}
	if res.Header.Get("Content-Type") != "application/x-ndjson" || last.Type != "result" || last.Result == nil || last.Result.Outcome != functions.CompileErrors {
		t.Errorf("the stream (%s) ended with %+v", res.Header.Get("Content-Type"), last)
	}
	var now struct{ Spec functions.Spec }
	if owner.ok("GET", base, nil, &now); len(now.Spec.Files) != len(sp.Files) || now.Spec.Entry != "function.go" {
		t.Errorf("a compile changed the function: %+v", now.Spec)
	}

	owner.fails(400, "invalid", "POST", base+"/compile", "not an object")
	owner.fails(413, "too_large", "POST", base+"/compile", map[string]any{"files": []map[string]any{{"path": "main.go", "content": strings.Repeat("x", 5<<20)}}})
	h.client().fails(401, "", "POST", base+"/compile", nil)
	if res := bob.do("POST", base+"/compile", nil, nil); res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusNotFound {
		t.Errorf("somebody who is not in the project: %d", res.StatusCode)
	}

	// One that is a component already.
	owner.ok("POST", env+"/functions", map[string]any{"name": "ready", "runner": runner["f/parts"]}, &made)
	base = "/v1/functions/" + made.Function.ID
	owner.fails(409, "no_source", "POST", base+"/compile", nil)
	var comp struct {
		Artifact  *functions.Artifact
		Component *functions.WitView
	}
	owner.ok("GET", base+"/component", nil, &comp)
	if comp.Artifact == nil || comp.Component == nil || len(comp.Component.Exports) == 0 {
		t.Errorf("the starter's component: %+v", comp)
	}
}
