package build

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Cases follow https://git-scm.com/docs/gitignore#_pattern_format.
func TestMatch(t *testing.T) {
	cases := []struct {
		pats []string
		file string
		want bool
	}{
		{[]string{"*.md"}, "README.md", true},
		{[]string{"*.md"}, "docs/a/b.md", true},
		{[]string{"/*.md"}, "docs/b.md", false},
		{[]string{"docs/"}, "docs/x.txt", true},
		{[]string{"docs/"}, "docs", false}, // a file named docs is not a directory
		{[]string{"src"}, "src/a/b.go", true},
		{[]string{"src/*.go"}, "src/a/b.go", false},
		{[]string{"src/**/*.go"}, "src/a/b.go", true},
		{[]string{"src/**/*.go"}, "src/b.go", true},
		{[]string{"**/test"}, "a/b/test/x", true},
		{[]string{"a/**"}, "a/b/c", true},
		{[]string{"a/**"}, "b/a/c", false},
		{[]string{"apps/web/**", "!apps/web/**/*.md"}, "apps/web/README.md", false},
		{[]string{"apps/web/**", "!apps/web/**/*.md"}, "apps/web/src/main.ts", true},
		{[]string{"# comment", "", "file?.txt"}, "file1.txt", true},
		{[]string{"file[0-9].txt"}, "filex.txt", false},
		{[]string{`\!important`}, "!important", true},
		{[]string{"*.md"}, `docs\win.md`, true},
	}
	for _, c := range cases {
		if got := Compile(c.pats).Match(c.file); got != c.want {
			t.Errorf("%q ~ %q = %v, want %v", c.pats, c.file, got, c.want)
		}
	}
	if !Compile([]string{"# only", ""}).Empty() {
		t.Error("comments-only list should be empty")
	}
}

