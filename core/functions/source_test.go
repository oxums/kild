package functions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestPickEntry(t *testing.T) {
	names := []string{"index.ts", "worker.js"}
	one := []File{{Path: "hello.ts"}}
	two := []File{{Path: "lib.js"}, {Path: "worker.js"}}
	for _, c := range []struct {
		files []File
		want  string
		ok    string
	}{{one, "", "hello.ts"}, {two, "", "worker.js"}, {two, "lib.js", "lib.js"}} {
		if got, err := pickEntry(c.files, c.want, names); err != nil || got != c.ok {
			t.Errorf("pickEntry(%v, %q) = %q, %v; want %q", c.files, c.want, got, err, c.ok)
		}
	}
	if _, err := pickEntry(two, "main.ts", names); err == nil || !strings.Contains(err.Error(), "lib.js, worker.js") {
		t.Errorf("a missing entry should list the files: %v", err)
	}
	if _, err := pickEntry([]File{{Path: "a.js"}, {Path: "b.js"}}, "", names); err == nil {
		t.Error("several files and no entry name: no error")
	}
}

func TestSourceCheckAndPlan(t *testing.T) {
	for _, bad := range []Source{{Kind: "svn", Repo: "a/b"}, {Kind: SourceGit}, {Kind: SourceGit, Repo: "a/b", Path: "../x"}, {Kind: SourceBuild, Repo: "a/b"},
		{Kind: SourceGit, Repo: "a/b", Path: "src/*.ts"}, {Kind: SourceBuild, Repo: "a/b", Path: "dist", Builder: "make"}} {
		sp := Spec{Source: &bad}
		if err := sp.Check(0); err == nil {
			t.Errorf("%+v passed the check", bad)
		}
	}
	res := func(sp Spec) *domain.Resource {
		r := &domain.Resource{Kind: domain.KindFunction}
		if err := Put(r, &sp); err != nil {
			t.Fatal(err)
		}
		return r
	}
	git := Spec{Source: &Source{Kind: SourceGit, Repo: "github.com/acme/fns", Branch: "main", Path: "/workers/hello world.ts"}}
	if err := git.Check(0); err != nil {
		t.Fatal(err)
	}
	p := plan(res(git))
	if p == nil || p.Builder != "dockerfile" || p.Dir != fetchDir || !strings.Contains(p.DockerfileInline, `COPY ["workers/hello world.ts","/kild-function/"]`) {
		t.Fatalf("git plan %+v", p)
	}
	b := plan(res(Spec{Source: &Source{Kind: SourceBuild, Repo: "acme/fns", Path: "dist", Builder: "auto", RootDirectory: "edge"}}))
	if b == nil || b.Builder != "" || b.Dir != "dist" || b.RootDirectory != "edge" || b.DockerfileInline != "" {
		t.Fatalf("build plan %+v", b)
	}
	git.Origin = &Origin{Kind: SourceGit, Repo: "github.com/acme/fns"}
	if plan(res(git)) != nil || plan(res(Spec{})) != nil {
		t.Error("fetched or manual code must not be fetched")
	}
	raw, _ := json.Marshal(git)
	if !strings.Contains(string(raw), `"source":{"kind":"git"`) {
		t.Errorf("spec JSON: %s", raw)
	}
}

func TestBinaryFiles(t *testing.T) {
	wasm := FileOf("add.wasm", []byte{0, 'a', 's', 'm', 1, 0, 0, 0})
	if !wasm.Binary() || wasm.Content != "AGFzbQEAAAA=" {
		t.Fatalf("FileOf(wasm) = %+v: want base64", wasm)
	}
	if f := FileOf("a.ts", []byte("é")); f.Binary() || f.Content != "é" {
		t.Fatalf("FileOf(text) = %+v: want text", f)
	}
	sp := Spec{Entry: "index.ts", Files: []File{{Path: "index.ts", Content: "x"}, wasm}}
	if err := sp.Check(9); err != nil {
		t.Fatalf("1 + 8 decoded bytes within 9: %v", err)
	}
	if err := sp.Check(8); err == nil || !strings.Contains(err.Error(), "functions.files.max_bytes") {
		t.Fatalf("over the limit in decoded bytes: %v", err)
	}
	sp.Entry = "add.wasm"
	if err := sp.Check(0); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("a binary entry: %v", err)
	}
	sp.Entry, sp.Files[1].Content = "index.ts", "not base64!"
	if err := sp.Check(0); err == nil || !strings.Contains(err.Error(), "base64") {
		t.Fatalf("bad base64: %v", err)
	}
}
