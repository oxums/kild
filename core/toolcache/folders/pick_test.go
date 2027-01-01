package folders

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// trip is what comes back of a folder on another machine, when target is where the
// build has it and locks are the lockfiles of its checkout.
func trip(t *testing.T, target string, locks, all, links map[string]string) []string {
	t.Helper()
	checkout, from, to := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, checkout, locks)
	write(t, from, all)
	for name, l := range links {
		p := filepath.Join(from, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(l, p); err != nil {
			t.Skip("no links here: ", err)
		}
	}
	read := Locks(checkout)
	tool, f, ok := Find(target, read)
	if !ok {
		t.Fatalf("nobody's folder: %s", target)
	}
	var b bytes.Buffer
	if _, err := Pack(&b, from, target, f, read[tool.ID+"/"+f.ID].Want, lim); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpack(&b, to, f, lim, false); err != nil {
		t.Fatal(err)
	}
	return files(t, to)
}

func same(t *testing.T, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("came back:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

const cargoLock = `version = 4

[[package]]
name = "app"
version = "0.1.0"
dependencies = [
 "serde",
 "shared",
]

[[package]]
name = "forked"
version = "1.0.0"

[[package]]
name = "forked"
version = "2.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "ring"
version = "0.17.8"
source = "git+https://github.com/briansmith/ring#0a1b"

[[package]]
name = "serde"
version = "1.0.203"
source = "registry+https://github.com/rust-lang/crates.io-index"
checksum = "00"

[[package]]
name = "shared"
version = "0.1.0"
`

// Own crates, path dependencies and programs never come back, so Cargo builds them
// again whatever the times of the files say. Both layouts Cargo has had.
func TestCargoKeepsDependenciesAlone(t *testing.T) {
	const h1, h2, h3, h4, h5 = "0000000000000001", "0000000000000002", "0000000000000003", "0000000000000004", "0000000000000005"
	src := "x: /usr/local/cargo/registry/src/index.crates.io-1/serde-"
	same(t, trip(t, "/app/target", map[string]string{"Cargo.lock": cargoLock}, map[string]string{
		"release/.fingerprint/serde-" + h1 + "/lib-serde": "", "release/deps/libserde-" + h1 + ".rlib": "", "release/deps/serde-" + h1 + ".d": src + "1.0.203/src/lib.rs",
		"release/build/ring-" + h2 + "/out/libring.a": "", "release/.fingerprint/ring-" + h2 + "/x": "",
		"release/.fingerprint/serde-" + h3 + "/lib-serde": "old", "release/deps/libserde-" + h3 + ".rlib": "old", "release/deps/serde-" + h3 + ".d": src + "1.0.100/src/lib.rs",
		"release/.fingerprint/app-" + h4 + "/x": "own", "release/deps/app-" + h4: "own", "release/build/app-" + h4 + "/out/x": "own",
		"release/.fingerprint/shared-" + h5 + "/x": "own", "release/deps/libshared-" + h5 + ".rlib": "own",
		"release/.fingerprint/forked-" + h5 + "/x": "own or not", "release/app": "program", "release/examples/a": "", "release/incremental/app/x": "", ".rustc_info.json": "",
		"x86_64-unknown-linux-musl/release/.fingerprint/serde-" + h1 + "/x": "", "x86_64-unknown-linux-musl/release/app": "program",
		"debug/build/serde/" + h1 + "/out/libserde.rlib": "", "debug/build/serde/" + h1 + "/fingerprint/x": "", "debug/build/serde/" + h3 + "/out/serde.d": src + "1.0.100/src/lib.rs",
		"debug/build/app/" + h4 + "/out/app": "own", "debug/build/shared/" + h5 + "/out/x": "own",
	}, nil),
		"release/.fingerprint/serde-"+h1+"/lib-serde", "release/deps/libserde-"+h1+".rlib", "release/deps/serde-"+h1+".d", "release/build/ring-"+h2+"/out/libring.a", "release/.fingerprint/ring-"+h2+"/x",
		"x86_64-unknown-linux-musl/release/.fingerprint/serde-"+h1+"/x", "debug/build/serde/"+h1+"/out/libserde.rlib", "debug/build/serde/"+h1+"/fingerprint/x")
}

var mixFiles = map[string]string{"mix.exs": "1", "mix.lock": `%{
  "jason": {:hex, :jason, "1.4.4", "b9", [:mix], [], "hexpm", "c5"},
  "own_git": {:git, "https://github.com/own/lib.git", "0a1b", []},
  "phoenix": {:hex, :phoenix, "1.7.14", "a7", [:mix], [], "hexpm", "c7"},
}`}

func TestMixKeepsDependenciesAlone(t *testing.T) {
	app := func(vsn string) string { return `{application,x,[{modules,[]},{vsn,"` + vsn + `"}]}.` }
	all := map[string]string{
		"prod/lib/jason/ebin/jason.app": app("1.4.4"), "prod/lib/jason/.mix/compile.fetch": "",
		"prod/lib/phoenix/ebin/phoenix.app": app("1.7.10"),                                           // compiled before mix.lock changed: Mix before 1.20 would use it
		"prod/lib/app/ebin/app.app":         app("1.4.4"), "prod/lib/app/consolidated/x.beam": "own", // the project
		"prod/lib/own_git/ebin/own_git.app": app("1.0.0"), "prod/rel/app/bin/app": "own", "dev/lib/jason/ebin/other": "",
	}
	same(t, trip(t, "/app/_build", mixFiles, all, nil), "prod/lib/jason/ebin/jason.app", "prod/lib/jason/.mix/compile.fetch")
	all["prod/lib/phoenix/ebin/phoenix.app"] = app("1.7.14")
	same(t, trip(t, "/app/_build", mixFiles, all, map[string]string{"prod/lib/phoenix/priv": "../../../../deps/phoenix/priv", "prod/lib/jason/priv": "../../../../../etc"}),
		"prod/lib/phoenix/ebin/phoenix.app", "prod/lib/phoenix/priv")
	same(t, trip(t, "/app/deps", mixFiles, map[string]string{"jason/hex_metadata.config": "{<<\"app\">>,<<\"jason\">>}.\n{<<\"version\">>,<<\"1.4.4\">>}.\n", "jason/lib/jason.ex": "",
		"phoenix/hex_metadata.config": "{<<\"version\">>,<<\"1.7.10\">>}.\n", "own_git/.git/config": "login", "own_git/mix.exs": ""}, nil), "jason/hex_metadata.config", "jason/lib/jason.ex")
}

func TestRebarKeepsDependenciesAlone(t *testing.T) {
	same(t, trip(t, "/app/_build", map[string]string{"rebar.config": "", "rebar.lock": "{\"1.2.0\",\n[{<<\"jsx\">>,{pkg,<<\"jsx\">>,<<\"3.1.0\">>},0},\n {<<\"own_git\">>,{git,\"https://x\",{ref,\"0a\"}},0}]}.\n"}, map[string]string{
		"default/lib/jsx/ebin/jsx.app": `{application,jsx,[{vsn,"3.1.0"}]}.`, "default/lib/jsx/src/jsx.erl": "", "default/lib/own_git/ebin/own_git.app": `{application,x,[{vsn,"3.1.0"}]}.`, "default/lib/app/ebin/app.app": "own",
		"default/lib/.rebar3/rebar_compiler_erl/source_apps.dag": "", "default/lib/.rebar3/rebar_compiler_erl/source_project_apps.dag": "own", "default/plugins/x/ebin/x.app": "", "prod/rel/app/bin/app": "own",
	}, nil), "default/lib/jsx/ebin/jsx.app", "default/lib/jsx/src/jsx.erl", "default/lib/.rebar3/rebar_compiler_erl/source_apps.dag")
}

// Whose a folder of this name is, the lockfile says: /app/target is Maven's as well.
func TestFindAsksTheLockfile(t *testing.T) {
	for name, c := range map[string]struct {
		locks map[string]string
		want  string
	}{
		"mix": {mixFiles, "hex"}, "rebar3": {map[string]string{"rebar.lock": `{<<"jsx">>,{pkg,<<"jsx">>,<<"3.1.0">>},0}`}, "rebar3"},
		"neither": {map[string]string{"package.json": "{}"}, ""}, "no dependencies": {map[string]string{"mix.lock": "%{}"}, ""},
	} {
		dir := t.TempDir()
		write(t, dir, c.locks)
		if tool, _, _ := Find("/app/_build", Locks(dir)); tool.ID != c.want {
			t.Errorf("%s: %q", name, tool.ID)
		}
	}
}

// Compiled dependencies are for one recipe and, where the tool does not look, for the
// very same lockfiles and settings.
func TestKeysOfCompiled(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, mixFiles)
	write(t, dir, map[string]string{"Cargo.lock": cargoLock, "config/config.exs": "1", "config/runtime.exs": "1"})
	key := func(tool, folder, recipe string) string {
		x, _ := Lookup(tool)
		f, _ := x.Folder(folder)
		g, _ := Key(f, Whose{Arch: "amd64", Owner: "web", Recipe: recipe}, Locks(dir)[tool+"/"+folder])
		return g
	}
	cargo, mix, crates := key("cargo", "target", "FROM rust:1"), key("hex", "build", "FROM elixir"), key("cargo", "registry", "FROM rust:1")
	if key("cargo", "target", "FROM rust:1-alpine") == cargo || key("hex", "build", "FROM elixir:1.18") == mix || key("cargo", "registry", "FROM rust:1-alpine") != crates {
		t.Error("the recipe does not count as it should")
	}
	write(t, dir, map[string]string{"Cargo.lock": cargoLock + "\n", "config/runtime.exs": "2"})
	if key("cargo", "target", "FROM rust:1") != cargo || key("hex", "build", "FROM elixir") != mix { // Cargo looks at each crate itself
		t.Error("an older archive of Cargo's is not taken, or a setting for running counts")
	}
	write(t, dir, map[string]string{"config/config.exs": "2"})
	if key("hex", "build", "FROM elixir") == mix {
		t.Error("a dependency compiled with other settings is taken")
	}
}

// uv keeps what it built from the project's own code among the wheels it fetched.
func TestUvOwnWheelsStayOut(t *testing.T) {
	same(t, trip(t, "/root/.cache/uv", nil, map[string]string{"archive-v0/good/six.py": "", "archive-v0/built/b.py": "", "archive-v0/own/a.py": "own", "archive-v0/folder/c.py": "own",
		"sdists-v9/path/x/r/own.whl": "own", "wheels-v5/index/hash/c/c.rev": "", "wheels-v5/index/good/d/d.http": ""},
		map[string]string{"wheels-v5/pypi/six/six-1": "/root/.cache/uv/archive-v0/good", "sdists-v9/pypi/b/1/r/b-1": "/root/.cache/uv/archive-v0/built", "sdists-v9/path/x/r/own-1": "/root/.cache/uv/archive-v0/own",
			"wheels-v5/index/hash/c/c-1": "/root/.cache/uv/archive-v0/folder"}),
		"archive-v0/good/six.py", "archive-v0/built/b.py", "wheels-v5/index/good/d/d.http", "wheels-v5/pypi/six/six-1", "sdists-v9/pypi/b/1/r/b-1")
}

// The project's own in the folders of the other tools: a tarball, a clone, a folder.
func TestOwnDownloadsStayOut(t *testing.T) {
	yarn := func(remote string) string { return `{"manifest":{},"remote":` + remote + `}` }
	same(t, trip(t, "/usr/local/share/.cache/yarn", nil, map[string]string{
		"v6/npm-a-1/node_modules/@s/a/.yarn-metadata.json": yarn(`{"type":"tarball","reference":"https://registry.yarnpkg.com/@s/a/-/a-1.tgz"}`), "v6/npm-a-1/node_modules/@s/a/a.js": "",
		"v6/npm-b-1/node_modules/b/.yarn-metadata.json": yarn(`{"type":"copy","reference":"/src/b"}`), "v6/npm-b-1/node_modules/b/b.js": "own",
		"v6/npm-c-1/node_modules/c/.yarn-metadata.json": yarn(`{"type":"tarball","reference":"./c.tgz"}`), "v6/npm-d-1/node_modules/d/.yarn-metadata.json": yarn(`{"type":"tarball","reference":"https://codeload.github.com/own/d/tar.gz/0a"}`),
		"v6/npm-e-1/node_modules/e/e.js": "nobody knows",
	}, nil), "v6/npm-a-1/node_modules/@s/a/.yarn-metadata.json", "v6/npm-a-1/node_modules/@s/a/a.js")
	same(t, trip(t, "/root/.npm", nil, map[string]string{
		"_cacache/index-v5/a": npmEntry("pacote:tarball:file:/src/own.tgz", "0a0b0c"), "_cacache/content-v2/sha512/0a/0b/0c": "own",
		"_cacache/index-v5/b": npmEntry("make-fetch-happen:request-cache:https://registry.npmjs.org/b", "010203"), "_cacache/content-v2/sha512/01/02/03": "",
	}, nil), "_cacache/index-v5/b", "_cacache/content-v2/sha512/01/02/03")
	same(t, trip(t, "/root/.cache/pypoetry", map[string]string{"poetry.lock": "[[package]]\nname = \"six\"\nfiles = [\n    {file = \"six-1.whl\", hash = \"sha256:0\"},\n]\n\n[[package]]\nname = \"own\"\nfiles = [\n    {file = \"own-1.whl\", hash = \"sha256:0\"},\n]\n\n[package.source]\ntype = \"file\"\nurl = \"own-1.whl\"\n"},
		map[string]string{"artifacts/a/six-1.whl": "", "artifacts/b/own-1.whl": "own", "artifacts/c/other.whl": "nobody knows"}, nil), "artifacts/a/six-1.whl")
	same(t, trip(t, "/tmp/cache", map[string]string{"composer.lock": `{"packages":[{"name":"psr/log","notification-url":"https://packagist.org/downloads/","dist":{"type":"zip","url":"https://api.github.com/x"}},{"name":"own/lib","dist":{"type":"zip","url":"https://api.github.com/y"}}]}`},
		map[string]string{"files/psr/log/a.zip": "", "files/own/lib/b.zip": "own"}, nil), "files/psr/log/a.zip")
	same(t, trip(t, "/usr/local/bundle/cache", map[string]string{"Gemfile.lock": "PATH\n  remote: lib\n  specs:\n    own (1.0)\n\nGEM\n  remote: https://gems.example.com/\n  specs:\n    private (1.0)\n\nGEM\n  remote: https://rubygems.org/\n  specs:\n    rack (3.1.8)\n      x (1)\n"},
		map[string]string{"rack-3.1.8.gem": "", "own-1.0.gem": "own", "private-1.0.gem": "private"}, nil), "rack-3.1.8.gem")
	dir := t.TempDir()
	write(t, dir, map[string]string{"pom.xml": "<repositories><repository><id>lib</id><url>file://${project.basedir}/lib</url></repository></repositories>"})
	if !Locks(dir)["maven/maven"].Mixed {
		t.Error("a repository in the project is taken for one on the internet")
	}
}

// A word in a file name is no login, and a database goes with what SQLite has next to it.
func TestPnpmIndex(t *testing.T) {
	db := map[string]string{"v11/index.db": "\x00lib/authorization.js\x00sha512", "v11/index.db-wal": "x", "v11/files/00/a": ""}
	same(t, trip(t, "/root/.local/share/pnpm/store", nil, db, nil), "v11/index.db", "v11/index.db-wal", "v11/files/00/a")
	db["v11/index.db-wal"] = `{"authorization":"Bearer x"}`
	same(t, trip(t, "/root/.local/share/pnpm/store", nil, db, nil), "v11/files/00/a")
}

func TestHasLogin(t *testing.T) {
	jwt := strings.Repeat("e", 3000)
	for text, want := range map[string]bool{
		"https://me:" + jwt + "@registry.example.com/a": true, strings.Repeat("x", 60_000) + "https://" + jwt + "@registry.example.com/a": true, "https://" + strings.Repeat("e", longestLogin+1): true,
		"https://a/b?token=x": true, "https://a/b?v=1&access_token=x": true, `https://a/b?v=1\u0026X-Amz-Signature=0a`: true, "https://a/b?sv=1&sig=0a": true,
		"https://registry.npmjs.org/a": false, "https://a/b?token=": false, "https://a/b?design=x": false, "git+ssh://git@github.com/a": false, "https://a": false,
		strings.Repeat("https://registry.npmjs.org/a ", 10_000): false,
	} {
		if got, err := hasLogin(strings.NewReader(text), false); got != want || err != nil {
			t.Errorf("%.60q (%d): %v %v", text, len(text), got, err)
		}
	}
}

// Of downloads over the limit the newest are kept, whole packages.
func TestNewestOfTooMuch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"old/1/a": "12345", "old/1/b": "12345"})
	time.Sleep(20 * time.Millisecond) // the time a file came here decides, and no program can set it
	write(t, dir, map[string]string{"new/1/a": "12345", "new/1/b": "12345", "new/2/huge": strings.Repeat("0", 100)})
	f := Folder{Unit: 2}
	back := func(l Limits) []string {
		var b bytes.Buffer
		st, err := Pack(&b, dir, "/x", f, nil, l)
		if err != nil || !st.Less {
			t.Fatal(st, err)
		}
		to := t.TempDir()
		if _, err := Unpack(&b, to, f, l, false); err != nil {
			t.Fatal(err)
		}
		return files(t, to)
	}
	same(t, back(Limits{Bytes: 14, Files: 100}), "new/1/a", "new/1/b")
	same(t, back(Limits{Bytes: 50, Files: 4}), "new/1/a", "new/1/b")
	f.Own = true
	if _, err := Pack(&bytes.Buffer{}, dir, "/x", f, nil, Limits{Bytes: 14, Files: 100}); err != ErrTooBig { //nolint:errorlint // it is that one
		t.Error(err)
	}
}

