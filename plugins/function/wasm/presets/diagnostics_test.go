package presets

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// rustLine is a message of cargo's in the crate whose Cargo.toml is manifest.
func rustLine(manifest, level, code, message string, spans ...any) string {
	b, err := json.Marshal(map[string]any{"reason": "compiler-message", "manifest_path": manifest, "message": map[string]any{
		"message": message, "level": level, "code": map[string]any{"code": code}, "spans": spans, "children": []any{}}})
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

func span(file string, line, column, end int, more ...any) map[string]any {
	s := map[string]any{"file_name": file, "line_start": line, "line_end": line, "column_start": column, "column_end": end, "is_primary": true}
	for i := 0; i < len(more); i += 2 {
		s[more[i].(string)] = more[i+1]
	}
	return s
}

func kildLine(json string) string { return ours + json + "\n" }

// place is where a diagnostic is, for the tables.
func where(d Diagnostic) string {
	if d.EndLine > 0 {
		return fmt.Sprintf("%s:%d:%d-%d:%d", d.File, d.Line, d.Column, d.EndLine, d.EndColumn)
	}
	return fmt.Sprintf("%s:%d:%d", d.File, d.Line, d.Column)
}

// TestCompileErrorMapping: what each compiler prints becomes a place in the user's file, or says that it is in none (edge case 3).
func TestCompileErrorMapping(t *testing.T) {
	const (
		app   = "/app/Cargo.toml"
		dep   = "/kild/cache/cargo/registry/src/index/serde-1.0.1/Cargo.toml"
		emoji = "\tlet s = \"🎉é\"; let n: u32 = s;\r\n" // 🎉 is 4 bytes, one character and two UTF-16 units
	)
	type want struct{ at, message, hint, code string }
	generated := func(message string) want { return want{at: "generated", message: message} }
	for name, c := range map[string]struct {
		id    string
		files []File
		out   string
		want  []want
	}{
		"rust, a tab, an emoji and CRLF": {"rust", texts("src/main.rs", "fn main() {\r\n"+emoji+"}\r\n"),
			rustLine(app, "error", "E0308", "mismatched types", span("src/main.rs", 2, 30, 31, "label", "expected `u32`, found `&str`")),
			[]want{{"src/main.rs:2:31-2:32", "mismatched types\nexpected `u32`, found `&str`", "", "E0308"}}},
		"rust, over two lines": {"rust", texts("src/main.rs", "a(\n  b\n)\n"),
			rustLine(app, "error", "E0061", "wrong", span("src/main.rs", 1, 1, 2, "line_end", 3)), []want{{"src/main.rs:1:1-3:2", "wrong", "", "E0061"}}},
		"rust, a macro of a package": {"rust", texts("src/main.rs", "\n    json!({ a });\n"),
			rustLine(app, "error", "E0425", "cannot find value `a`", span("/kild/cache/cargo/registry/src/index/serde_json-1.0.1/src/macros.rs", 54, 9, 20,
				"expansion", map[string]any{"span": span("src/main.rs", 2, 5, 17)})), []want{{"src/main.rs:2:5-2:17", "cannot find value `a`", "", "E0425"}}},
		"rust, a crate's own code": {"rust", texts("src/lib.rs", "x"),
			rustLine(dep, "error", "", "asm is not supported", span("src/lib.rs", 1, 1, 2)), []want{generated("in the crate serde-1.0.1: asm is not supported")}},
		"rust, a warning in a crate": {"rust", texts("src/lib.rs", "x"),
			rustLine(dep, "warning", "", "unused", span("src/lib.rs", 1, 1, 2)) + rustLine(app, "error", "", "`main` function not found"), []want{{":0:0", "`main` function not found", "", ""}}},
		"rust, a member of a workspace": {"rust", texts("a/src/main.rs", "x", "b/src/lib.rs", "yy", "src/lib.rs", ""),
			rustLine("/app/a/Cargo.toml", "error", "", "one", span("a/src/main.rs", 1, 1, 2)) + rustLine("/app/b/Cargo.toml", "error", "", "two", span("src/lib.rs", 1, 2, 3)),
			[]want{{"a/src/main.rs:1:1-1:2", "one", "", ""}, {"b/src/lib.rs:1:2-1:3", "two", "", ""}}},
		"rust, a crate that is not in Cargo.toml": {"rust", texts("src/main.rs", "use serde::A;\n"),
			rustLine(app, "error", "E0432", "unresolved import `serde`", span("src/main.rs", 1, 5, 10)), []want{{"src/main.rs:1:5-1:10", "unresolved import", "cargo add serde", "E0432"}}},
		"rust, the summary is no error": {"rust", texts("src/main.rs", "x"),
			rustLine(app, "error", "", "one", span("src/main.rs", 1, 1, 2)) + rustLine(app, "error", "", "aborting due to 1 previous error"), []want{{"src/main.rs:1:1-1:2", "one", "", ""}}},
		"rust, a C library that is missing": {"rust", texts("src/main.rs", "x"),
			`{"reason":"compiler-message","manifest_path":"/app/Cargo.toml","message":{"message":"linking with ` + "`wasm-component-ld`" + ` failed: exit status: 1","level":"error","code":null,"spans":[],"children":[` +
				`{"message":"\"wasm-component-ld\" \"-flavor\" \"wasm\" \"error.o\"","level":"note","spans":[]},{"message":"rust-lld: error: /kild/a.o: undefined symbol: sqlite3_open\nerror: failed to invoke LLD: exit status: 1\n","level":"note","spans":[]}]}}` + "\n",
			[]want{{":0:0", "failed: exit status: 1\nerror: /kild/a.o: undefined symbol: sqlite3_open\nerror: failed to invoke LLD", "no C libraries", ""}}},
		"rust, a broken Cargo.toml": {"rust", texts("src/main.rs", "", "Cargo.toml", "[package]\nname = 7\n"),
			"error: invalid type: integer `7`, expected a string\n --> Cargo.toml:2:8\n  |\n2 | name = 7\n  |        ^\n", []want{{"Cargo.toml:2:8", "invalid type: integer `7`, expected a string", "", ""}}},
		"rust, a crate that does not exist": {"rust", texts("src/main.rs", ""),
			"    Updating crates.io index\nerror: no matching package named `wstdd` found\nlocation searched: crates.io index\n", []want{{":0:0", "no matching package named `wstdd` found\nlocation searched", "cargo search wstdd", ""}}},
		"rust, no network": {"rust", texts("src/main.rs", ""),
			"warning: spurious network error (1 try remaining): [6] Could not resolve host: index.crates.io\nerror: failed to get `wstd` as a dependency\n", []want{{":0:0", "could not be downloaded", "DNS", ""}}},

		"go, bytes before the column": {"go", texts("function.go", "package main\n\n\ts := \"🎉é\"; var n int = s\n"),
			"kild-folder: .\nError: 'go build' command failed: # function\n./function.go:3:29: cannot use s\n", []want{{"function.go:3:26", "cannot use s", "", ""}}},
		"go, a mark at the start of the file": {"go", texts("a.go", "\uFEFFpackage x y\n"), "a.go:1:14: after\n", []want{{"a.go:1:11", "after", "", ""}}},
		"go, another folder": {"go", texts("cmd/a.go", "", "lib/b.go", "x"),
			"kild-folder: cmd\n# function/lib\n../lib/b.go:1:1: first\n\thave (int)\n\twant (string)\n", []want{{"lib/b.go:1:1", "first\nhave (int)\nwant (string)", "", ""}}},
		"go, a module that is missing": {"go", texts("function.go", "package main\nimport \"a.test/b\"\n"),
			"Error: 'go build' command failed: function.go:2:8: no required module provides package a.test/b; to add it:\n\tgo get a.test/b\n", []want{{"function.go:2:8", "no required module provides package a.test/b; to add it:", "go get a.test/b", ""}}},
		"go, a module and no network": {"go", texts("function.go", "package main\nimport \"a.test/b\"\n"),
			"go: a.test/b: Get \"https://proxy.golang.org/a.test/b\": dial tcp: lookup proxy.golang.org: no such host\nfunction.go:2:8: no required module provides package a.test/b; to add it:\n\tgo get a.test/b\n",
			[]want{{":0:0", "could not be downloaded", "DNS", ""}, {"function.go:2:8", "no required module provides", "go get", ""}}},
		"go, an error that the second build solved": {"go", texts("function.go", "package main\nimport \"a.test/b\"\nx\n"),
			"function.go:2:8: no required module provides package a.test/b; to add it:\n\tgo get a.test/b\n" + goAgain + "\ngo: finding module for package a.test/b\nfunction.go:3:1: undefined: x\n", []want{{"function.go:3:1", "undefined: x", "", ""}}},
		"go, no wasi module after both builds": {"go", texts("function.go", "x"),
			kildLine(`{"kind":"go-wasi"}`) + "function.go:1:1: old\n" + goAgain + "\n", []want{{":0:0", "go.mod does not ask for", "go get", ""}}},
		"go, a package that needs C": {"go", texts("function.go", "package main\nimport \"a.test/b\"\n"),
			"function.go:2:8: build constraints exclude all Go files in /kild/cache/mod/a.test/b@v1.0.0\n", []want{{"function.go:2:8", "build constraints", "needs C code", ""}}},
		"go, a package of a package that needs C": {"go", texts("function.go", ""),
			"package function\n\timports a.test/b: build constraints exclude all Go files in /kild/cache/mod/a.test/b@v1.0.0\n", []want{{":0:0", "imports a.test/b: build constraints", "needs C code", ""}}},
		"go, code of a module":     {"go", texts("function.go", ""), "../kild/cache/mod/a.test/b@v1.0.0/c.go:3:1: undefined: x\n", []want{generated("in b@v1.0.0/c.go: undefined: x")}},
		"go, a broken go.mod":      {"go", texts("go.mod", "module x\ngo what\n"), "go: errors parsing go.mod:\ngo.mod:2: invalid go version 'what'\n", []want{{"go.mod:2:0", "invalid go version", "", ""}}},
		"go, a newer Go is wanted": {"go", texts("go.mod", "x"), "go: go.mod requires go >= 1.99 (running go 1.27.5; GOTOOLCHAIN=local)\n", []want{{":0:0", "go.mod requires go >= 1.99", "images.go", ""}}},

		"javascript, bytes from the start of the line": {"javascript", texts("function.ts", "x\n\tfetch() { const s = \"🎉é\"; return new Response(\"hi\" };\n"),
			kildLine(`{"severity":"error","message":"Expected \")\" but found \"}\"","unit":"byte","file":"function.ts","line":2,"column":57,"endLine":2,"endColumn":58}`), []want{{"function.ts:2:54-2:55", `Expected ")"`, "", ""}}},
		"javascript, a package that is missing": {"javascript", texts("a.js", "import 'x'"),
			kildLine(`{"message":"Could not resolve \"@a/b/c\"","unit":"byte","file":"a.js","line":1,"column":8,"endLine":1,"endColumn":11,"kind":"module","name":"@a/b/c"}`), []want{{"a.js:1:8-1:11", "Could not resolve", "npm install @a/b.", ""}}},
		"javascript, in a package": {"javascript", texts("a.js", ""), kildLine(`{"message":"bad","file":"node_modules/x/y.js","line":1,"column":1}`), []want{generated("bad")}},
		"javascript, no Intl":      {"javascript", texts("a.js", "Intl"), kildLine(`{"message":"Intl is not defined","code":"ReferenceError","kind":"start","file":"a.js","line":1,"column":1,"unit":"utf16"}`), []want{{"a.js:1:1", "Intl is not defined", "no Intl", "ReferenceError"}}},
		"javascript, a timer":      {"javascript", texts("a.js", ""), kildLine(`{"message":"setTimeout can only be used during request handling, not during initialization","kind":"start","generated":true}`), []want{{"generated", "setTimeout", "Move this into a handler", ""}}},
		"javascript, no handler":   {"javascript", texts("a.js", ""), kildLine(`{"file":"a.js","kind":"handler"}`), []want{{"a.js:0:0", "no handler", "export default", ""}}},

		"python, characters": {"python", texts("main.py", "\ts = \"🎉é\"; x y\n"),
			kildLine(`{"message":"invalid syntax","file":"main.py","line":1,"column":12,"endLine":1,"endColumn":13,"unit":"char","code":"SyntaxError"}`), []want{{"main.py:1:13-1:14", "invalid syntax", "", "SyntaxError"}}},
		"python, a module that is missing": {"python", texts("main.py", "import a.b"), kildLine(`{"message":"No module named 'a'","file":"main.py","line":1,"kind":"module","name":"a","code":"ModuleNotFoundError"}`),
			[]want{{"main.py:1:0", "No module named 'a'", "Add a to requirements.txt", "ModuleNotFoundError"}}},
		"python, a socket": {"python", texts("main.py", "import socket"), kildLine(`{"message":"No module named '_socket'","file":"main.py","line":1,"kind":"module","name":"_socket","code":"ModuleNotFoundError"}`),
			[]want{{"main.py:1:0", "No module named '_socket'", "no sockets", "ModuleNotFoundError"}}},
		"python, after the last line": {"python", texts("main.py", "x\n"), kildLine(`{"message":"unexpected EOF","file":"main.py","line":9,"column":1}`), []want{{"main.py:0:0", "unexpected EOF", "", ""}}},

		"forged paths": {"python", texts("main.py", "x"), kildLine(`{"message":"a","file":"/etc/passwd","line":1}`) + kildLine(`{"message":"b","file":"../../etc/passwd","line":1}`) + kildLine(`{"message":"c","file":"main.py\u0000","line":1}`) + kildLine(`{"message":"d","file":"main.py","line":-5,"column":-1}`),
			[]want{generated("a"), generated("b"), generated("c"), {"main.py:0:0", "d", "", ""}}},
		"text that hides something": {"python", texts("main.py", "x"), kildLine(`{"message":"\u001b[31mred\u001b[0m \u202eabc\u2066\u0007 \u001b]8;;http://x\u0007link","code":"<b>","hint":"x"}`), []want{{":0:0", "red abc link", "", ""}}},
		"not UTF-8":                 {"go", []File{{Path: "a.go", Content: []byte("\xff\xfe x\n")}}, "a.go:1:4: bad \xff\xfe name\n", []want{{"a.go:1:4", "bad \uFFFD name", "", ""}}},
		"twice the same":            {"go", texts("a.go", "x"), "a.go:1:1: x\na.go:1:1: x\n", []want{{"a.go:1:1", "x", "", ""}}},
		"an error before a warning": {"python", texts("a.py", "x"), kildLine(`{"message":"w","severity":"warning","file":"a.py","line":1}`) + kildLine(`{"message":"e","file":"a.py","line":1}`), []want{{"a.py:1:0", "e", "", ""}, {"a.py:1:0", "w", "", ""}}},
		"nothing at all":            {"rust", nil, "", []want{{":0:0", "ended with status 1 and printed nothing", "log", ""}}},
		"nothing that is known":     {"javascript", nil, "one\n\n\x1b[1mtwo\n", []want{{":0:0", "The compiler failed:\none\ntwo", "log", ""}}},
		"killed":                    {"go", texts("a.go", "x"), "a.go:1:1: x\nkild-exit: 137\n", []want{{":0:0", "ran out of memory", "2048 MB: the setting functions.wasm.build.memory_mb", ""}, {"a.go:1:1", "x", "", ""}}},
		"the linker was killed":     {"go", nil, "/usr/local/go/pkg/tool/linux_amd64/link: signal: killed\n", []want{{":0:0", "ran out of memory", "functions.wasm.build.memory_mb", ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, more := Diagnostics(c.id, []byte(c.out), c.files, true, 2048, 100)
			if len(got) != len(c.want) || more != 0 {
				t.Fatalf("%d and %d more: %+v", len(got), more, got)
			}
			for i, w := range c.want {
				d := got[i]
				if d.Generated != (w.at == "generated") || !d.Generated && where(d) != w.at || d.Generated && where(d) != ":0:0" {
					t.Errorf("at %s (generated: %v), want %s", where(d), d.Generated, w.at)
				}
				if !strings.Contains(d.Message, w.message) || !strings.Contains(d.Hint, w.hint) || d.Code != w.code {
					t.Errorf("%+v, want %+v", d, w)
				}
			}
		})
	}
}

// TestRecordedErrors reads what the tools really wrote about the source beside it. Only the folders'
// names were changed, to those of the build.
func TestRecordedErrors(t *testing.T) {
	for id, c := range map[string]struct {
		entry string
		want  []string // place and the start of the message
	}{
		"rust": {"src/main.rs", []string{
			"src/main.rs:1:5-1:18 unresolved import `missing_crate`",
			"src/main.rs:14:38-14:45 cannot find value `nothing` in this scope",
			"src/main.rs:15:15-15:22 cannot find type `HashMap` in this scope",
			"src/main.rs:16:36-16:50 cannot find value `undefined_name` in this scope",
			"src/main.rs:12:30-12:31 mismatched types\nexpected `u32`, found `&str`",
			"src/main.rs:6:12-6:13 cannot add `&str` to `&str`",
		}},
		"go": {"function.go", []string{
			"function.go:15:18 declared and not used: n",
			"function.go:15:26 cannot use s (variable of type string) as int value in variable declaration",
			"function.go:16:12 too many arguments in call to lib.Do\nhave (number, number)\nwant (string)",
			"function.go:17:2 undefined: undefinedName",
		}},
		"javascript": {"function.ts", []string{"function.ts:2:54-2:55 Expected \")\" but found \"}\""}},
		"python":     {"main.py", []string{"main.py:2:20 '(' was never closed"}},
	} {
		source, err := os.ReadFile("testdata/errors/" + id + "/source.txt")
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.ReadFile("testdata/errors/" + id + "/out.txt")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := Diagnostics(id, out, texts(c.entry, string(source)), true, 2048, 100)
		for i, d := range got {
			if line := where(d) + " " + d.Message; i >= len(c.want) || !strings.HasPrefix(line, c.want[i]) {
				t.Errorf("%s: %d: %q (hint: %s)", id, i, line, d.Hint)
			}
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: %d diagnostics, want %d", id, len(got), len(c.want))
		}
	}
}

func TestDiagnosticsWithoutAFailure(t *testing.T) {
	files := texts("a.py", "x")
	out := kildLine(`{"message":"w","severity":"warning","file":"a.py","line":1}`) + kildLine(`{"message":"of a first try"}`)
	if got, more := Diagnostics("python", []byte(out), files, false, 1, 10); len(got) != 1 || got[0].Severity != "warning" || more != 0 {
		t.Errorf("%+v %d", got, more)
	}
	if got, _ := Diagnostics("python", nil, files, false, 1, 10); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

// TestManyErrors: a build that prints without end is read in bounded time, and what is left out is counted.
func TestManyErrors(t *testing.T) {
	started := time.Now()
	long := strings.Repeat("é", 1<<20)
	var goErrors, rustErrors, others strings.Builder
	for i := range 20_000 {
		fmt.Fprintf(&goErrors, "a.go:1:%d: undefined: x%d\n", 1<<20, i)
		if i < 10_000 {
			rustErrors.WriteString(rustLine("/app"+strings.Repeat("/a", 500)+"/Cargo.toml", "error", "", fmt.Sprint("e", i), span("x.rs", 1, 1<<19, 1<<20)))
		}
		others.WriteString("error: something else\n")
	}
	if got, more := Diagnostics("go", []byte(goErrors.String()), texts("a.go", long), true, 1, 50); len(got) != 50 || more != 20_000-50 || got[0].Line != 1 {
		t.Errorf("Go: %d and %d", len(got), more)
	}
	if got, more := Diagnostics("rust", []byte(rustErrors.String()), texts("x.rs", long), true, 1, 50); len(got) != 50 || more == 0 {
		t.Errorf("Rust: %d and %d", len(got), more)
	}
	if got, _ := Diagnostics("rust", []byte(others.String()), nil, true, 1, 50); len(got) == 0 {
		t.Error("cargo: nothing")
	}
	if got, _ := Diagnostics("rust", []byte(strings.Repeat("{", 40<<20)), nil, true, 1, 50); len(got) != 1 {
		t.Errorf("one line without end: %d", len(got))
	}
	if d := time.Since(started); d > 30*time.Second {
		t.Errorf("it took %s", d)
	}
	got, _ := Diagnostics("python", []byte(kildLine(`{"message":"`+strings.Repeat("🎉", 9000)+`"}`)), nil, true, 1, 50)
	if len(got) != 1 || len(got[0].Message) > maxMessage || !utf8.ValidString(got[0].Message) || !strings.HasSuffix(got[0].Message, "🎉…") {
		t.Errorf("a long message: %d bytes", len(got[0].Message))
	}
}

// FuzzDiagnostics: whatever a build prints, a diagnostic is about a place that is there.
func FuzzDiagnostics(f *testing.F) {
	source := "package x\n\tlet s = \"🎉é\";\r\n\xff\n"
	for _, id := range IDs() {
		for _, out := range []string{
			"", "\x00", "{", "kild-folder: ../..\na.go:1:1: x\n\ty\n", "kild-exit: -9999999999999999999999\n",
			rustLine("/app/Cargo.toml", "error", "E1", "m", span("a.go", 2, 3, 99, "expansion", map[string]any{"span": span("a.go", 1, 1, 1)})),
			kildLine(`{"message":"m","file":"a.go","line":2,"column":14,"endLine":3,"endColumn":9,"unit":"byte"}`), kildLine(`{"kind":"native","name":"\u202e"}`),
			"Error: 'go build' command failed: ./a.go:2:14: x\n", "error: failed to parse manifest at `/app/a.go`\n\nCaused by:\n  TOML parse error at line 2, column 5\n",
		} {
			f.Add(id, []byte(out), true)
		}
	}
	f.Fuzz(func(t *testing.T, id string, out []byte, failed bool) {
		got, more := Diagnostics(id, out, texts("a.go", source), failed, 2048, 20)
		if len(got) > 20 || more < 0 || failed && (len(got) == 0 || got[0].Severity != "error") {
			t.Fatalf("%d and %d more", len(got), more)
		}
		lines := strings.Split(source, "\n")
		for _, d := range got {
			if d.File != "" && d.File != "a.go" || d.File == "" && d.Line != 0 || d.Line < 0 || d.Line > len(lines) || d.Line == 0 && d.Column != 0 {
				t.Fatalf("a place that is not there: %+v", d)
			}
			if d.Column < 0 || d.Line > 0 && d.Column > len(lines[d.Line-1])+1 || d.EndLine != 0 && d.EndLine < d.Line || d.EndLine == d.Line && d.EndLine != 0 && d.EndColumn <= d.Column {
				t.Fatalf("a column that is not there: %+v", d)
			}
			if !utf8.ValidString(d.Message+d.Hint) || strings.ContainsAny(d.Message+d.Hint+d.Code, "\x1b\x00\u202e") || d.Message == "" || len(d.Message) > maxMessage {
				t.Fatalf("a text that is not clean: %q", d.Message+d.Hint)
			}
		}
	})
}
