package bk

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func TestParseCacheMount(t *testing.T) {
	for v, want := range map[string]CacheMount{
		"type=cache,target=/root/.npm":                            {ID: "/root/.npm", Target: "/root/.npm"},
		"type=cache,id=npm,dst=/root/.npm/,sharing=locked":        {ID: "npm", Target: "/root/.npm", Options: ",sharing=locked"},
		"type=cache,destination=/c,uid=1000,gid=1000,mode=0755":   {ID: "/c", Target: "/c", Options: ",uid=1000,gid=1000,mode=0755"},
		`"type=cache","target=/root/.cargo/registry"`:             {ID: "/root/.cargo/registry", Target: "/root/.cargo/registry"},
		"type=bind,target=/root/.npm":                             {},
		"type=cache":                                              {},
		"type=cache,target=$HOME/.npm":                            {}, // known in the build only
		"type=cache,target=/root/.npm,from=deps":                  {}, // it begins with another stage's files
		"type=cache,target=/root/.npm,id=a b --mount=type=secret": {},
		"type=cache,target=/root/.npm,id=\"x\nRUN\"":              {},
		"type=cache,target=/root/.npm,uid=0 --security=insecure":  {},
		"type=cache,target=/a,uid=1\\":                            {},
		`type=cache,target=/root/.npm,"id=a,from=other"`:          {},
	} {
		got, ok := ParseCacheMount(v)
		if ok != (want.Target != "") || ok && got != want {
			t.Errorf("%s: %+v %v, want %+v", v, got, ok, want)
		}
	}
}

func TestKeeper(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := func(edit func(*Job)) *Job {
		j := &Job{Checkout: &Checkout{Root: dir}, Mounts: []CacheMount{{ID: "npm", Target: "/root/.npm"}, {ID: "/app/.next/cache", Target: "/app/.next/cache"},
			{ID: "/app/target", Target: "/app/target"}, {ID: "x", Target: "/var/cache/apt"}, {ID: "npm", Target: "/root/.npm"}, {ID: "kild-fn-bun", Target: "/root/.bun/install/cache"}, {ID: "kild-wasm-cargo", Target: "/usr/local/cargo/registry"}},
			Req: &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{MountNamespace: "ws/p/s/main"},
				Folders: &builderv1.FolderCaches{Url: "http://127.0.0.1:1/", Tools: []string{"npm", "next", "bun", "cargo"}, Owner: "s", RefreshMs: 1000}}}
		if edit != nil {
			edit(j)
		}
		return j
	}
	b := &Builder{}
	k := b.keeper(job(nil))
	if k == nil || len(k.all) != 2 { // no Cargo.lock: whose target it is nobody knows
		t.Fatalf("%+v", k)
	}
	for name, edit := range map[string]func(*Job){
		"no gateway":         func(j *Job) { j.Req.Folders = nil },
		"no namespace":       func(j *Job) { j.Req.Cache = nil }, // a fork
		"cache is off":       func(j *Job) { j.Req.Cache.Disabled = true },
		"the tool is off":    func(j *Job) { j.Req.Folders.Tools = []string{"cargo"} },
		"nothing is mounted": func(j *Job) { j.Mounts = nil },
	} {
		if k := b.keeper(job(edit)); k != nil && len(k.all) > 0 {
			t.Errorf("%s: folders are filled", name)
		}
	}
	// A build machine hears "disabled" with a key, for agents that know no keys (D481).
	if own := b.keeper(job(func(j *Job) { j.Req.Cache.Disabled, j.Req.Cache.OwnKey = true, "k1" })); own == nil || len(own.all) != 2 || own.ns == k.ns {
		t.Errorf("a service with a key of its own on a build machine: %+v", own)
	}

	k.see([]layers.Record{{Description: `cached mount /root/.npm from exec /bin/sh -c npm ci with id "` + k.ns + `/npm"`, Size: 1 << 20}, {Description: `cached mount /app/.next/cache with id "other/app/.next/cache"`, Size: 1 << 20}})
	npm, next := k.all[0], k.all[1]
	if npm.cold || !next.cold {
		t.Errorf("npm cold %v, next cold %v", npm.cold, next.cold)
	}
	// The gateway: what it has, by its path, and whether it answers at all.
	have, asked, down := map[string]time.Time{}, 0, false
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		made, ok := have[strings.Split(r.URL.Path, "/")[1]]
		switch {
		case down:
			w.WriteHeader(http.StatusServiceUnavailable)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Header().Set(folders.KeyHeader, path.Base(r.URL.Path))
			w.Header().Set("Last-Modified", made.UTC().Format(http.TimeFormat))
		}
	}))
	t.Cleanup(gw.Close)
	k.client.Base = gw.URL + "/"
	now := time.Now()
	due := func() (out string) {
		for _, f := range k.all {
			if yes, _ := k.due(t.Context(), f, now); yes {
				out += f.tool.ID + " "
			}
		}
		return out
	}
	down = true
	if got := due(); got != "" { // nothing is packed for a store that does not answer
		t.Errorf("due without an answer: %s", got)
	}
	down = false
	if got := due(); got != "npm next " { // and it was no failure of the folders
		t.Errorf("due with nothing kept: %s", got)
	}
	have["npm"], have["next"] = now.Add(-time.Hour), now.Add(-time.Hour)
	if got := due(); got != "next " { // a lockfile says what is in npm's
		t.Errorf("due when old: %s", got)
	}
	have["next"] = now
	if got := due(); got != "" {
		t.Errorf("due when new: %s", got)
	}
	npm.damaged = true
	if got := due(); got != "npm " {
		t.Errorf("due when what is kept is damaged: %s", got)
	}
	npm.damaged = false
	npm.filled, asked = true, 0
	if due(); asked != 1 { // only for next
		t.Errorf("asked %d times", asked)
	}
	npm.filled = false

	delete(have, "npm")
	k.failed(npm, now)
	if got := due(); got != "" { // or every build packs a folder that is too large
		t.Errorf("due after it was too large: %s", got)
	}
	k.j.Req.Folders.MaxBytes++
	if got := due(); got != "npm " {
		t.Errorf("due with another limit: %s", got)
	}
	k.j.Req.Folders.MaxBytes--
	now = now.Add(2 * time.Second)
	have["next"] = now.Add(time.Second)
	if got := due(); got != "npm " {
		t.Errorf("due a while after it was too large: %s", got)
	}

	k.see([]layers.Record{{Description: `cached mount /root/.npm with id "` + k.ns + `/npm"`, Size: 8 << 10}})
	if !npm.cold {
		t.Error("a folder with nothing in it is taken for filled")
	}
}

