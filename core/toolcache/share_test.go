package toolcache

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

// The rules of D471, each as somebody who tries to get past it.

func put(t *testing.T, s *Service, token, path, body string) {
	t.Helper()
	w := do(t, s, req{method: "PUT", path: path, token: token, body: body})
	if w.Code >= 300 {
		t.Fatalf("PUT %s: %d %s", path, w.Code, w.Body)
	}
}

func get(t *testing.T, s *Service, token, path string) string {
	t.Helper()
	w := do(t, s, req{method: "GET", path: path, token: token})
	if w.Code == http.StatusNotFound {
		return ""
	}
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	return w.Body.String()
}

func merged(project string, edit func(*Claims)) func(*Claims) {
	return func(c *Claims) {
		c.Project, c.Merged = project, true
		if edit != nil {
			edit(c)
		}
	}
}

func pr(c *Claims) { c.Read, c.Write = []string{"pr-7", ScopeShared}, "pr-7" }

func TestProjectsShare(t *testing.T) {
	s := testService(t, nil, true)
	const k = "/v1/cache/gradle/aa"
	put(t, s, tok(s, merged("p1", nil)), k, "of p1")
	if got := get(t, s, tok(s, merged("p2", nil)), k); got != "of p1" {
		t.Errorf("another project of the workspace: %q", got)
	}
	if got := get(t, s, tok(s, merged("p2", pr)), k); got != "of p1" {
		t.Errorf("a pull request of another project: %q", got)
	}
	if got := get(t, s, tok(s, merged("p2", func(c *Claims) { c.Workspace = "w2" })), k); got != "" {
		t.Errorf("another workspace reads %q", got)
	}
	if got := get(t, s, tok(s, func(c *Claims) { c.Project = "p2" }), k); got != "" {
		t.Errorf("a token without the right reads %q", got)
	}
}

func TestPullRequestNeverWritesTheShared(t *testing.T) {
	s := testService(t, nil, true)
	const k = "/v1/cache/gradle/aa"
	put(t, s, tok(s, merged("p1", pr)), k, "poison")
	for _, p := range []string{"p1", "p2"} {
		if got := get(t, s, tok(s, merged(p, nil)), k); got != "" {
			t.Errorf("a build of %s reads what a pull request wrote: %q", p, got)
		}
	}
	if w := do(t, s, req{method: "PUT", path: k, token: tok(s, merged("p1", pr)), body: "x", hdr: map[string]string{ScopeHeader: ScopeShared}}); w.Code != http.StatusForbidden {
		t.Errorf("a pull request that names the shared scope: %d", w.Code)
	}
	// Its own comes first for itself, and it deletes nothing of the others.
	put(t, s, tok(s, merged("p2", nil)), "/v1/cache/ccache/bb", "good")
	if w := do(t, s, req{method: "DELETE", path: "/v1/cache/ccache/bb", token: tok(s, merged("p1", pr))}); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	if got := get(t, s, tok(s, merged("p1", nil)), "/v1/cache/ccache/bb"); got != "good" {
		t.Errorf("after a pull request's delete: %q", got)
	}
}

func TestSharingOff(t *testing.T) {
	const k = "/v1/cache/gradle/aa"
	for name, ref := range map[string]config.Ref{"server": instance, "workspace": {Scope: config.ScopeWorkspace, ID: "w1"}, "project": {Scope: config.ScopeProject, ID: "p2"}} {
		t.Run(name, func(t *testing.T) {
			s := testService(t, nil, true)
			one, two := tok(s, merged("p1", nil)), tok(s, merged("p2", nil))
			put(t, s, one, k, "before")
			set(t, s, ref, SetShare.Key, false)
			if name != "project" { // nobody below turns it on again
				set(t, s, config.Ref{Scope: config.ScopeProject, ID: "p2"}, SetShare.Key, true)
				set(t, s, config.Ref{Scope: config.ScopeProject, ID: "p1"}, SetShare.Key, true)
			}
			if got := get(t, s, two, k); got != "" { // a token from before the switch as well
				t.Errorf("it reads what the others share: %q", got)
			}
			put(t, s, two, k, "own")
			if got := get(t, s, two, k); got != "own" {
				t.Errorf("its own: %q", got)
			}
			if name == "project" {
				if got := get(t, s, one, k); got != "before" {
					t.Errorf("the others read %q", got)
				}
			}
			set(t, s, ref, SetShare.Key, true) // nothing was deleted
			if got := get(t, s, one, k); got != "before" {
				t.Errorf("on again: %q", got)
			}
		})
	}
}

