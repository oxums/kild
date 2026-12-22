package source

import (
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

func TestDockerfile(t *testing.T) {
	df := dockerfile(t, sample("python", "main.py", "FROM evil\n", "requirements.txt", "httpx==0.27.0\n"))
	for _, want := range []string{"FROM python:3.13-slim\n", "> '/kild/kild.py'", " files/requirements.txt /app/\n", "-pip,target=/root/.cache/pip pip install -r requirements.txt\n",
		" files/ /app/\n", "ENV KILD_ENTRY='/app/main.py' PORT=8080", "USER 10001:10001\n", `CMD ["python", "/kild/kild.py"]`} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q:\n%s", want, df)
		}
	}
	if !strings.Contains(written(t, df), string(shimPy)) {
		t.Error("the shim does not come out of the Dockerfile as it went in")
	}
}

func TestDockerfilePresets(t *testing.T) {
	for preset, want := range map[string][]string{
		"node": {"FROM node:24-alpine", `CMD ["node", "/kild/shim.mjs"]`, "npm ci --omit=dev"},
		"bun":  {"FROM oven/bun:1-alpine", `CMD ["bun", "/kild/shim.mjs"]`, "bun install --production"},
	} {
		m := &functionv1.Manifest{FunctionId: "f", Preset: preset, Entry: "index.ts", Files: []*functionv1.File{
			{Path: "index.ts", Content: []byte("export default {}")}, {Path: "package.json", Content: []byte("{}")}, {Path: "package-lock.json", Content: []byte("{}")}}}
		df, err := Dockerfile(&Config{}, m, 8080)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(df, w) {
				t.Errorf("%s: Dockerfile lacks %q", preset, w)
			}
		}
	}
}

func TestCheck(t *testing.T) {
	p := planner{cfg: nil}
	bad := &functionv1.Manifest{FunctionId: "f", Preset: "cobol", Entry: "main.cob", Files: []*functionv1.File{{Path: "main.cob", Content: []byte("x")}, {Path: "we\nird.js", Content: []byte{0xff}}}}
	errs := p.Check(bad).D.GetErrors()
	paths := map[string]bool{}
	for _, e := range errs {
		paths[e.Path] = true
	}
	for _, want := range []string{"/preset", "/files/1/path", "/files/1/content"} {
		if !paths[want] {
			t.Errorf("no error at %s (errors %v)", want, errs)
		}
	}
}
