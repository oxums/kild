package main

// The project file in TypeScript (D352): one test per edge case of
// docs/33-p4-build.md "iacts", in that order. A runtime of this machine runs
// the files; CI has Node and Bun from mise.toml.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/iac"
	"github.com/lu2000luk/kild/core/iac/ts"
)

const tsImport = `import { database, defineProject, fromEnv, image, repo, secret, service, volume } from "./kild.gen.ts";` + "\n"

// oneService is a project file with config, a list of object fields, on line 3.
func oneService(fields string) string {
	return tsImport + "export default defineProject({ project: \"shop\", environments: [\"production\"] }, (env) => [\n  service(\"web\", { " + fields + " }),\n]);\n"
}

func tsFixture() ts.Input {
	return ts.Input{Version: "1.0.0", Kinds: map[string]json.RawMessage{
		"service": json.RawMessage(`{"type":"object","properties":{"replicas":{"type":"integer","default":1}}}`), "cron": json.RawMessage(`"service"`)},
		Templates: []ts.Template{{ID: "postgres", Image: "postgres:17", Variables: map[string]iac.Var{"POSTGRES_PASSWORD": {Secret: true, Value: "${{ secret(32) }}"}},
			Volumes: []ts.TemplateVolume{{Name: "data", MountPath: "/var/lib/postgresql/data"}}, Meta: json.RawMessage(`{"id":"postgres"}`)}}}
}

// tsRuntimeFor gives the runtime by name, or skips; in CI a missing Node or Bun is a failure.
func tsRuntimeFor(t *testing.T, name string) {
	t.Helper()
	if _, err := findRuntime(t.Context(), name, t.TempDir(), time.Minute); err != nil {
		if os.Getenv("CI") != "" && name != "deno" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
}

// tsProject writes .kild/project.ts and its types into a new folder.
func tsProject(t *testing.T, src string) string {
	t.Helper()
	return tsProjectIn(t, t.TempDir(), src)
}

func tsProjectIn(t *testing.T, root, src string) string {
	t.Helper()
	dir := filepath.Join(root, linkDir)
	gen, _ := ts.Generate(tsFixture())
	for name, content := range map[string][]byte{"project.ts": []byte(src), ts.GenFile: gen, "package.json": []byte(ts.PackageJSON)} {
		if err := writeFileAtomic(filepath.Join(dir, name), content); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "project.ts")
}

func tsSet() tsSettings {
	return tsSettings{runtime: "auto", timeout: time.Minute, maxOutput: 1 << 20, secrets: true, types: "warn"}
}

func evalTS(t *testing.T, src string) (*evaluated, error) {
	t.Helper()
	return evaluateTS(t.Context(), tsProject(t, src), "plan", tsSet(), false)
}

// refused is the error of a file kild must not accept: its code, and text it has.
func refused(t *testing.T, err error, code string, want ...string) cliError {
	t.Helper()
	var ce *cliError
	if !errors.As(err, &ce) {
		t.Fatalf("want %s, got %v", code, err)
	}
	if ce.Code != code {
		t.Fatalf("code %s, want %s: %s / %s", ce.Code, code, ce.What, ce.Why)
	}
	all := ce.What + "\n" + ce.Why + "\n" + ce.Fix + "\n" + ce.Cmd
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in:\n%s", w, all)
		}
	}
	for _, w := range []string{"iac_eval", "kild.gen.ts:", "[stdin]", "[eval"} {
		if strings.Contains(all, w) {
			t.Errorf("shows Kild's own code (%q):\n%s", w, all)
		}
	}
	return *ce
}

// said runs f and returns what the CLI printed.
func said(t *testing.T, f func() error) (out, errs string, err error) {
	t.Helper()
	oldFile, oldOut, oldErr := os.Stdout, stdout, stderr
	r, w, perr := os.Pipe()
	if perr != nil {
		t.Fatal(perr)
	}
	var eb bytes.Buffer
	os.Stdout, stdout, stderr = w, &tw{w: w, width: 100}, &tw{w: &eb, width: 100}
	got := make(chan string)
	go func() { b, _ := io.ReadAll(r); got <- string(b) }()
	defer func() { os.Stdout, stdout, stderr = oldFile, oldOut, oldErr }()
	err = f()
	_ = w.Close()
	return <-got, eb.String(), err
}

func planTS(t *testing.T, file string) (code int, out, errs string) {
	t.Helper()
	out, errs, err := said(t, func() error { return runPlan(iacCmd(file)) })
	var ec exitCode
	switch {
	case err == nil:
		return 0, out, errs
	case errors.As(err, &ec):
		return int(ec), out, errs
	}
	t.Fatalf("kild plan %s: %v", file, err)
	return 1, "", ""
}