// A folder of Mix has an archive only when nothing of another lockfile was ever in it.
func TestPureFolders(t *testing.T) {
	b := &Builder{}
	build := func(lock string, cold bool) *keeper {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "mix.lock"), []byte(`%{`+"\n"+`  "jason": {:hex, :jason, "`+lock+`", "b9", [:mix], [], "hexpm", "c5"},`+"\n}"), 0o600); err != nil {
			t.Fatal(err)
		}
		k := b.keeper(&Job{Checkout: &Checkout{Root: dir}, Mounts: []CacheMount{{ID: "/app/_build", Target: "/app/_build"}, {ID: "/app/deps", Target: "/app/deps"}, {ID: "/other/deps", Target: "/other/deps"}},
			Req: &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{MountNamespace: "ws/p/s/main"}, Folders: &builderv1.FolderCaches{Url: "http://127.0.0.1:1/", Tools: []string{"hex"}, Owner: "s"}}})
		if k == nil || len(k.all) != 2 { // /other/deps has no _build next to it
			t.Fatalf("%+v", k)
		}
		for _, f := range k.all {
			f.cold = cold
		}
		k.began()
		return k
	}
	ends := func(k *keeper) bool {
		defer k.ended()
		return k.pure(k.all[0]) && k.pure(k.all[1])
	}
	for _, c := range []struct {
		lock       string
		cold, pure bool
	}{{"1.0.0", false, false}, {"1.0.0", true, true}, {"1.0.0", false, true}, {"1.1.0", false, false}, {"1.0.0", false, false}, {"1.1.0", true, true}} {
		if got := ends(build(c.lock, c.cold)); got != c.pure {
			t.Errorf("%+v: %v", c, got)
		}
	}
	one, two := build("2.0.0", true), build("2.1.0", true) // at once, in the same empty folder
	if ends(one) || ends(two) {
		t.Error("what two builds wrote at once is kept")
	}
}