// What a killed restore left goes from a full folder too.
func TestLeftoverOfAFullFolder(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"a": "", restoring + "old/x": "2 GiB"})
	old := time.Now().Add(-2 * leftover)
	if err := os.Chtimes(filepath.Join(dir, restoring+"old"), old, old); err != nil {
		t.Fatal(err)
	}
	if empty(dir) {
		t.Error("it is not empty")
	}
	same(t, files(t, dir), "a")
}

// Sources and what was compiled from them come together or not at all: Mix before 1.20
// takes an old _build for right when deps is the new one.
func TestPairs(t *testing.T) {
	in, mounts, full := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, full, map[string]string{"prod/lib/old": ""})
	for i := range 2 {
		b := archive(t)
		if err := os.WriteFile(ArchivePath(in, i), b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for dir, want := range map[string]bool{full: true, t.TempDir(): false} {
		out := t.TempDir()
		job := Job{Limits: lim, Folders: []Mount{{Dir: mounts, Tool: "hex", Folder: "deps", Pair: "a"}, {Dir: dir, Tool: "hex", Folder: "build", Pair: "a"}}}
		if err := job.Run(in, out, false); err != nil {
			t.Fatal(err)
		}
		res, err := ReadResults(out, 2)
		if err != nil || res[0].Skipped != want || res[1].Skipped != want {
			t.Errorf("%+v %v", res, err)
		}
	}
}

// What an open folder gets is open as well. Who owns it takes root: the live test of
// plugins/builder/dockerfile.
func TestOpenFolders(t *testing.T) {
	for _, c := range [][3]os.FileMode{{0o755, 0o600, 0o600}, {0o777, 0o600, 0o666}, {0o777, 0o700, 0o777}, {0o777, 0o444, 0o444}, {0o775, 0o644, 0o664}} {
		if got := (giver{mode: c[0]}).bits(c[1]); got != c[2] {
			t.Errorf("%o in %o: %o, want %o", c[1], c[0], got, c[2])
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	dir := t.TempDir()
	write(t, dir, map[string]string{"d/a": ""})
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // the case
		t.Fatal(err)
	}
	if n, err := Heal(dir); n != 2 || err != nil {
		t.Error(n, err)
	}
	if n, err := Heal(dir); n != 0 || err != nil {
		t.Error("again", n, err)
	}
}