// noRuntimes leaves only fake programs on the PATH: name → what --version prints.
func noRuntimes(t *testing.T, fakes map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, version := range fakes {
		file, script := name, "#!/bin/sh\necho "+version+"\n"
		if runtime.GOOS == "windows" {
			file, script = name+".cmd", "@echo "+version+"\r\n"
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(script), 0o755); err != nil { //nolint:gosec // a program
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// 3. A syntax error or an exception: message, file and line, nothing of the snippet.
func TestEvaluationErrors(t *testing.T) {
	tsRuntimeFor(t, "auto")
	file := tsProject(t, tsImport+`import { size } from "./sizes.ts";`+"\nexport default defineProject({ environments: [\"production\"] }, () => [service(\"web\", { config: { replicas: size() } })]);\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(file), "sizes.ts"), []byte("export function size(): number {\n  throw new Error(\"no size\");\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := evaluateTS(t.Context(), file, "plan", tsSet(), false)
	refused(t, err, "iac_evaluation_failed", "sizes.ts:2", "no size")

	t.Setenv("KEY_FOR_TEST", "a-value-nobody-may-see")
	for name, c := range map[string]struct {
		src, code string
		want      []string
	}{
		"syntax":         {tsImport + "const x = ;\n", "iac_evaluation_failed", []string{"project.ts:2"}},
		"exception":      {tsImport + "\nthrow new Error(\"broken\");\n", "iac_evaluation_failed", []string{"project.ts:3", "broken"}},
		"value in error": {tsImport + "throw new Error(\"bad key \" + process.env.KEY_FOR_TEST);\n", "iac_evaluation_failed", []string{"bad key $KEY_FOR_TEST"}},
		"thrown text":    {tsImport + "throw \"just text\";\n", "iac_evaluation_failed", []string{"just text"}},
		"import":         {"import { nope } from \"./kild.gen.ts\";\nexport default nope;\n", "iac_evaluation_failed", []string{"nope", "kild types"}},
		"no package":     {"import x from \"a-package-that-is-not-here\";\nexport default x;\n", "iac_evaluation_failed", []string{"a-package-that-is-not-here", "npm install"}},
		"waits for ever": {tsImport + "await new Promise(() => {});\n", "iac_no_result", []string{"await for something"}},
		"exit":           {tsImport + "process.exit(3);\n", "iac_no_result", []string{"process.exit()"}},
		"no template": {strings.Replace(oneService(""), `service("web", {  })`, `database("db", { template: "oracle" })`, 1), "iac_evaluation_failed",
			[]string{"project.ts:3", `"oracle"`, "postgres", "kild types"}},
		"value as secret": {oneService(`variables: { A: secret("hunter2") }`), "iac_evaluation_failed", []string{"project.ts:3", "fromEnv("}},
		"unknown field":   {oneService(`replicas: 3`), "iac_invalid_file", []string{"project.ts:3", "replicas"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := evalTS(t, c.src)
			if c.code == "iac_invalid_file" { // whatever a YAML file with the same mistake gets
				var ce *cliError
				if !errors.As(err, &ce) {
					t.Fatal(err)
				}
				c.code = ce.Code
			}
			ce := refused(t, err, c.code, c.want...)
			if strings.Contains(ce.Why, "nobody-may-see") || strings.Contains(ce.Why, "hunter2") {
				t.Errorf("shows a value: %s", ce.Why)
			}
		})
	}
}

// 5. What the function returns.
func TestReturnShapes(t *testing.T) {
	tsRuntimeFor(t, "auto")
	project := func(fn string) string {
		return tsImport + "export default defineProject({ environments: [\"production\"] }, " + fn + ");\n"
	}
	for name, c := range map[string]struct {
		src  string
		want string // "" when it works
	}{
		"list":                {project(`() => [service("web")]`), ""},
		"async":               {project(`async () => [Promise.resolve(service("web"))]`), ""},
		"left out":            {project(`(env) => [service("web"), env.is("production") ? null : service("b"), false, undefined]`), ""},
		"empty":               {project(`() => []`), ""},
		"template":            {project(`(env) => [database("db", { template: "postgres", variables: { POSTGRES_PASSWORD: env.pick({ pr: "x" }) } })]`), ""},
		"nothing":             {project(`() => { service("web"); }`), "returned nothing for environment production"},
		"one resource":        {project(`() => service("web")`), "not a list"},
		"text":                {project(`() => "web"`), "a string"},
		"text in the list":    {project(`() => [service("web"), "web"]`), "Item 2"},
		"resources no list":   {project(`() => ({ resources: service("web") })`), "not a list"},
		"function in a value": {project(`() => [service("web", { config: { replicas: () => 2 } })]`), "is a function"},
		"NaN":                 {project(`() => [service("web", { config: { replicas: Number("x") } })]`), "NaN"},
		"promise in a value":  {project(`() => [service("web", { config: { replicas: Promise.resolve(2) } })]`), "await"},
		"resource as a value": {project(`() => { const a = service("a"); return [a, service("web", { variables: { A: a } })]; }`), `.ref("NAME")`},
		"map":                 {project(`() => [service("web", { variables: new Map([["A", "b"]]) as never })]`), "is a Map"},
		"loop":                {project(`() => { const c = {}; c.c = c; return [service("web", { config: c })]; }`), "contains itself"},
		"no export":           {tsImport, "default export"},
		"unknown option":      {tsImport + `export default defineProject({ environments: ["production"], envs: [] }, () => []);`, `"envs"`},
		"no environments":     {tsImport + `export default defineProject({ environments: [] }, () => []);`, "manages no environments"},
		"same environment":    {tsImport + `export default defineProject({ environments: ["a", "a"] }, () => []);`, "listed twice"},
		"named default":       {tsImport + `export default defineProject({ environments: ["default"] }, () => []);`, "env.pick"},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := evalTS(t, c.src)
			if c.want != "" {
				refused(t, err, "iac_evaluation_failed", c.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := e.parsed.Body("production")
			if err != nil {
				t.Fatal(err)
			}
			if db := body.Resources["db"]; name == "template" && !db.Variables["POSTGRES_PASSWORD"].Secret {
				t.Errorf("env.pick without a match removed the template's variable: %s", e.doc)
			}
			want := map[string]int{"empty": 0, "template": 2}
			n, ok := want[name]
			if !ok {
				n = 1
			}
			if len(body.Resources) != n {
				t.Errorf("%d resources, want %d: %s", len(body.Resources), n, e.doc)
			}
		})
	}
}

// spawns starts another program from a project file that writes to the file beat for as long as it lives.
func spawns(beat string) string {
	raw, _ := json.Marshal(beat)
	return `import { spawn } from "node:child_process";
import { appendFileSync, existsSync } from "node:fs";
const beat = ` + string(raw) + `;
spawn(process.execPath, ["-e", "setInterval(() => require('node:fs').appendFileSync(" + JSON.stringify(beat) + ", 'x'), 50)"], { stdio: "ignore" });
while (!existsSync(beat)) await new Promise((ok) => setTimeout(ok, 20));
appendFileSync(beat, "y");
`
}

// stopped waits until nothing writes to beat any more.
func stopped(t *testing.T, beat string) {
	t.Helper()
	size := func() int64 {
		st, err := os.Stat(beat)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	for range 20 {
		before := size()
		time.Sleep(500 * time.Millisecond)
		if size() == before {
			return
		}
	}
	t.Error("a program the file started still runs")
}

// 8. An endless loop ends at the limit with its children; an open handle does not hold the plan up.
func TestTimeoutKillsTree(t *testing.T) {
	tsRuntimeFor(t, "auto")
	s := tsSet()
	s.timeout = 8 * time.Second
	beat := filepath.Join(t.TempDir(), "beat")
	_, err := evaluateTS(t.Context(), tsProject(t, spawns(beat)+"while (true) {}\n"), "plan", s, false)
	refused(t, err, "iac_timeout", "8s", "16s")
	stopped(t, beat)
	if _, err := evalTS(t, "setInterval(() => {}, 1000);\n"+oneService("")); err != nil {
		t.Errorf("an open timer: %v", err)
	}
}

// 10. A secret from process.env as a value.
func TestSecretLeakRefused(t *testing.T) {
	tsRuntimeFor(t, "auto")
	const value = "correct-horse-battery-9"
	t.Setenv("DB_PASSWORD", value)
	t.Setenv("PLAIN_NAME", "another-long-value-7")
	t.Setenv("IMAGE_TAG", "1.4.2-rc1")
	t.Setenv("BACKING", "postgres://u:sup3r@db.example/x")
	t.Setenv("STRIPE", "sk_live_51HabcDEF234xyzXYZ")
	t.Setenv("ODD_PASSWORD", "a b/c?d=e&f")
	for name, c := range map[string]struct{ fields, name string }{
		"value":           {`variables: { DATABASE_PASSWORD: process.env.DB_PASSWORD! }`, "DB_PASSWORD"},
		"inside a text":   {"variables: { URL: `postgres://u:${process.env.DB_PASSWORD}@db/x` }", "DB_PASSWORD"},
		"by its key":      {`variables: { API_TOKEN: process.env.PLAIN_NAME! }`, "PLAIN_NAME"},
		"also fromEnv":    {`variables: { A: fromEnv("PLAIN_NAME"), B: process.env.PLAIN_NAME! }`, "PLAIN_NAME"},
		"destructured":    {`variables: (({ DB_PASSWORD }) => ({ X: DB_PASSWORD! }))(process.env)`, "DB_PASSWORD"},
		"a URL with one":  {`variables: { DATABASE: process.env.BACKING! }`, "BACKING"},
		"by its looks":    {`variables: { PAY: process.env.STRIPE! }`, "STRIPE"},
		"encoded":         {`variables: { U: "http://x/?p=" + encodeURIComponent(process.env.ODD_PASSWORD!) }`, "ODD_PASSWORD"},
		"not a variable":  {`config: { startCommand: "run " + process.env.DB_PASSWORD }`, "DB_PASSWORD"},
		"invalid as well": {`nonsense: process.env.DB_PASSWORD`, "DB_PASSWORD"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := evalTS(t, oneService(c.fields))
			ce := refused(t, err, "iac_secret_in_file", "project.ts:3", "$"+c.name, "fromEnv(\""+c.name+"\")")
			if name == "not a variable" && !strings.Contains(ce.Fix+ce.Why, "variables: { DB_PASSWORD: fromEnv(") {
				t.Errorf("startCommand cannot be a fromEnv: %s", ce.Why)
			}
			if strings.Contains(ce.Why+ce.Fix, value) || strings.Contains(ce.Why, "another-long") || strings.Contains(ce.Why, "sup3r") {
				t.Errorf("shows the value: %s", ce.Why)
			}
		})
	}
	e, err := evalTS(t, oneService("source: image(`acme/web:${process.env.IMAGE_TAG}`), variables: { DB: fromEnv(\"DB_PASSWORD\"), GEN: secret(\"${{ secret(32) }}\") }"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(e.doc, []byte("acme/web:1.4.2-rc1")) || !slices.Equal(e.parsed.FromEnvNames(), []string{"DB_PASSWORD"}) || bytes.Contains(e.doc, []byte(value)) {
		t.Errorf("%s", e.doc)
	}
	// Bun and Deno have an environment of their own.
	t.Setenv("PIN_CODE_SECRET", "hunter-22-and-more")
	for name, get := range map[string]string{"bun": `(globalThis as any).Bun.env.PIN_CODE_SECRET`, "deno": `(globalThis as any).Deno.env.get("PIN_CODE_SECRET")`} {
		t.Run(name, func(t *testing.T) {
			tsRuntimeFor(t, name)
			s := tsSet()
			s.runtime = name
			_, err := evaluateTS(t.Context(), tsProject(t, oneService("variables: { A: "+get+" }")), "plan", s, false)
			refused(t, err, "iac_secret_in_file", "$PIN_CODE_SECRET")
			_, err = evaluateTS(t.Context(), tsProject(t, tsImport+"throw new Error(\"bad \" + "+get+");\n"), "plan", s, false)
			if ce := refused(t, err, "iac_evaluation_failed", "bad $PIN_CODE_SECRET", "project.ts:2"); strings.Contains(ce.Why, "hunter") {
				t.Error(ce.Why)
			}
		})
	}
}

func TestCommonJSRepository(t *testing.T) {
	tsRuntimeFor(t, "auto")
	iacServer(t)
	file := tsProject(t, oneService(""))
	dir := filepath.Dir(file)
	for _, p := range []string{filepath.Join(dir, ts.GenFile), filepath.Join(dir, "package.json")} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "package.json"), []byte(`{"type":"commonjs"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := iacCmd(file)
	iacf.createProject = true
	if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
		t.Fatal(err)
	}
	own := []byte(`{"type":"module","name":"mine"}`)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), own, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := said(t, func() error { return runTypes(iacCmd(file)) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "package.json")); !bytes.Equal(got, own) {
		t.Errorf("replaced the user's package.json: %s", got)
	}
}

// 12. Spaces, letters and signs in the path, on every runtime here.
func TestImportPathWindows(t *testing.T) {
	for _, name := range []string{"node", "bun", "deno"} {
		t.Run(name, func(t *testing.T) {
			tsRuntimeFor(t, name)
			root := filepath.Join(t.TempDir(), "mein projékt #1 100% ñ")
			s := tsSet()
			s.runtime = name
			e, err := evaluateTS(t.Context(), tsProjectIn(t, root, oneService(`config: { replicas: 2 }`)), "plan", s, true)
			if err != nil {
				t.Fatal(err)
			}
			var at *iac.Error
			if !errors.As(e.parsed.Locate("production", []iac.Problem{{Path: "/resources/web/spec/config", Message: "x"}}), &at) || at.Problems[0].Line != 3 || at.Problems[0].File != "" {
				t.Errorf("the service is at %+v", at)
			}
			_, err = evaluateTS(t.Context(), tsProjectIn(t, root, tsImport+"throw new Error(\"broken\");\n"), "plan", s, false)
			refused(t, err, "iac_evaluation_failed", "project.ts:2", "broken")
		})
	}
	for _, p := range []string{"/home/a b/ü#1%20/project.ts", "/x/project.ts"} {
		if runtime.GOOS == "windows" {
			p = `C:` + filepath.FromSlash(p)
		}
		if got := fromFileURL(fileURL(p)); got != p {
			t.Errorf("%s came back as %s (%s)", p, got, fileURL(p))
		}
	}
	if runtime.GOOS == "windows" {
		if got := fromFileURL(fileURL(`\\server\share\project.ts`)); got != `\\server\share\project.ts` {
			t.Errorf("a share: %s", got)
		}
	}
}

// 15. An environment only the server has is left alone.
func TestUnlistedEnvironment(t *testing.T) {
	tsRuntimeFor(t, "auto")
	iacServer(t)
	two := strings.Replace(oneService(""), `["production"]`, `["production", "staging"]`, 1)
	file := tsProject(t, two)
	c := iacCmd(file)
	iacf.createProject, iacf.createEnvs = true, true
	if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(oneService(""), "\n]);", "\n  service(\"api\"),\n]);", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	c = iacCmd(file)
	flagJSON = true
	out, _, _ := said(t, func() error { return runPlan(c) })
	flagJSON = false
	if !strings.Contains(out, "production") || strings.Contains(out, "staging") {
		t.Errorf("the plan touches staging: %s", out)
	}
}

// 16. A saved plan needs no runtime.
func TestSavedPlanNeedsNoRuntime(t *testing.T) {
	tsRuntimeFor(t, "auto")
	iacServer(t)
	file := tsProject(t, oneService(""))
	c := iacCmd(file)
	iacf.createProject = true
	if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MY_TOKEN", "the-secret-of-this-test")
	if err := os.WriteFile(file, []byte(oneService(`variables: { TOKEN: fromEnv("MY_TOKEN") }`)), 0o600); err != nil {
		t.Fatal(err)
	}
	c = iacCmd(file)
	saved := filepath.Join(t.TempDir(), "plan.json")
	iacf.out = saved
	var ec exitCode
	if _, _, err := said(t, func() error { return runPlan(c) }); !errors.As(err, &ec) || ec != 2 {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(saved); bytes.Contains(raw, []byte("the-secret-of-this-test")) || !bytes.Contains(raw, []byte(`"source": "`)) {
		t.Errorf("the saved plan: %s", raw)
	}
	noRuntimes(t, nil)
	_, errs, err := said(t, func() error { return runApply(iacCmd(""), []string{saved}) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errs, "changed since") {
		t.Errorf("the file did not change: %s", errs)
	}
}

// 18. Every example, pulled as TypeScript, plans empty; a second pull gives the same bytes.
func TestPullPlanEmptyTS(t *testing.T) {
	tsRuntimeFor(t, "auto")
	iacServer(t)
	examples, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*", ".kild", "project.yaml"))
	if len(examples) < 4 {
		t.Fatalf("expected at least 4 examples, found %v", examples)
	}
	for _, ex := range examples {
		t.Run(filepath.Base(filepath.Dir(filepath.Dir(ex))), func(t *testing.T) {
			src, err := os.ReadFile(ex)
			if err != nil {
				t.Fatal(err)
			}
			p, err := iac.Parse(src)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range p.FromEnvNames() {
				t.Setenv(n, "value-of-"+n)
			}
			yaml := filepath.Join(t.TempDir(), linkDir, "project.yaml")
			if err := writeFileAtomic(yaml, src); err != nil {
				t.Fatal(err)
			}
			t.Chdir(filepath.Dir(filepath.Dir(yaml)))
			c := iacCmd(yaml)
			iacf.createProject, iacf.createEnvs = true, true
			if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
				t.Fatal(err)
			}
			c = iacCmd("") // beside the YAML file: refused, with -o as the way
			iacf.ts = true
			_, _, err = said(t, func() error { return runPull(c) })
			refused(t, err, "file_exists", "kild pull --ts -o")

			file := filepath.Join(filepath.Dir(yaml), "project.ts")
			pull := func() []byte {
				t.Helper()
				c := iacCmd("")
				iacf.output, iacf.ts, iacf.project = file, true, p.File.Project
				if _, _, err := said(t, func() error { return runPull(c) }); err != nil {
					t.Fatalf("kild pull --ts: %v", err)
				}
				raw, _ := os.ReadFile(file)
				return raw
			}
			first := pull()
			if code, out, _ := planTS(t, file); code != 0 {
				t.Fatalf("plan after the pull: exit %d\n%s\n%s", code, out, first)
			}
			if second := pull(); !bytes.Equal(first, second) {
				t.Fatalf("second pull differs:\n%s\n---\n%s", first, second)
			}
			if bytes.Contains(first, []byte("value-of-")) || bytes.Contains(first, []byte("k1.")) {
				t.Errorf("wrote a secret:\n%s", first)
			}
			if p.HasPR() != bytes.Contains(first, []byte("pr: true")) {
				t.Errorf("the pr block:\n%s", first)
			}
			// Printed to compare, in a folder that is not linked: the file here says which project, environments and pr block.
			if err := os.Rename(yaml, yaml+".old"); err != nil {
				t.Fatal(err)
			}
			c = iacCmd("")
			iacf.output, iacf.ts = "-", true
			if out, errs, err := said(t, func() error { return runPull(c) }); err != nil || out != string(first) {
				t.Errorf("kild pull --ts -o -: %v %s\n%s", err, errs, out)
			}
			if err := os.WriteFile(file, append(first, "// mine\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			c = iacCmd("")
			iacf.output = file
			_, _, err = said(t, func() error { return runPull(c) })
			refused(t, err, "local_changes", "kild pull --force")
		})
	}
}

// Exit check: the examples give the same documents as their YAML versions.
func TestTypeScriptExamples(t *testing.T) {
	tsRuntimeFor(t, "auto")
	examples, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*", ".kild", "project.yaml"))
	if len(examples) < 4 {
		t.Fatalf("expected at least 4 examples, found %v", examples)
	}
	for _, ex := range examples {
		name := filepath.Base(filepath.Dir(filepath.Dir(ex)))
		t.Run(name, func(t *testing.T) {
			t.Setenv("SENTRY_DSN", "https://key@sentry.example/1")
			raw, err := os.ReadFile(ex)
			if err != nil {
				t.Fatal(err)
			}
			want, err := iac.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			src, err := os.ReadFile(filepath.Join("..", "..", "examples", "typescript", name, linkDir, "project.ts"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := evaluateTS(t.Context(), tsProject(t, string(src)), "plan", tsSet(), true)
			if err != nil {
				t.Fatal(err)
			}
			sameProject(t, want, got.parsed)
		})
	}
}

// sameProject checks that two project files describe the same environments.
func sameProject(t *testing.T, want, got *iac.Parsed) {
	t.Helper()
	envs := want.Environments()
	if !slices.Equal(envs, got.Environments()) || want.HasPR() != got.HasPR() || want.File.Project != got.File.Project {
		t.Fatalf("%v %q, want %v %q", got.Environments(), got.File.Project, envs, want.File.Project)
	}
	if want.HasPR() {
		envs = append(envs, iac.PREnv)
	}
	for _, e := range envs {
		w, err1 := want.Body(e)
		g, err2 := got.Body(e)
		if err := errors.Join(err1, err2); err != nil {
			t.Fatal(err)
		}
		wr, _ := json.Marshal(w)
		gr, _ := json.Marshal(g)
		if !reflect.DeepEqual(decodeAny(wr), decodeAny(gr)) {
			t.Errorf("%q differs:\nwant %s\ngot  %s", e, wr, gr)
		}
	}
}

// 20. The server has no code that runs a project file, and the CI example never plans a pull request.
func TestServerNeverEvaluates(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "core", "iac", "*.go"))
	more, _ := filepath.Glob(filepath.Join("..", "..", "core", "iac", "ts", "*.go"))
	files = append(append(files, more...), filepath.Join("..", "..", "core", "api", "ops_iac.go"), filepath.Join("..", "..", "core", "api", "ops_iac_ts.go"))
	if len(files) < 8 {
		t.Fatal(files)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range parsed.Imports {
			if slices.Contains([]string{`"os/exec"`, `"syscall"`, `"plugin"`}, i.Path.Value) {
				t.Errorf("%s imports %s", f, i.Path.Value)
			}
		}
	}
	ci, err := os.ReadFile(filepath.Join("..", "..", "examples", "ci", "github-actions-typescript.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^\s+pull_request`).Match(ci) || !bytes.Contains(ci, []byte("kild apply plan.json")) {
		t.Error("the CI example runs a stranger's file, or does not apply the saved plan")
	}
}

// 21. Kild's token does not reach the file.
func TestChildEnvironment(t *testing.T) {
	tsRuntimeFor(t, "auto")
	t.Setenv("KILD_TOKEN", "kild_pat_example")
	t.Setenv("kild_lower", "x")
	t.Setenv("MY_VALUE", "kept")
	e, err := evalTS(t, oneService(`variables: { LEFT: Object.keys(process.env).filter((k) => k.toUpperCase().startsWith("KILD")).join(" "), MINE: process.env.MY_VALUE!, COMMAND: env.command }`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"LEFT":""`, `"MINE":"kept"`, `"COMMAND":"plan"`} {
		if !bytes.Contains(e.doc, []byte(want)) {
			t.Errorf("no %s in %s", want, e.doc)
		}
	}
}

// 22. Ctrl+C.
func TestInterruptCleansUp(t *testing.T) {
	tsRuntimeFor(t, "auto")
	beat := filepath.Join(t.TempDir(), "beat")
	file := tsProject(t, spawns(beat)+"await new Promise(() => setInterval(() => {}, 1000));\n")
	tmp := t.TempDir()
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, tmp)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for range 500 {
			if _, err := os.Stat(beat); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	if _, err := evaluateTS(ctx, file, "plan", tsSet(), false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	stopped(t, beat)
	if left, _ := filepath.Glob(filepath.Join(tmp, "kild-iac-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// kild init writes a file that plans, in both formats, and never over a project that has something.
func TestInit(t *testing.T) {
	tsRuntimeFor(t, "auto")
	iacServer(t)
	for _, asTS := range []bool{true, false} {
		t.Run(fmt.Sprint(asTS), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), fmt.Sprintf("shop-%v", asTS))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			start := func() error {
				_, _, err := said(t, func() error { return runInit(iacCmd(""), asTS) })
				return err
			}
			if err := start(); err != nil {
				t.Fatal(err)
			}
			c := iacCmd("")
			iacf.createProject = true
			if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
				t.Fatal(err)
			}
			refused(t, start(), "file_exists", "kild plan")
			have, err := findProjectFile(".")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(have); err != nil {
				t.Fatal(err)
			}
			refused(t, start(), "project_not_empty", "kild pull --project")
			// Shared variables alone count as well.
			only := filepath.Join(t.TempDir(), "only.yaml")
			if err := os.WriteFile(only, []byte("version: 1\nproject: "+filepath.Base(dir)+"\nsharedVariables: { A: b }\nenvironments: { production: {} }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			c = iacCmd(only)
			iacf.confirmDestructive = true
			if _, _, err := said(t, func() error { return runApply(c, nil) }); err != nil {
				t.Fatal(err)
			}
			refused(t, start(), "project_not_empty", "shared settings")
		})
	}
}

// A server that wants to run code on the developer's machine gets text into the generated file, and nothing more.
func TestGeneratedFileIsInert(t *testing.T) {
	tsRuntimeFor(t, "auto")
	nasty := []string{"*/ globalThis.pwned = 1; /*", "\"; globalThis.pwned = 1; //", "\n globalThis.pwned = 1;\n", "\u2028globalThis.pwned = 1;\u2029", "${globalThis.pwned = 1}",
		"`+(globalThis.pwned = 1)+`", "\\\"; globalThis.pwned = 1; //", "\r globalThis.pwned = 1;", "\u202e;1 = denwp\u2066", "__proto__", "constructor", "</script>", "\x00\u0085\ufeff"}
	all := strings.Join(nasty, " ")
	in := tsFixture()
	in.Version, in.Project = all, all
	schema, _ := json.Marshal(map[string]any{"type": "object", "title": all, "properties": func() map[string]any {
		out := map[string]any{}
		for _, n := range nasty {
			out[n] = map[string]any{"type": "string", "description": n, "default": n, "enum": []string{n, "a"}, "title": n}
		}
		return out
	}()})
	in.Kinds["service"] = schema
	in.Kinds["database"] = json.RawMessage(`"service; globalThis.pwned = 1"`)
	config, variables := map[string]any{}, map[string]iac.Var{}
	for _, n := range nasty {
		in.Components = append(in.Components, ts.Component{ID: n, Component: n, Name: n})
		config[n] = n
		variables[n] = iac.Var{Value: n}
	}
	config["replicas"] = 2
	in.Templates = []ts.Template{{ID: all, Title: all, Image: all, Config: config, Variables: variables, Meta: json.RawMessage(`{"id":"x"}`), Volumes: []ts.TemplateVolume{{Name: "data", MountPath: all}}}}
	gen, _ := ts.Generate(in)

	id, _ := json.Marshal(all)
	src := "import { database, defineProject } from \"./kild.gen.ts\";\nif (\"pwned\" in globalThis) throw new Error(\"pwned\");\n" +
		"export default defineProject({ environments: [\"production\"] }, () => {\n  const db = database(\"db\", { template: " + string(id) + " });\n" +
		"  if (\"pwned\" in globalThis || Object.getPrototypeOf(db) !== Object.prototype) throw new Error(\"pwned\");\n  return [db];\n});\n"
	for _, name := range []string{"node", "bun", "deno"} {
		t.Run(name, func(t *testing.T) {
			tsRuntimeFor(t, name)
			file := tsProject(t, src)
			if err := os.WriteFile(filepath.Join(filepath.Dir(file), ts.GenFile), gen, 0o600); err != nil {
				t.Fatal(err)
			}
			rt, err := findRuntime(t.Context(), name, t.TempDir(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			a, err := runFile(t.Context(), rt, tsSet(), file, "plan", 0, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Environments map[string]struct {
					Resources map[string]struct {
						Spec struct {
							Config map[string]any
							Source map[string]string
						}
					}
				}
			}
			if err := json.Unmarshal(a.Document, &doc); err != nil {
				t.Fatal(err)
			}
			db := doc.Environments["production"].Resources["db"].Spec
			for _, n := range nasty {
				if n != "__proto__" && db.Config[n] != n { // spreading an object leaves __proto__ out on some engines
					t.Errorf("%q became %q", n, db.Config[n])
				}
			}
			if db.Source["image"] != all {
				t.Errorf("%q", db.Source["image"])
			}
		})
	}
	if tsc := typeScript(t); tsc != "" {
		typeCheck(t, tsc, map[string][]byte{ts.GenFile: gen, "project.ts": []byte(src)}, "")
	}
	// The pulled file quotes what the server says the same way.
	body := map[string]any{"version": 1, "project": all, "environments": map[string]any{"production": map[string]any{"resources": map[string]any{
		"web": map[string]any{"kind": "service", "name": all, "spec": map[string]any{"config": config}, "variables": map[string]any{"A": all}}}}}}
	raw, _ := json.Marshal(body)
	p, err := iac.Parse(yamlSafe(raw))
	if err != nil {
		t.Fatal(err)
	}
	pulled, err := ts.Render(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := evalTS(t, string(pulled))
	if err != nil {
		t.Fatalf("%v\n%s", err, pulled)
	}
	sameProject(t, p, got.parsed)
}

// Every text survives the way through the YAML parser the server uses.
func TestYAMLSafe(t *testing.T) {
	texts := []string{"plain", "a: b # c", "\u0085\u2028\u2029\ufeff\ufffe\uffff\x7f\x00", "tab\tline\nreturn\r", "😀 é", "yes", "0123", "1e5", `back\slash "quote"`, "{{ }}", "*/"}
	vars := map[string]any{}
	for i, s := range texts {
		vars[fmt.Sprintf("V%d", i)] = s
	}
	doc, _ := json.Marshal(map[string]any{"version": 1, "environments": map[string]any{"production": map[string]any{"resources": map[string]any{"web": map[string]any{"kind": "service", "variables": vars}}}}})
	safe := yamlSafe(doc)
	p, err := iac.Parse(safe)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Body("production")
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range texts {
		if got := b.Resources["web"].Variables[fmt.Sprintf("V%d", i)].Value; got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

// ---- tsc ----

// typeScript is the compiler of web/'s dependencies, "" when they are not installed.
func typeScript(t *testing.T) string {
	t.Helper()
	for _, n := range []string{"tsc.exe", "tsc"} {
		p, _ := filepath.Abs(filepath.Join("..", "..", "web", "node_modules", ".bin", n))
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if os.Getenv("KILD_TEST_TSC") != "" {
		t.Fatal("no tsc: run bun install in web/")
	}
	return ""
}

// typeCheck compiles files in a folder of their own. want is what the compiler must complain about, "" for nothing.
func typeCheck(t *testing.T, tsc string, files map[string][]byte, want string) {
	t.Helper()
	dir := t.TempDir()
	for n, b := range files {
		if err := writeFileAtomic(filepath.Join(dir, n), b); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), []byte(ts.TSConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), tsc, "-p", dir, "--types", "")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	switch {
	case want == "" && err != nil:
		t.Errorf("tsc: %v\n%.4000s", err, out)
	case want != "" && (err == nil || !bytes.Contains(out, []byte(want))):
		t.Errorf("tsc did not say %q: %.4000s", want, out)
	}
}

// TestTypeCheck compiles the types of a real server with every example, a pulled file and the starter, and sees that
// a wrong value is marked.
func TestTypeCheck(t *testing.T) {
	tsc := typeScript(t)
	if tsc == "" {
		t.Skip("web/ has no dependencies installed (KILD_TEST_TSC=1 makes this a failure)")
	}
	iacServer(t)
	c, err := newClient(iacCmd(""), true)
	if err != nil {
		t.Fatal(err)
	}
	in, err := fetchTypes(t.Context(), c, "")
	if err != nil {
		t.Fatal(err)
	}
	gen, _ := ts.Generate(*in)
	files := map[string][]byte{ts.GenFile: gen, "starter.ts": ts.Starter("shop", []string{"production"})}
	for _, ex := range []string{"web-db", "monorepo", "cron-worker", "multi-env"} {
		src, err := os.ReadFile(filepath.Join("..", "..", "examples", "typescript", ex, linkDir, "project.ts"))
		if err != nil {
			t.Fatal(err)
		}
		files[ex+".ts"] = src
		yaml, err := os.ReadFile(filepath.Join("..", "..", "examples", ex, linkDir, "project.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := iac.Parse(yaml)
		if err != nil {
			t.Fatal(err)
		}
		if files[ex+"-pulled.ts"], err = ts.Render(p); err != nil {
			t.Fatal(err)
		}
	}
	typeCheck(t, tsc, files, "")
	bad := map[string]string{
		"replicas is a number": oneService(`config: { replicas: "two" }`),
		"an unknown setting":   oneService(`config: { replica: 2 }`),
		"an unknown field":     oneService(`replicas: 2`),
	}
	want := map[string]string{"replicas is a number": "not assignable to type 'number'", "an unknown setting": "'replica'", "an unknown field": "'replicas'"}
	for name, src := range bad {
		t.Run(name, func(t *testing.T) {
			typeCheck(t, tsc, map[string][]byte{ts.GenFile: gen, "project.ts": []byte(src)}, want[name])
		})
	}
}