// Cargo does not see that a C library is another one, so what was compiled in one image
// is never stored as another's. A lockfile that changed is no such thing: it looks at that.
func TestPureCargo(t *testing.T) {
	b := &Builder{}
	for _, c := range []struct {
		recipe, lock string
		cold, pure   bool
	}{{"FROM rust:1-bookworm", "1", true, true}, {"FROM rust:1-bookworm", "2", false, true}, {"FROM rust:1-trixie", "2", false, false}, {"FROM rust:1-bookworm", "2", false, false}, {"FROM rust:1-trixie", "2", true, true}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte("[[package]]\nname = \"a\"\nversion = \""+c.lock+"\"\nsource = \"registry+x\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		k := b.keeper(&Job{Recipe: c.recipe, Checkout: &Checkout{Root: dir}, Mounts: []CacheMount{{ID: "/app/target", Target: "/app/target"}},
			Req: &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{MountNamespace: "ws/p/s/main"}, Folders: &builderv1.FolderCaches{Url: "http://127.0.0.1:1/", Tools: []string{"cargo"}, Owner: "s"}}})
		k.all[0].cold = c.cold
		k.began()
		if got := k.pure(k.all[0]); got != c.pure {
			t.Errorf("%+v: %v", c, got)
		}
		k.ended()
	}
}

// A build whose folders are not kept can still write into one that another build keeps.
func TestSkippedBuildsCount(t *testing.T) {
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte("[[package]]\nname = \"a\"\nversion = \"1\"\nsource = \"registry+x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	build := func(tools ...string) *keeper {
		return b.keeper(&Job{Recipe: "FROM rust", Checkout: &Checkout{Root: dir}, Mounts: []CacheMount{{ID: "/app/target", Target: "/app/target"}},
			Req: &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{MountNamespace: "ws/p/s/main"}, Folders: &builderv1.FolderCaches{Url: "http://127.0.0.1:1/", Tools: tools, Owner: "s"}}})
	}
	one := build("cargo")
	one.all[0].cold = true
	one.began()
	one.ended()
	if !one.pure(one.all[0]) {
		t.Fatal("it was empty for this one")
	}
	off := build() // the tool is turned off
	off.fill(t.Context(), func(*builderv1.BuildResponse) { t.Error("a step for nothing") })
	off.keep(t.Context(), func(*builderv1.BuildResponse) { t.Error("a step for nothing") })
	off.heal(t.Context(), func(*builderv1.BuildResponse) { t.Error("a step for nothing") })
	off.ended()
	if one.pure(one.all[0]) {
		t.Error("the folder is stored with what the other build wrote")
	}
}

// Storing folders never takes the time in which a finished build is handed over.
func TestKeepLeavesTheBuildItsTime(t *testing.T) {
	var asked atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { asked.Add(1); <-r.Context().Done() }))
	t.Cleanup(gw.Close)
	for left, want := range map[time.Duration]int32{time.Second: 0, 3 * time.Second: 1} {
		asked.Store(0)
		ctx, cancel := context.WithTimeout(t.Context(), left)
		k := &keeper{b: &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}}, client: folders.Client{Base: gw.URL + "/"}, j: &Job{Req: &builderv1.BuildRequest{Folders: &builderv1.FolderCaches{SaveMs: 60_000}}}, all: []*keptFolder{{key: "a"}}}
		k.keep(ctx, func(*builderv1.BuildResponse) {})
		if asked.Load() != want || ctx.Err() != nil {
			t.Errorf("with %s left it asked %d times, and then there was %v", left, asked.Load(), ctx.Err())
		}
		cancel()
	}
}

func TestLateNamesTheSetting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	if got := late(ctx, errors.New("signal: killed"), 60_000, "toolcache.folders.keep_timeout").Error(); !strings.Contains(got, "1m0s") || !strings.Contains(got, "toolcache.folders.keep_timeout") || strings.Contains(got, "killed") {
		t.Error(got)
	}
	if got := late(t.Context(), errors.New("no space left"), 60_000, "x").Error(); got != "no space left" {
		t.Error(got)
	}
}