// A project that lets only protected environments write must not get from another
// project what it does not take from itself.
func TestProtectedProjectReadsProtectedOnly(t *testing.T) {
	s := testService(t, nil, true)
	set(t, s, config.Ref{Scope: config.ScopeProject, ID: "strict"}, SetSharedWrite.Key, "protected")
	strict, open := tok(s, merged("strict", func(c *Claims) { c.Protected = true })), tok(s, merged("open", nil))
	put(t, s, open, "/v1/cache/gradle/aa", "of any environment")
	if got := get(t, s, strict, "/v1/cache/gradle/aa"); got != "" {
		t.Errorf("the strict project reads %q", got)
	}
	put(t, s, strict, "/v1/cache/gradle/bb", "of a protected one")
	if got := get(t, s, open, "/v1/cache/gradle/bb"); got != "of a protected one" {
		t.Errorf("the other project reads %q", got)
	}
}

// What protected projects trust each other with, only their builds of protected
// environments write: no person, and no build from before the setting.
func TestOnlyProtectedBuildsWriteTheProtectedPart(t *testing.T) {
	s := testService(t, nil, true)
	before := tok(s, merged("strict", nil)) // of any environment, or of a person who may write "shared"
	own, _, _ := s.ForBuild(context.Background(), Build{Workspace: "w1", Project: "strict", Service: "s1", Own: "k1", Timeout: time.Hour}, "http://kild.test")
	for _, p := range []string{"strict", "other"} {
		set(t, s, config.Ref{Scope: config.ScopeProject, ID: p}, SetSharedWrite.Key, "protected")
	}
	for _, m := range []string{"PUT", "DELETE"} { // neither the part others read nor the project's own
		for _, token := range []string{before, own["KILD_CACHE_TOKEN"]} {
			w := do(t, s, req{method: m, path: "/v1/cache/ccache/aa", token: token, body: "of who knows"})
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), SetSharedWrite.Key) {
				t.Errorf("%s with a token from before: %d %s", m, w.Code, w.Body)
			}
		}
	}
	other := tok(s, merged("other", func(c *Claims) { c.Protected = true }))
	_, kept, _ := s.ForBuild(context.Background(), Build{Workspace: "w1", Project: "strict", Service: "s1", Protected: true, Timeout: time.Hour}, "")
	put(t, s, kept.Token, "/v1/cache/npm/_folders/npm/amd64/aaaa", "of a protected environment")
	if got := get(t, s, other, "/v1/cache/npm/_folders/npm/amd64/aaaa"); got != "of a protected environment" {
		t.Errorf("another protected project reads %q", got)
	}
}

// Go's build cache is what was built from a project's code.
func TestGoStaysWithTheProject(t *testing.T) {
	s := testService(t, nil, true)
	const k = "/v1/cache/go/aa"
	w := do(t, s, req{method: "PUT", path: k, token: tok(s, merged("p1", nil)), body: "built", hdr: map[string]string{OutputHeader: "ab"}})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body)
	}
	if one, two := get(t, s, tok(s, merged("p1", nil)), k), get(t, s, tok(s, merged("p2", nil)), k); one != "built" || two != "" {
		t.Errorf("its project reads %q, another %q", one, two)
	}
}

