package folders

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

var lim = Limits{Bytes: 1 << 20, Files: 1000}

// npmEntry is a line of npm's index. sum is the hex of the content's hash.
func npmEntry(key, sum, kind string) string {
	b, _ := hex.DecodeString(sum)
	return "\n0a1b\t" + `{"key":"` + key + `","integrity":"sha512-` + base64.StdEncoding.EncodeToString(b) + `","size":1,"metadata":{"resHeaders":{"content-type":"` + kind + `"}}}`
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	out := []string{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// Every tool: what it needs again comes back, and the login files that lie next to
// it never leave (the brief of D470).
func TestTableRoundTrip(t *testing.T) {
	secret := "SECRET-" + "TOKEN"
	for _, c := range []struct {
		target   string // where a Dockerfile or Railpack mounts it
		tool, id string
		keep     []string
		out      []string
		want     []string // what the lockfiles name
	}{
		{"/root/.npm", "npm", "npm", []string{"_cacache/content-v2/sha512/01/02/03", "_cacache/index-v5/aa"}, []string{"_logs/debug.log", ".npmrc", "_cacache/tmp/x", "_cacache/content-v2/sha512/ff/ff/ff"}, nil},
		{"/opt/pnpm/store", "pnpm", "pnpm", []string{"v10/files/00/aa"}, []string{".npmrc", "v10/projects/x"}, nil},
		{"/usr/local/share/.cache/yarn", "yarn", "yarn", []string{"v6/npm-a/node_modules/a/.yarn-metadata.json", "v6/npm-a/node_modules/a/package.json"}, []string{".yarnrc"}, nil},
		{"/app/.yarn/cache", "yarn", "yarn-berry", []string{"a-npm-1.0.0-0123456789-8.zip", "@s-b-npm-2.0.0-rc.1-0123456789-abcdef0123.zip"}, []string{".yarnrc.yml", "own-file-0123456789-abcdef0123.zip", "a-patch-0123456789-8.zip", "own-https-0123456789-8.zip"}, nil},
		{"/root/.bun/install/cache", "bun", "bun", []string{"left-pad@1.0.0@@@1/index.js", "@s/b@2.0.0-rc.1@@@1/links/@t@/x.git/a.js", "0a1b.npm"}, []string{"0a1b.git/config", "@GH@own-lib-0a1b@@@1/index.js", "@T@0a1b@@@1/index.js", "@t@/0a.pile", "left-pad@1.0.0@@@1_patch_hash=0a/index.js", "@s/b@1.0.0_patch_hash=0a/index.js", "links/own@1.0.0/index.js"}, nil},
		{"/deno-dir", "deno", "deno", []string{"npm/registry.npmjs.org/a/1/x.js", "remote/https/deno.land/aa"}, []string{"gen/file/app/main.js", "location_data/x"}, nil},
		{"/app/.next/cache", "next", "next", []string{"webpack/client/0.pack", "swc/x"}, nil, nil},
		{"node_modules/.cache", "webpack", "webpack", []string{"default-development/0.pack", "babel-loader/x.json"}, nil, nil},
		{"/root/.cargo/registry", "cargo", "registry", []string{"index/index.crates.io-1/.cache/se/rd/serde", "cache/index.crates.io-1/serde-1.crate"}, []string{"credentials.toml", "src/index.crates.io-1/serde-1/lib.rs", "index/own-1/.git/FETCH_HEAD", "cache/-0a1b/own-1.crate"}, nil},
		{"/usr/local/cargo/git", "cargo", "git", []string{"db/dep-1/HEAD"}, []string{"db/dep-1/FETCH_HEAD", "credentials.toml"}, nil},
		{"/opt/uv-cache", "uv", "uv", []string{"wheels-v8/pypi/a/a.http"}, []string{"sdists-v11/pypi/b/1/r/b-1-cp312-cp312-linux_x86_64.whl", "archive-v0/own/a.py", "wheels-v8/url/x/a.http", "wheels-v8/index/folder/a/a.rev", "sdists-v11/path/private/x", "git-v2/db/x/FETCH_HEAD", "environments-v2/x"}, nil},
		{"/opt/pip-cache", "pip", "pip", []string{"http-v2/a/b/x", "http-v2/a/b/x.body"}, []string{"pip.conf", "wheels/aa/own.whl", "http-v2/a/c/own", "http-v2/a/c/own.body"}, nil},
		{"/root/.cache/pypoetry", "poetry", "poetry", []string{"artifacts/aa/x.whl", "cache/repositories/PyPI/_http/x"}, []string{"auth.toml", "virtualenvs/app/bin/python", "artifacts/bb/own.whl"}, []string{"x.whl " + sha(`cc=4,{"headers":{"X-PyPI-Last-Serial":"1"}}`), "x.whl " + sha("kept")}},
		{"/root/.gradle", "gradle", "gradle", []string{"caches/modules-2/files-2.1/a/a.jar", "wrapper/dists/gradle-8.5-bin/5t9huq95ubn472n8rpzujfbqh/x"}, []string{"gradle.properties", "init.d/evil.gradle", "caches/modules-2/modules-2.lock"}, nil},
		{"/root/.gradle/caches", "gradle", "gradle-caches", []string{"modules-2/files-2.1/a/a.jar"}, []string{"build-cache-1/x"}, nil},
		{"/root/.m2/repository", "maven", "maven", []string{"org/a/1/a-1.jar", "org/a/1/_remote.repositories"}, []string{"org/a/maven-metadata-local.xml", "own/b/1/b-1.pom"}, nil},
		{"/root/.m2", "maven", "maven-home", []string{"repository/org/a/1/a-1.jar", "repository/org/a/1/_remote.repositories"}, []string{"settings.xml", "settings-security.xml"}, nil},
		{"/root/.cache/coursier", "sbt", "coursier", []string{"v1/https/repo1.maven.org/a.jar"}, []string{"arc/x", "v1/https/user%40repo.example.com/a.jar"}, nil},
		{"/root/.ivy2", "sbt", "ivy", []string{"cache/org/a.jar"}, []string{".credentials", "local/own/a.jar"}, nil},
		{"/go/pkg/mod", "go", "mod", []string{"cache/download/golang.org/x/@v/v1.zip"}, []string{"cache/vcs/aa/config", "golang.org/x@v1/x.go"}, nil},
		{"/root/.cache/go-build", "go", "go-build", []string{"00/aa-a"}, nil, nil},
		{"/root/.nuget/packages", "nuget", "nuget", []string{"newtonsoft.json/13/.nupkg.metadata", "newtonsoft.json/13/x.nupkg"}, nil, nil},
		{"/tmp/cache", "composer", "composer", []string{"files/a/b/0a.zip", "repo/https---repo.packagist.org/p.json"}, []string{"auth.json", "vcs/x/config", "files/a/b/0b.zip", "files/own/b/0a.zip", "repo/github.com/own/b/x"}, []string{"a/b/0a"}},
		{"/usr/local/bundle/cache", "bundler", "gem-home", []string{"rack-3.gem"}, []string{"config", "own-1.gem"}, []string{"rack-3.gem"}},
		{"/root/.bundle/cache", "bundler", "gems", []string{"gems/rubygems.org.443.x/rack-3.gem"}, []string{"config", "gems/gem.example.com.TOKEN.443.x/own-1.gem"}, nil},
		{"/root/.hex", "hex", "hex", []string{"packages/hexpm/jason-1.tar"}, []string{"hex.config"}, nil},
		{"/root/.hex/packages", "hex", "hex-packages", []string{"hexpm/jason-1.tar"}, nil, nil},
		{"/root/.cache/rebar3", "rebar3", "rebar3", []string{"hex/hexpm/packages/cowboy-2.tar"}, []string{"plugins/x/ebin/x.beam"}, nil},
		{"/root/.pub-cache", "dart", "pub", []string{"hosted/pub.dev/a-1/lib/a.dart"}, []string{"credentials.json", "pub-credentials.json"}, nil},
	} {
		t.Run(c.tool+"/"+c.id, func(t *testing.T) {
			tool, f, ok := Find(c.target, nil)
			if !ok || tool.ID != c.tool || f.ID != c.id {
				t.Fatalf("Find(%s) = %s/%s %v", c.target, tool.ID, f.ID, ok)
			}
			from, to := t.TempDir(), t.TempDir()
			all := map[string]string{}
			for _, k := range c.keep {
				all[k] = "kept"
				switch path.Base(k) {
				case "_remote.repositories":
					all[k] = "a-1.jar>central="
				case ".yarn-metadata.json":
					all[k] = `{"remote":{"type":"tarball","reference":"https://registry.yarnpkg.com/a/-/a-1.0.0.tgz"}}`
				case ".nupkg.metadata":
					all[k] = `{"source":"https://api.nuget.org/v3/index.json"}`
				case "x":
					all[k] = `cc=4,{"headers":{"X-PyPI-Last-Serial":"1"}}`
				case "aa":
					all[k] = npmEntry("make-fetch-happen:request-cache:https://registry.npmjs.org/a", "010203", "application/vnd.npm.install-v1+json")
				}
			}
			for _, k := range c.out {
				all[k] = secret
			}
			write(t, from, all)
			var b bytes.Buffer
			if _, err := Pack(&b, from, c.target, f, c.want, lim); err != nil {
				t.Fatal(err)
			}
			if _, err := Unpack(bytes.NewReader(b.Bytes()), to, f, lim, false); err != nil {
				t.Fatal(err)
			}
			want := slices.Sorted(slices.Values(c.keep))
			if got := files(t, to); !slices.Equal(got, want) {
				t.Fatalf("came back: %v, want %v", got, want)
			}
		})
	}
	for _, target := range []string{"/root/.cache", "/app/dist", "/root/.config", "/root/.cargo", "/var/cache/apt"} {
		if tool, _, ok := Find(target, nil); ok {
			t.Errorf("%s is taken for %s", target, tool.ID)
		}
	}
}

// The files a tool writes about its downloads can have a login in them: a header it
// sent, or an address (each seen with the real tool and a private registry, or read in
// its source). They stay out, and what is in a package never does.
func TestLoginsStayOut(t *testing.T) {
	long := strings.Repeat("a package ", 20_000) // before pip 23.3 the headers come after the body
	address := "https://me:" + "s3cret@registry.example.com/a.tgz"
	example := "see " + address
	for _, c := range []struct {
		target      string
		login, good map[string]string
		want        []string
	}{
		{"/root/.npm", map[string]string{"_cacache/index-v5/a": npmEntry("make-fetch-happen:request-cache:https://a", "0a0b0c", "application/json") + `{"authorization":"Bearer x"}`, "_cacache/content-v2/sha512/0a/0b/0c": "private", "_cacache/index-v5/b": npmEntry("make-fetch-happen:request-cache:"+address, "0a0b0d", "application/json")},
			map[string]string{"_cacache/index-v5/c": npmEntry("make-fetch-happen:request-cache:https://registry.npmjs.org/@scope/a", "010203", "application/json"), "_cacache/content-v2/sha512/01/02/03": example}, nil},
		{"/usr/local/share/.cache/yarn", map[string]string{"v6/a/node_modules/a/.yarn-metadata.json": `{"remote":{"type":"tarball","reference":"https://a/a/-/a-1.0.0.tgz","resolved":"` + address + `"}}`},
			map[string]string{"v6/a/node_modules/a/README.md": example, "v6/b/node_modules/b/.yarn-metadata.json": `{"repository":"git+ssh://git@github.com/a/b.git","remote":{"type":"tarball","reference":"https://a/b/-/b-1.0.0.tgz"}}`}, nil},
		{"/root/.cache/uv", map[string]string{"simple-v16/index/a/b.rkyv": "\x00authorization\x00Basic eDp5", "wheels-v5/index/a/b.http": "\x93" + address},
			map[string]string{"simple-v16/pypi/c.rkyv": "\x00accept", "wheels-v5/pypi/a/utils.py": example}, nil},
		{"/root/.cache/pip", map[string]string{"http/a": long + "X-PyPI-Last-Serial\xa4vary\x81\xadAuthorization\xa9Basic eDp5", "http-v2/b": "x-pypi-last-serial" + strings.Repeat("x", 64<<10-25) + address},
			map[string]string{"http-v2/c": "cc=4,\x82x-pypi-file-version", "http-v2/c.body": long}, nil},
		{"/root/.cache/pypoetry", map[string]string{"cache/repositories/own/_http/a": long + "Authorization: Basic eDp5"}, map[string]string{"artifacts/a/b.whl": "PK"}, []string{"b.whl " + sha("PK")}},
		{"/root/.nuget/packages", map[string]string{"a/1/.nupkg.metadata": `{"source":"` + address + `"}`}, map[string]string{"a/1/a.nupkg": "PK", "b/1/.nupkg.metadata": `{"source":"https://api.nuget.org/v3/index.json"}`}, nil},
		{"/root/.m2/repository", map[string]string{"a/b/1/b-1.jar.lastUpdated": strings.ReplaceAll(address, ":", `\:`) + " " + address}, map[string]string{"a/b/1/b-1.pom": example, "a/b/1/_remote.repositories": "b-1.pom>central="}, nil},
		{"/tmp/cache", map[string]string{"repo/https---x/p.json": `{"url":"` + strings.ReplaceAll(address, "/", `\/`) + `"}`}, map[string]string{"files/a/b/0c.zip": "PK"}, []string{"a/b/0c"}},
	} {
		tool, f, _ := Find(c.target, nil)
		from, to := t.TempDir(), t.TempDir()
		write(t, from, c.login)
		write(t, from, c.good)
		var b bytes.Buffer
		if _, err := Pack(&b, from, c.target, f, c.want, lim); err != nil {
			t.Fatal(tool.ID, err)
		}
		if _, err := Unpack(&b, to, f, lim, false); err != nil {
			t.Fatal(tool.ID, err)
		}
		if got, want := files(t, to), slices.Sorted(maps.Keys(c.good)); !slices.Equal(got, want) {
			t.Errorf("%s: %v came back, want %v", tool.ID, got, want)
		}
	}
}

// What this machine made and did not fetch: another project would get it under the
// same name.
func TestOwnPackagesStayOut(t *testing.T) {
	for target, all := range map[string]map[string]string{
		"/root/.m2/repository": {"com/own/lib/1/lib-1.jar": "own", "com/own/lib/1/_remote.repositories": "#NOTE\nlib-1.jar>=\n", "com/own/gradle/1/gradle-1.pom": "own",
			"org/a/1/a-1.jar": "good", "org/a/1/_remote.repositories": "#NOTE\na-1.jar>central=\n"},
		"/root/.nuget/packages": {"own/1/own.nupkg": "own", "own/1/.nupkg.metadata": `{"source":"/src/packages"}`, "a/1/a.nupkg": "good", "a/1/.nupkg.metadata": `{"source":"https://api.nuget.org/v3/index.json"}`},
	} {
		_, f, _ := Find(target, nil)
		from, to := t.TempDir(), t.TempDir()
		write(t, from, all)
		var b bytes.Buffer
		if _, err := Pack(&b, from, target, f, nil, lim); err != nil {
			t.Fatal(err)
		}
		if _, err := Unpack(&b, to, f, lim, false); err != nil {
			t.Fatal(err)
		}
		if got := files(t, to); len(got) != 2 || strings.Contains(strings.Join(got, " "), "own") {
			t.Errorf("%s: %v came back", target, got)
		}
	}
}

// A small archive with long names must not fill the memory.
func TestNamesAreCounted(t *testing.T) {
	var es []entry
	for i := range 400 {
		es = append(es, entry{tar.Header{Name: fmt.Sprintf("l%d", i), Linkname: strings.Repeat("a/", 2000) + "a", Typeflag: tar.TypeSymlink}, ""})
	}
	if _, err := Unpack(archive(t, es...), t.TempDir(), Folder{}, Limits{Bytes: 1 << 20, Files: 500}, false); !errors.Is(err, ErrTooBig) {
		t.Error(err)
	}
	deep := entry{tar.Header{Name: strings.Repeat("d/", 60) + "f", Typeflag: tar.TypeReg}, "x"} // directories without a header count
	if _, err := Unpack(archive(t, deep), t.TempDir(), Folder{}, Limits{Bytes: 1 << 20, Files: 50}, false); !errors.Is(err, ErrTooBig) {
		t.Error(err)
	}
}

// On a disk that takes d/A and d/a for one folder, a link in it would lead out through
// the other name. Map order decides which comes first, so it is tried often.
func TestLinkBelowLinkOfAnotherCase(t *testing.T) {
	for range 20 {
		dir := filepath.Join(t.TempDir(), "x", "y")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Unpack(archive(t, entry{tar.Header{Name: "t/f", Typeflag: tar.TypeReg}, "x"}, entry{tar.Header{Name: "d/A", Linkname: "../t", Typeflag: tar.TypeSymlink}, ""},
			entry{tar.Header{Name: "d/a/x", Linkname: "../../y", Typeflag: tar.TypeSymlink}, ""}), dir, Folder{}, lim, false)
		if to, lerr := os.Readlink(filepath.Join(dir, "t", "x")); lerr == nil {
			t.Fatalf("a link to %s in t (%v)", to, err)
		}
	}
}

func TestInside(t *testing.T) {
	for _, c := range [][3]string{ // link, where it leads, what is written
		{"wheels/a/x", "/opt/uv/archive/1", "../../archive/1"},
		{"a", "b/c", "b/c"},
		{"d/a", "../b", "../b"},
		{"a", "../b", ""},
		{"d/a", "../../b", ""},
		{"a", "/etc/passwd", ""},
		{"a", "/opt/uvx/y", ""},
		{"a", "/opt/uv/../../etc", ""},
		{"d/e/a", "../x/../../..", ""}, // inside by its letters, and out through a link x
		{"a", "x/../../b", ""},
		{"a", ".", ""},
		{"d/a", "..", ""},
	} {
		if got := inside(c[0], c[1], "/opt/uv"); got != c[2] {
			t.Errorf("inside(%s, %s) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if inside("a", "/b", "") != "" || inside("a", "/b", "/") != "" {
		t.Error("an absolute link was believed")
	}
}

type entry struct {
	tar.Header
	body string
}

func archive(t *testing.T, es ...entry) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	zw, _ := zstd.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, e := range es {
		h := e.Header
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.Size == 0 {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(e.body))
	}
	_ = tw.Close()
	_ = zw.Close()
	return &b
}

// What an attacker who may write the cache can put in an archive. Each is refused,
// and the folder is as empty as before.
func TestBadArchives(t *testing.T) {
	file := func(name string) entry { return entry{tar.Header{Name: name, Typeflag: tar.TypeReg}, "x"} }
	link := func(name, to string) entry {
		return entry{tar.Header{Name: name, Linkname: to, Typeflag: tar.TypeSymlink}, ""}
	}
	any := Folder{ID: "any"}
	gradle, _ := Lookup("gradle")
	for name, c := range map[string]struct {
		f  Folder
		es []entry
	}{
		"parent":           {any, []entry{file("ok"), file("../out")}},
		"parent inside":    {any, []entry{file("a/../../out")}},
		"absolute":         {any, []entry{file("/etc/cron.d/x")}},
		"link out":         {any, []entry{link("l", "../../etc")}},
		"absolute link":    {any, []entry{link("l", "/etc")}},
		"through a link":   {any, []entry{link("l", "d"), file("l/x")}},
		"through later":    {any, []entry{file("d/x"), link("d", "e")}},
		"link below link":  {any, []entry{link("x/y/p/l", "../../../z"), link("x/y/p", "../../d")}},
		"hard link":        {any, []entry{file("a"), {tar.Header{Name: "b", Linkname: "a", Typeflag: tar.TypeLink}, ""}}},
		"device":           {any, []entry{{tar.Header{Name: "sda", Typeflag: tar.TypeBlock, Devmajor: 8}, ""}}},
		"fifo":             {any, []entry{{tar.Header{Name: "p", Typeflag: tar.TypeFifo}, ""}}},
		"twice":            {any, []entry{file("a"), file("a")}},
		"not kept":         {gradle.Folders[0], []entry{file("caches/modules-2/a"), file("init.d/evil.gradle")}},
		"file on the way":  {gradle.Folders[0], []entry{file("caches")}},
		"too many":         {any, slices.Repeat([]entry{{tar.Header{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o755}, ""}}, int(lim.Files)+1)},
		"too big":          {any, []entry{file("ok"), {tar.Header{Name: "big", Typeflag: tar.TypeReg}, strings.Repeat("0", int(lim.Bytes))}}},
		"its own temp dir": {any, []entry{file(restoring + "x/y")}},
	} {
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			dir := filepath.Join(outer, "a", "b", "c")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := Unpack(archive(t, c.es...), dir, c.f, lim, false); err == nil {
				t.Error("it was unpacked")
			}
			if left := files(t, outer); len(left) > 0 {
				t.Errorf("it left %v", left)
			}
			if es, _ := os.ReadDir(dir); len(es) > 0 {
				t.Errorf("it left %v", es)
			}
		})
	}
	good := archive(t, file("a"), file("b")).Bytes()
	for name, b := range map[string][]byte{"cut": good[:len(good)/2], "no archive": []byte("<html>"), "empty": nil} {
		dir := t.TempDir()
		_, err := Unpack(bytes.NewReader(b), dir, any, lim, false)
		if es, _ := os.ReadDir(dir); len(es) > 0 || err == nil && name != "empty" {
			t.Errorf("%s: %v, left %v", name, err, es)
		}
	}
}

func TestSetuidIsGone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no such bit there")
	}
	dir := t.TempDir()
	if _, err := Unpack(archive(t, entry{tar.Header{Name: "su", Typeflag: tar.TypeReg, Mode: 0o4755}, "x"}), dir, Folder{}, lim, false); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, "su")); st.Mode() != 0o755 {
		t.Fatal(st.Mode())
	}
}

