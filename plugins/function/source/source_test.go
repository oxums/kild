package source

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

func TestDockerfile(t *testing.T) {
	m := &functionv1.Manifest{FunctionId: "res_1", Version: "dep_1", Preset: "python", Entry: "main.py", Files: []*functionv1.File{
		{Path: "main.py", Content: []byte("FROM evil\nRUN rm -rf /\ndef fetch(r, e, c): return 'hi'\n")},
		{Path: "lib/util.py", Content: []byte("x = 1\n")},
		{Path: "requirements.txt", Content: []byte("httpx==0.27.0\n")},
	}}
	df, err := Dockerfile(&Config{}, m, 8080)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FROM python:3.13-slim\n", "'/app/lib'", "> '/app/main.py'", "> '/kild/kild.py'", "RUN pip install --no-cache-dir -r requirements.txt\n",
		"ENV KILD_ENTRY='/app/main.py' PORT=8080", "USER 10001:10001\n", `CMD ["python", "/kild/kild.py"]`} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q:\n%s", want, df)
		}
	}
	// The user's code is base64 inside one RUN: it can never read as an instruction.
	for _, line := range strings.Split(df, "\n") {
		if strings.HasPrefix(line, "FROM evil") || strings.HasPrefix(line, "RUN rm") {
			t.Fatalf("user code leaked into the Dockerfile as an instruction: %q", line)
		}
	}
	b64 := regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)' \| base64 -d > '/app/main.py'`).FindStringSubmatch(df)
	if b64 == nil {
		t.Fatal("main.py is not written from base64")
	}
	if got, _ := base64.StdEncoding.DecodeString(b64[1]); string(got) != string(m.Files[0].Content) {
		t.Errorf("main.py round-trips to %q", got)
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
	bad := &functionv1.Manifest{FunctionId: "f", Preset: "ruby", Entry: "main.rb", Files: []*functionv1.File{{Path: "main.rb", Content: []byte("x")}, {Path: "we ird.js", Content: []byte{0xff}}}}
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
