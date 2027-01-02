package templates_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/oxums/kild/core/templates"
	"github.com/oxums/kild/core/webhooks/outbound"
)

// TestWorkflowsTemplate: the starters of workflows turn them on and mount today's SDK. Its copies are
// written again with KILD_UPDATE_TEMPLATE=1.
func TestWorkflowsTemplate(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	for name, x := range map[string]struct {
		sdk, mounted string
		files        int
	}{
		"workflows":        {"ts/src/index.ts", "/app/kild-workflows.ts", 2},
		"workflows-python": {"python/kild_workflows/__init__.py", "/app/kild_workflows.py", 2},
		"workflows-go":     {"go/workflow.go", "/app/workflow/workflow.go", 3},
	} {
		t.Run(name, func(t *testing.T) {
			file := "../../templates/" + name + ".yaml"
			sdk := read("../../sdk/workflows/" + x.sdk)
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
			tp, err := templates.Load([]byte(read(file)), name)
			if err != nil {
				t.Fatal(err)
			}
			p, err := templates.Render(tp, templates.RenderInput{})
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Resources) != 1 || p.Resources[0].Config["workflows"] != true || len(p.Resources[0].Files) != x.files {
				t.Fatalf("%+v", p.Resources)
			}
			for _, f := range p.Resources[0].Files {
				switch {
				case f.Path == x.mounted:
					if f.Content != sdk {
						t.Errorf("the SDK in templates/%s.yaml is an old one: KILD_UPDATE_TEMPLATE=1 go test ./core/templates -run TestWorkflowsTemplate", name)
					}
				case path.Base(f.Path) == "server.ts" && !strings.Contains(f.Content, "`Hello ${name}, "):
					t.Errorf("the app is not as it was written:\n%s", f.Content)
				}
			}
		})
	}
}

// The apps in Python and Go run as they stand there, from their first step to their last one: an SDK that changes must
// not break what people begin with. The one in TypeScript is run by its SDK's test. Needs sh, go and python; CI does it
// in the job workflows. Not on Windows, where the end of sh leaves the app running.
func TestWorkflowsTemplateRuns(t *testing.T) {
	if os.Getenv("KILD_TEST_WORKFLOWS_TEMPLATES") == "" || runtime.GOOS == "windows" {
		t.Skip("KILD_TEST_WORKFLOWS_TEMPLATES=1 starts the apps")
	}
	for _, name := range []string{"workflows-python", "workflows-go"} {
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile("../../templates/" + name + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			tp, err := templates.Load(b, name)
			if err != nil {
				t.Fatal(err)
			}
			p, err := templates.Render(tp, templates.RenderInput{})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			for _, f := range p.Resources[0].Files {
				file := filepath.Join(dir, strings.TrimPrefix(f.Path, "/app/"))
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(f.Content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			at := l.Addr().String()
			_ = l.Close()
			_, port, _ := net.SplitHostPort(at)
			key := outbound.NewSecret()
			app := exec.Command("sh", "-c", fmt.Sprint("exec ", p.Resources[0].Config["startCommand"])) //nolint:gosec // of a template in this repository
			app.Dir, app.Stdout, app.Stderr = dir, os.Stderr, os.Stderr
			app.Env = append(os.Environ(), "PORT="+port, "KILD_WORKFLOW_KEY="+key, "PYTHONDONTWRITEBYTECODE=1")
			if err := app.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = app.Process.Kill(); _ = app.Wait() }()

			for _, ask := range []string{
				`"type":"run","attempt":1`,
				`"type":"step","attempt":2,"step":"send the letter","steps":[{"position":1,"id":"write the letter","kind":"run","state":"done","seq":1,"result":"Hello Ada"},
				 {"position":2,"id":"let the ink dry","kind":"sleep","state":"done","seq":2},{"position":3,"id":"send the letter","kind":"run","state":"open"}]`,
			} {
				body := []byte(`{"protocol":1,"validMs":300000,"timeoutMs":20000,"patienceMs":1000,"beatMs":20000,"maxBytes":1000000,"retries":5,"workflow":"welcome",
					"run":{"id":"run_1","startedAt":"2026-12-28T10:00:00Z"},"event":{"name":"user.created","data":{"name":"Ada"},"at":"2026-12-28T10:00:00Z"},` + ask + `}`)
				var res *http.Response
				for end := time.Now().Add(2 * time.Minute); ; time.Sleep(100 * time.Millisecond) { // go build takes its time
					req, err := http.NewRequest(http.MethodPost, "http://"+at+"/.kild/workflows", bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					if err := outbound.SetHeaders(req.Header, "msg_1", time.Now(), body, key); err != nil {
						t.Fatal(err)
					}
					if res, err = http.DefaultClient.Do(req); err == nil {
						break
					}
					if time.Now().After(end) {
						t.Fatal("the app does not answer: ", err)
					}
				}
				var a struct {
					Steps []struct{ State, Result string }
					Error any
				}
				err := json.NewDecoder(res.Body).Decode(&a)
				_ = res.Body.Close()
				if err != nil || len(a.Steps) != 1 || a.Steps[0].State != "done" || !strings.HasPrefix(a.Steps[0].Result, "Hello Ada") {
					t.Errorf("%s\nstatus %d: %+v %v", ask, res.StatusCode, a, err)
				}
			}
		})
	}
}