func TestWarmFolderStays(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{restoring + "old/x": "a restore that was killed", restoring + "new/x": "one that another build does now"})
	old := time.Now().Add(-2 * leftover)
	if err := os.Chtimes(filepath.Join(dir, restoring+"old"), old, old); err != nil {
		t.Fatal(err)
	}
	b := archive(t, entry{tar.Header{Name: "a", Typeflag: tar.TypeReg}, "new"}).Bytes()
	if _, err := Unpack(bytes.NewReader(b), dir, Folder{}, lim, false); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); !slices.Equal(got, []string{restoring + "new/x", "a"}) {
		t.Fatal(got)
	}
	if _, err := Unpack(bytes.NewReader(b), dir, Folder{}, lim, false); !errors.Is(err, ErrNotEmpty) {
		t.Fatal(err)
	}
}

func TestPackLimits(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"a": "12345", "b": "12345"})
	for _, l := range []Limits{{Bytes: 9, Files: 9}, {Bytes: 99, Files: 1}} {
		if _, err := Pack(&bytes.Buffer{}, dir, "/x", Folder{Own: true}, nil, l); !errors.Is(err, ErrTooBig) {
			t.Errorf("%+v: %v", l, err)
		}
	}
}

func TestLocks(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"package-lock.json": "1", "web/yarn.lock": "1", "node_modules/a/Cargo.lock": "1", "requirements-dev.txt": "1"})
	a := Locks(dir)
	for _, id := range []string{"npm/npm", "yarn/yarn", "pip/pip", "next/next"} {
		if a[id].Hash == NoLock {
			t.Errorf("no lock for %s", id)
		}
	}
	if a["cargo/registry"].Hash != NoLock || a["go/mod"].Hash != NoLock {
		t.Error("a lock from nowhere", a)
	}
	write(t, dir, map[string]string{"web/yarn.lock": "2"})
	if b := Locks(dir); b["npm/npm"].Hash != a["npm/npm"].Hash || b["yarn/yarn"].Hash == a["yarn/yarn"].Hash || b["next/next"].Hash == a["next/next"].Hash {
		t.Error(a, b)
	}
	next, _ := Lookup("next")
	g1, _ := Key(next.Folders[0], Whose{Arch: "amd64", Owner: "svc1/app/.next/cache"}, Lock{Hash: "x"})
	g2, _ := Key(next.Folders[0], Whose{Arch: "amd64", Owner: "svc2/app/.next/cache"}, Lock{Hash: "x"})
	if g1 == g2 {
		t.Error("two services share what was built from their code")
	}
}

