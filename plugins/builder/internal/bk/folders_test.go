package bk

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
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
				Folders: &builderv1.FolderCaches{Url: "http://127.0.0.1:1/", Tools: []string{"npm", "next", "cargo-target", "bun", "cargo"}, Owner: "s", RefreshMs: 1000}}}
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
		if b.keeper(job(edit)) != nil {
			t.Errorf("%s: folders are filled", name)
		}
	}

	k.see([]layers.Record{{Description: `cached mount /root/.npm from exec /bin/sh -c npm ci with id "` + k.ns + `/npm"`, Size: 1 << 20}, {Description: `cached mount /app/.next/cache with id "other/app/.next/cache"`, Size: 1 << 20}})
	npm, next := k.all[0], k.all[1]
	if npm.cold || !next.cold {
		t.Errorf("npm cold %v, next cold %v", npm.cold, next.cold)
	}
	now := time.Now()
	due := func() (out string) {
		for _, f := range k.due(now) {
			out += f.tool.ID + " "
		}
		return out
	}
	if got := due(); got != "" { // the gateway did not answer: nothing is packed for it
		t.Errorf("due without an answer: %s", got)
	}
	npm.asked, next.asked = true, true
	if got := due(); got != "npm next " {
		t.Errorf("due with nothing kept: %s", got)
	}
	old := &folders.Found{Exact: true, Made: now.Add(-time.Hour)}
	npm.found, next.found = old, old
	if got := due(); got != "next " { // a lockfile says what is in npm's
		t.Errorf("due when old: %s", got)
	}
	next.found = &folders.Found{Exact: true, Made: now}
	if got := due(); got != "" {
		t.Errorf("due when new: %s", got)
	}

	npm.found = nil
	k.failed(npm, now)
	if got := due(); got != "" { // or every build packs a folder that is too large
		t.Errorf("due after a failure: %s", got)
	}
	k.j.Req.Folders.MaxBytes++
	if got := due(); got != "npm " {
		t.Errorf("due with another limit: %s", got)
	}
	k.j.Req.Folders.MaxBytes--
	now = now.Add(2 * time.Second)
	next.found.Made = now
	if got := due(); got != "npm " {
		t.Errorf("due a while after a failure: %s", got)
	}

	k.see([]layers.Record{{Description: `cached mount /root/.npm with id "` + k.ns + `/npm"`, Size: 8 << 10}})
	if !npm.cold {
		t.Error("a folder with nothing in it is taken for filled")
	}
}