func TestSharedIsCountedOnce(t *testing.T) {
	s := testService(t, nil, true)
	set(t, s, instance, SetQuota.Key, 1000)
	set(t, s, instance, SetShareQuota.Key, 10)
	put(t, s, tok(s, merged("p1", nil)), "/v1/cache/gradle/aa", "12345678")
	if w := do(t, s, req{method: "PUT", path: "/v1/cache/gradle/bb", token: tok(s, merged("p2", nil)), body: "12345678"}); w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), SetShareQuota.Key) {
		t.Errorf("past the shared limit: %d %s", w.Code, w.Body)
	}
	put(t, s, tok(s, merged("p2", pr)), "/v1/cache/gradle/bb", "12345678") // its own part has room
	cl, _ := s.Client("bc1")
	size := func(project string) uint64 {
		res, err := cl.BlobStat(context.Background(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: &buildcachev1.BlobKey{WorkspaceId: "w1", ProjectId: project}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Bytes
	}
	one := size(SharedProject) // the entry and what the store writes before it
	if a, b := size("p1"), size("p2"); a != 0 || b != one || one < 8 || one > 1000 {
		t.Errorf("p1 %d, p2 %d, shared %d", a, b, one)
	}
	if _, err := s.Clear(context.Background(), "w1", "p1", "gradle"); err != nil || size(SharedProject) != one {
		t.Errorf("clearing one project's part: %v, shared %d", err, size(SharedProject))
	}
}

func TestStoreOfItsOwnSharesNothing(t *testing.T) {
	s := testService(t, nil, true)
	if !s.Merges(context.Background(), "w1", "p1", "bc1") || s.Merges(context.Background(), "w1", "p1", "bc2") {
		t.Error("a project with another store than its workspace shares")
	}
}

// ---- folders ----

func TestFoldersOfBuilds(t *testing.T) {
	s := testService(t, nil, true)
	ctx := context.Background()
	b := Build{Workspace: "w1", Project: "p1", Environment: "e1", Service: "s1", Deployment: "d1", Timeout: time.Hour}
	vars, kept, _ := s.ForBuild(ctx, b, "http://kild.test")
	if kept == nil || !slices.Contains(kept.Tools, "npm") || !slices.Contains(kept.Tools, "cargo") || slices.Contains(kept.Tools, "turbo") {
		t.Fatalf("folders %v", kept)
	}
	for k, v := range vars {
		if strings.Contains(v, kept.Token) {
			t.Errorf("a step of the build gets the builder's token in %s", k)
		}
	}
	if _, kept, _ := s.ForBuild(ctx, Build{Workspace: "w1", Project: "p1", PR: "7", Fork: true}, "http://kild.test"); kept != nil {
		t.Error("a fork gets cache folders")
	}
	c := folders.Client{Base: kept.Url, Token: kept.Token}
	store := func(c folders.Client, tool, group, key, body string) {
		t.Helper()
		if err := c.Put(ctx, tool, group, key, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c folders.Client, tool, group, key string) (string, bool) {
		t.Helper()
		var w strings.Builder
		f, err := c.Get(ctx, tool, group, key, &w, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return w.String(), f != nil && f.Exact
	}
	if got, _ := read(c, "npm", "npm/amd64", "aaaa"); got != "" {
		t.Errorf("an empty cache: %q", got)
	}
	store(c, "npm", "npm/amd64", "aaaa", "one")
	store(c, "npm", "npm/amd64", "bbbb", "two")
	if got, exact := read(c, "npm", "npm/amd64", "aaaa"); got != "one" || !exact {
		t.Errorf("the exact one: %q %v", got, exact)
	}
	if got, exact := read(c, "npm", "npm/amd64", "cccc"); got != "two" || exact {
		t.Errorf("another lockfile: %q %v", got, exact)
	}
	if got, _ := read(c, "npm", "npm/arm64", "aaaa"); got != "" {
		t.Errorf("another processor: %q", got)
	}
	if f, err := c.Stat(ctx, "npm", "npm/amd64", "cccc"); f != nil || err != nil {
		t.Errorf("stat takes an older one: %v %v", f, err)
	}

	// A pull request of another project: it reads what they share and writes its own.
	_, kept, _ = s.ForBuild(ctx, Build{Workspace: "w1", Project: "p2", Service: "s2", PR: "7", Timeout: time.Hour}, "")
	p2 := folders.Client{Base: kept.Url, Token: kept.Token}
	if got, _ := read(p2, "npm", "npm/amd64", "aaaa"); got != "one" {
		t.Errorf("another project: %q", got)
	}
	store(p2, "npm", "npm/amd64", "dddd", "poison")
	if got, _ := read(c, "npm", "npm/amd64", "dddd"); got != "two" {
		t.Errorf("a build after a pull request reads %q", got)
	}

	// What was built from the code of a project stays with it.
	store(c, "next", "next/amd64/own", "aaaa", "built")
	_, kept, _ = s.ForBuild(ctx, Build{Workspace: "w1", Project: "p2", Service: "s2", Timeout: time.Hour}, "")
	if got, _ := read(folders.Client{Base: kept.Url, Token: kept.Token}, "next", "next/amd64/own", "aaaa"); got != "" {
		t.Errorf("another project reads build output: %q", got)
	}
	if got, _ := read(c, "next", "next/amd64/own", "aaaa"); got != "built" {
		t.Errorf("its own project: %q", got)
	}

	for _, path := range []string{"npm/amd64/latest", "npm/amd64", "npm/amd64/x/y", "evil/amd64/aaaa", "npm/../aaaa"} {
		w := do(t, s, req{method: "PUT", path: "/v1/cache/npm/_folders/" + path, token: kept.Token, body: "x"})
		if w.Code != http.StatusNotFound {
			t.Errorf("PUT %s: %d", path, w.Code)
		}
	}
	if w := do(t, s, req{method: "GET", path: "/v1/cache/npm/aaaa", token: kept.Token}); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "kild cache run npm") {
		t.Errorf("npm has no protocol: %d %s", w.Code, w.Body)
	}
	set(t, s, config.Ref{Scope: config.ScopeProject, ID: "p1"}, "toolcache.npm.enabled", false)
	if _, err := c.Stat(ctx, "npm", "npm/amd64", "aaaa"); err == nil {
		t.Error("the tool is off and its folder is read")
	}
}

// After a clear a service finds no archive of before, what was compiled above all, and
// its next build finds its own. The others go on with what they have (D481).
func TestNoOldArchiveAfterAClear(t *testing.T) {
	s := testService(t, nil, true)
	ctx := context.Background()
	build := func(project, service, key string) folders.Client {
		t.Helper()
		_, kept, notes := s.ForBuild(ctx, Build{Workspace: "w1", Project: project, Environment: "e1", Service: service, Own: key, Timeout: time.Hour}, "")
		if kept == nil {
			t.Fatal(notes)
		}
		return folders.Client{Base: kept.Url, Token: kept.Token}
	}
	// Each asks for another lockfile than the one that was stored, so an older archive counts too.
	finds := func(c folders.Client, whose string) string {
		t.Helper()
		var w strings.Builder
		for _, f := range [][2]string{{"cargo", "target/amd64/" + whose}, {"npm", "npm/amd64"}} {
			if _, err := c.Get(ctx, f[0], f[1], "bbbb", &w, 1<<20); err != nil {
				t.Fatal(err)
			}
			w.WriteString(";")
		}
		return w.String()
	}
	store := func(c folders.Client, whose, what string) {
		t.Helper()
		for _, f := range [][2]string{{"cargo", "target/amd64/" + whose}, {"npm", "npm/amd64"}} {
			if err := c.Put(ctx, f[0], f[1], "aaaa", strings.NewReader(what), int64(len(what))); err != nil {
				t.Fatal(err)
			}
		}
	}
	store(build("p1", "api", ""), "api", "of api")
	store(build("p1", "web", ""), "web", "old")

	if got := finds(build("p1", "web", "k1"), "web"); got != ";;" {
		t.Errorf("the first build after the clear finds %q", got)
	}
	store(build("p1", "web", "k1"), "web", "new")
	if got := finds(build("p1", "web", "k1"), "web"); got != "new;new;" {
		t.Errorf("the second one finds %q", got)
	}
	if got := finds(build("p1", "api", ""), "api"); got != "of api;old;" {
		t.Errorf("another service finds %q", got)
	}
	if got := finds(build("p2", "other", ""), "other"); got != ";old;" {
		t.Errorf("another project finds %q of what they share", got)
	}
	if got := finds(build("p1", "web", "k2"), "web"); got != ";;" {
		t.Errorf("after one more clear it finds %q", got)
	}
}

// An older archive is the project's own first, and one of another project only when it
// is small: nobody is to unpack 2 GiB for what the next five seconds download.
func TestOlderArchives(t *testing.T) {
	s := testService(t, nil, true)
	set(t, s, instance, SetFolderOthers.Key, 10)
	const group = "/v1/cache/npm/_folders/npm/amd64/"
	older := func(project, key string) string {
		t.Helper()
		w := do(t, s, req{method: "GET", path: group + key, token: tok(s, merged(project, nil)), hdr: map[string]string{folders.OlderHeader: "1"}})
		return w.Body.String()
	}
	put(t, s, tok(s, merged("p1", nil)), group+"a1", "small p1")
	put(t, s, tok(s, merged("p2", nil)), group+"b1", "large, of p2")
	if got := older("p1", "a2"); got != "small p1" {
		t.Errorf("p1 begins with %q", got)
	}
	if got := older("p2", "b2"); got != "large, of p2" { // its own, whatever its size
		t.Errorf("p2 begins with %q", got)
	}
	if got := older("p3", "c1"); got != "small p1" { // the newest is too large
		t.Errorf("a new project begins with %q", got)
	}
	if got := older("p3", "b1"); got != "large, of p2" {
		t.Errorf("the archive of the same lockfile: %q", got)
	}
}

// What cannot be told from the project's own, or has it in it, no other project reads.
func TestMixedFoldersStayWithTheProject(t *testing.T) {
	s := testService(t, nil, true)
	for _, path := range []string{"pnpm/_folders/pnpm/amd64/own/a", "cargo/_folders/git/amd64/a", "go/_folders/go-build/amd64/own/a"} {
		if w := do(t, s, req{method: "PUT", path: "/v1/cache/" + path, token: tok(s, merged("p1", nil)), body: "own"}); w.Code != http.StatusCreated {
			t.Fatal(w.Code, w.Body)
		}
		if got := get(t, s, tok(s, merged("p2", nil)), "/v1/cache/"+path); got != "" {
			t.Errorf("%s: another project reads %q", path, got)
		}
		if w := do(t, s, req{method: "GET", path: "/v1/cache/" + path, token: tok(s, merged("p1", nil))}); w.Body.String() != "own" {
			t.Errorf("%s: its own project reads %q", path, w.Body)
		}
	}
}

func TestEveryToolIsWhole(t *testing.T) {
	for _, x := range Tools {
		_, hasFolders := folders.Lookup(x.ID)
		if x.Remote != (adapters[x.ID] != nil) || hasFolders != (len(x.Folders) > 0) || !x.Remote && !hasFolders || x.Group == "" || x.Keeps == "" {
			t.Errorf("%s: remote %v, folders %v, group %q, keeps %q", x.ID, x.Remote, x.Folders, x.Group, x.Keeps)
		}
		st := SetupFor(x.ID, "http://kild.test", "tok", true, "p1")
		if hasFolders && (!strings.HasPrefix(st.Dockerfile, "RUN --mount=type=cache,target=/") || st.Command == "") {
			t.Errorf("%s: %+v", x.ID, st)
		}
		if x.Remote && len(st.Vars)+len(st.Files) == 0 {
			t.Errorf("%s has no settings", x.ID)
		}
	}
	for _, f := range folders.Tools {
		if _, ok := Lookup(f.ID); !ok {
			t.Errorf("%s is in no list", f.ID)
		}
		target := strings.TrimPrefix(strings.Fields(f.Line)[1], "--mount=type=cache,target=")
		if got, _, _ := folders.Find(target, nil); got.ID != f.ID {
			t.Errorf("the line of %s mounts a folder of %q", f.ID, got.ID)
		}
	}
}

func TestLocalPortEnds(t *testing.T) {
	s := testService(t, nil, true)
	at, err := s.Local()
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(at + "npm/_folders/npm/amd64/a")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a token: %d", res.StatusCode)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx)
	if _, err := http.Get(at); err == nil { //nolint:bodyclose // there is none
		t.Error("it still listens")
	}
}

// What projects shared that are all gone is pruned like the rest.
func TestPruneOfAnEmptyWorkspace(t *testing.T) {
	s := testService(t, nil, true)
	put(t, s, tok(s, merged("p1", nil)), "/v1/cache/gradle/aa", "12345678")
	s.o.Projects = func(context.Context) ([][2]string, error) { return [][2]string{{"w1", SharedProject}}, nil }
	set(t, s, instance, SetShareQuota.Key, 10)
	s.pruneAll(context.Background())
	if got := get(t, s, tok(s, merged("p1", nil)), "/v1/cache/gradle/aa"); got != "" {
		t.Errorf("it is still there: %q", got)
	}
}