func TestJob(t *testing.T) {
	in, out, mounts, again := t.TempDir(), filepath.Join(t.TempDir(), "out"), t.TempDir(), t.TempDir()
	write(t, mounts, map[string]string{"0/_cacache/index-v5/a": npmEntry("make-fetch-happen:request-cache:https://a", "010203", "application/json"), "1/HEAD": "empty for hex"})
	job := Job{Save: true, Limits: lim, Folders: []Mount{{Dir: filepath.Join(mounts, "0"), Tool: "npm", Folder: "npm", At: "/root/.npm"}, {Dir: filepath.Join(mounts, "1"), Tool: "hex", Folder: "hex", At: "/root/.hex"}, {Tool: "nix"}}}
	if err := WriteJob(in, job); err != nil {
		t.Fatal(err)
	}
	read, err := ReadJob(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := read.Run(in, out, false); err != nil {
		t.Fatal(err)
	}
	res, err := ReadResults(out, 3)
	if err != nil || res[0].Archive == 0 || !res[1].Skipped || res[2].Error == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := ReadResults(out, 2); err == nil {
		t.Error("results of another job were believed")
	}
	if _, _, err := OpenArchive(out, 1); err == nil {
		t.Error("an archive of an empty folder")
	}
	job.Save, job.Folders = false, job.Folders[:1]
	job.Folders[0].Dir = again
	if err := job.Run(out, in, false); err != nil {
		t.Fatal(err)
	}
	if got := files(t, again); !slices.Equal(got, []string{"_cacache/index-v5/a"}) {
		t.Fatal(got)
	}
}