func TestSameRepoAndBranch(t *testing.T) {
	for _, a := range []string{"https://github.com/Acme/App.git", "git@github.com:acme/app", "github.com/acme/app/", "acme/app"} {
		if !SameRepo(a, "github.com/acme/app") {
			t.Errorf("%q should equal github.com/acme/app", a)
		}
	}
	if SameRepo("github.com/acme/app", "github.com/acme/app2") {
		t.Error("different repos matched")
	}
	for ref, want := range map[string]string{"refs/heads/feat/x": "feat/x", "refs/tags/v1": "", "main": "main"} {
		if got := BranchOf(ref); got != want {
			t.Errorf("BranchOf(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestDecide(t *testing.T) {
	push := func(mut func(*sourcev1.SourceEvent)) *sourcev1.SourceEvent {
		ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: "github.com/acme/app", Ref: "refs/heads/main", Commit: "0123456789abcdef", Message: "fix things"}
		if mut != nil {
			mut(ev)
		}
		return ev
	}
	base := Target{Repo: "acme/app", AutoDeploy: true}
	markers := []string{"[skip deploy]"}
	cases := []struct {
		name   string
		ev     *sourcev1.SourceEvent
		t      Target
		ch     Changes
		deploy bool
		wait   bool
	}{
		{"default branch", push(nil), base, Changes{All: true}, true, false},
		{"other branch", push(func(e *sourcev1.SourceEvent) { e.Ref = "refs/heads/dev" }), base, Changes{All: true}, false, false},
		{"tag", push(func(e *sourcev1.SourceEvent) { e.Ref = "refs/tags/v1" }), base, Changes{All: true}, false, false},
		{"pinned branch", push(func(e *sourcev1.SourceEvent) { e.Ref = "refs/heads/dev" }), Target{Repo: "acme/app", Branch: "dev", AutoDeploy: true}, Changes{All: true}, true, false},
		{"auto deploy off", push(nil), Target{Repo: "acme/app"}, Changes{All: true}, false, false},
		{"skip marker", push(func(e *sourcev1.SourceEvent) { e.Message = "docs [Skip Deploy]" }), base, Changes{All: true}, false, false},
		{"other repo", push(func(e *sourcev1.SourceEvent) { e.Repository = "github.com/acme/other" }), base, Changes{All: true}, false, false},
		{"not a push", push(func(e *sourcev1.SourceEvent) { e.Type = sourcev1.EventType_EVENT_TYPE_REF_DELETED }), base, Changes{All: true}, false, false},
		{"watch miss", push(nil), Target{Repo: "acme/app", AutoDeploy: true, WatchPaths: []string{"api/**"}}, Changes{Paths: []string{"web/a.ts"}}, false, false},
		{"watch hit", push(nil), Target{Repo: "acme/app", AutoDeploy: true, WatchPaths: []string{"api/**"}}, Changes{Paths: []string{"web/a.ts", "api/b.go"}}, true, false},
		{"watch unknown changes", push(nil), Target{Repo: "acme/app", AutoDeploy: true, WatchPaths: []string{"api/**"}}, Changes{All: true}, true, false},
		{"watch forced push", push(func(e *sourcev1.SourceEvent) { e.Forced = true }), Target{Repo: "acme/app", AutoDeploy: true, WatchPaths: []string{"api/**"}}, Changes{Paths: []string{"web/a.ts"}}, true, false},
		{"wait for CI", push(nil), Target{Repo: "acme/app", AutoDeploy: true, WaitForCI: true}, Changes{All: true}, true, true},
	}
	for _, c := range cases {
		d := Decide(c.ev, c.t, "main", c.ch, markers)
		if d.Deploy != c.deploy || d.Wait != c.wait || d.Reason == "" {
			t.Errorf("%s: got %+v, want deploy=%v wait=%v", c.name, d, c.deploy, c.wait)
		}
	}
}

func TestDecideRootDirectoryFilter(t *testing.T) {
	ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: "acme/mono", Ref: "refs/heads/main", Commit: "abcdef0123"}
	tg := Target{Repo: "github.com/acme/mono", AutoDeploy: true, RootDirectory: "/apps/web/", RootFilter: true}
	for _, c := range []struct {
		name string
		ch   Changes
		tg   func(Target) Target
		want bool
	}{
		{"change under root", Changes{Paths: []string{"apps/web/src/main.ts"}}, nil, true},
		{"change elsewhere", Changes{Paths: []string{"apps/api/main.go", "apps/webby/x"}}, nil, false},
		{"unknown changes", Changes{All: true}, nil, true},
		{"filter off", Changes{Paths: []string{"README.md"}}, func(t Target) Target { t.RootFilter = false; return t }, true},
		{"root is the repo", Changes{Paths: []string{"README.md"}}, func(t Target) Target { t.RootDirectory = "/"; return t }, true},
		{"backslashes", Changes{Paths: []string{"apps/web/a"}}, func(t Target) Target { t.RootDirectory = `apps\web`; return t }, true},
	} {
		x := tg
		if c.tg != nil {
			x = c.tg(x)
		}
		d := Decide(ev, x, "main", c.ch, nil)
		if d.Deploy != c.want {
			t.Errorf("%s: deploy=%v (%s), want %v", c.name, d.Deploy, d.Reason, c.want)
		}
	}
}

func TestTargetOfCIChecks(t *testing.T) {
	r := &domain.Resource{Kind: domain.KindService, Name: "web", Spec: []byte(`{"source":{"repo":"acme/web"},"config":{"waitForCi":true,"ciChecks":"named","ciCheckNames":["test","lint"]}}`)}
	tg, ok := targetOf(r)
	if !ok || !tg.WaitForCI || tg.CIChecks != CINamed || len(tg.CICheckNames) != 2 || !tg.AutoDeploy {
		t.Fatalf("target %+v", tg)
	}
}

func TestPlanOptions(t *testing.T) {
	plan := &builderv1.Plan{Options: map[string]string{"workflow": "build.yml", "artifact": "app-{arch}", "executable": "bin/app"}}
	got := PlanOptions(map[string]string{"workflow": "release.yml", "executable": ""}, plan)
	if got["workflow"] != "release.yml" || got["artifact"] != "app-{arch}" || got["executable"] != "bin/app" {
		t.Fatalf("the service's options must win and proposals fill the rest: %v", got)
	}
	if PlanOptions(nil, nil) != nil {
		t.Fatal("no options should be nil")
	}
}

func TestTargetOfFunctionSource(t *testing.T) {
	git := &domain.Resource{Kind: domain.KindFunction, Name: "fn", Spec: []byte(`{"function":{"source":{"kind":"git","repo":"acme/fns","branch":"prod","path":"workers/hello.ts/"}}}`)}
	tg, ok := targetOf(git)
	if !ok || tg.Repo != "acme/fns" || tg.Branch != "prod" || !tg.AutoDeploy || len(tg.WatchPaths) != 1 || tg.WatchPaths[0] != "/workers/hello.ts" {
		t.Fatalf("git function target %+v", tg)
	}
	ch := Changes{Paths: []string{"README.md"}}
	if d := Decide(&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Ref: "refs/heads/prod", Commit: "abc"}, tg, "main", ch, nil); d.Deploy {
		t.Errorf("a push that does not touch the function's path deployed it: %s", d.Reason)
	}
	off := &domain.Resource{Kind: domain.KindFunction, Spec: []byte(`{"function":{"source":{"kind":"build","repo":"acme/fns","rootDirectory":"edge","autoDeploy":false}}}`)}
	if tg, ok := targetOf(off); !ok || tg.AutoDeploy || tg.RootDirectory != "edge" {
		t.Fatalf("build function target %+v", tg)
	}
	for _, spec := range []string{`{"function":{"source":{"kind":"manual","repo":"acme/fns"}}}`, `{"function":{"files":[]}}`} {
		if _, ok := targetOf(&domain.Resource{Kind: domain.KindFunction, Spec: []byte(spec)}); ok {
			t.Errorf("%s follows a repository", spec)
		}
	}
}
