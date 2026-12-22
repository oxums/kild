package parity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The project file in TypeScript (docs/33 "iacts", D352) through the real CLI:
// pulled with its types, planned clean, edited as a program, applied, and a
// saved plan applied where no JavaScript runtime is.
func TestIacTypeScript(t *testing.T) {
	c := item(t, "iac.typescript")
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("needs Node.js 22.18 or newer (mise install)")
	}
	p, k, web, _ := opsIacProject(t, c)
	if err := os.Remove(k.file()); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(k.dir, ".kild", "project.ts")
	k.must(t, 0, "pull", "--ts", "--project", p.ID)
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	first := string(raw)
	for _, want := range []string{`from "./kild.gen.ts"`, `service("web"`, `GREETING: "hello"`} {
		if !strings.Contains(first, want) {
			t.Errorf("the pulled file lacks %q:\n%s", want, first)
		}
	}
	for _, n := range []string{"kild.gen.ts", "tsconfig.json", "package.json"} {
		if _, err := os.Stat(filepath.Join(k.dir, ".kild", n)); err != nil {
			t.Error(err)
		}
	}
	if out := k.must(t, 0, "plan"); !strings.Contains(out, "No changes") {
		t.Errorf("plan right after pull should report no changes:\n%s", out)
	}
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("console.log('from the file');\n" + strings.Replace(first, `"hello"`, `["bon", "jour"].join("")`, 1))
	if out := k.must(t, 2, "plan", "--out", "plan.json"); !strings.Contains(out, "from the file") {
		t.Errorf("what the file prints is not shown:\n%s", out)
	}
	if out, code := k.run(t, "pull"); code == 0 || !strings.Contains(out, "by hand") {
		t.Errorf("pull over a hand-written file: exit %d\n%s", code, out)
	}
	t.Setenv("KILD_IAC_TS_RUNTIME", filepath.Join(k.dir, "gone", "node"))
	if out, code := k.run(t, "plan"); code != 1 || !strings.Contains(out, "22.18") {
		t.Errorf("without a runtime: exit %d\n%s", code, out)
	}
	k.must(t, 0, "apply", "plan.json", "--yes")
	if got, _ := p.resolved(t, web); got["GREETING"].Value != "bonjour" {
		t.Errorf("GREETING is %q after the apply", got["GREETING"].Value)
	}
}
