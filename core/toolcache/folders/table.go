// Package folders keeps the cache folders of build tools that have no remote
// cache of their own (D470): npm's downloads, Cargo's registry, .next/cache and
// the others. A folder is packed into one archive, stored through the tool cache
// gateway under a key made from the lockfiles, and unpacked where the folder is
// empty: another build machine, a pull request, a new branch. What actions/cache
// does (github.com/actions/cache, caching-strategies.md), for BuildKit's cache
// mounts as reproducible-containers/buildkit-cache-dance does it.
//
// An archive is untrusted input (archive.go), and what goes in is a list of what
// is kept, never of what is left out: login files lie next to these folders.
package folders

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// Folder is one folder of a tool.
type Folder struct {
	ID string // part of the key
	// At are the ends of the paths it is mounted at. The first one, below the home
	// directory or the project (Project), is where the tool has it by default.
	At      []string
	Project bool
	// Env is the variable that moves it on a machine outside Kild, and what is below.
	Env string
	// Keep are the paths in it that are packed and unpacked, with * in a segment.
	// Empty: all of it, for folders that hold nothing but the cache.
	Keep []string
	// Skip are names left out below Keep.
	Skip []string
	// Check are the files a tool writes about what it fetched: names, or paths as in
	// Keep when there is a slash. One with a login in it is left out, and the tool
	// fetches that one again. Pip, npm and uv store a request's Authorization header
	// with an answer that varies by it; others write the address with the login in it.
	// Never what a package has in it: a file missing there breaks a build.
	Check []string
	// Local says whether a directory has what this machine made and did not fetch: the
	// project's own, which another project must not get under the same name.
	Local func(root fs.FS, dir string) bool
	// Own: made from the project's code, so it is kept for one service alone, and no
	// other project ever reads it.
	Own bool
}

// Tool is a tool with cache folders.
type Tool struct {
	ID      string
	Folders []Folder
	Locks   []string // names of the files that say what is in the folder
	Line    string   // the instruction that mounts it in a Dockerfile
}

var jsLocks = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}

// Tools is the table. Where each folder is and what is in it: docs/36, D470.
var Tools = []Tool{
	{ID: "npm", Locks: []string{"package-lock.json", "npm-shrinkwrap.json"}, Line: "RUN --mount=type=cache,target=/root/.npm npm ci",
		Folders: []Folder{{ID: "npm", Env: "npm_config_cache", At: []string{".npm"}, Keep: []string{"_cacache"}, Check: []string{"_cacache/index-v*"}}}},
	{ID: "pnpm", Locks: []string{"pnpm-lock.yaml"}, Line: "RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm install --frozen-lockfile",
		Folders: []Folder{{ID: "pnpm", At: []string{".local/share/pnpm/store", "pnpm/store", ".pnpm-store"}, Keep: []string{"v*"}, Skip: []string{"projects"}, Check: []string{"v*/index", "index.db*"}}}},
	{ID: "yarn", Locks: []string{"yarn.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/share/.cache/yarn yarn install --frozen-lockfile",
		Folders: []Folder{{ID: "yarn", Env: "YARN_CACHE_FOLDER", At: []string{".cache/yarn", "usr/local/share/.cache/yarn"}, Keep: []string{"v*"}, Check: []string{".yarn-metadata.json"}},
			{ID: "yarn-berry", At: []string{".yarn/berry/cache", ".yarn/cache"}, Keep: []string{"*.zip"}}}},
	{ID: "bun", Locks: []string{"bun.lock", "bun.lockb"}, Line: "RUN --mount=type=cache,target=/root/.bun/install/cache bun install --frozen-lockfile",
		Folders: []Folder{{ID: "bun", Env: "BUN_INSTALL_CACHE_DIR", At: []string{".bun/install/cache"}, Skip: []string{"*.git"}, Check: []string{"*.npm"}}}}, // a clone names its address
	{ID: "deno", Locks: []string{"deno.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/deno deno task build",
		Folders: []Folder{{ID: "deno", Env: "DENO_DIR", At: []string{".cache/deno", "deno-dir"}, Keep: []string{"npm", "remote", "deps"}, Check: []string{"registry.json", "remote/*", "deps/*"}}}},
	{ID: "next", Locks: jsLocks, Line: "RUN --mount=type=cache,target=/app/.next/cache npm run build",
		Folders: []Folder{{ID: "next", At: []string{".next/cache"}, Project: true, Own: true}}},
	{ID: "webpack", Locks: jsLocks, Line: "RUN --mount=type=cache,target=/app/node_modules/.cache npm run build",
		Folders: []Folder{{ID: "webpack", At: []string{"node_modules/.cache"}, Project: true, Own: true}}},
	{ID: "cargo", Locks: []string{"Cargo.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/cargo/registry cargo build --release --locked",
		Folders: []Folder{{ID: "registry", Env: "CARGO_HOME/registry", At: []string{".cargo/registry", "cargo/registry"}, Keep: []string{"index", "cache"}, Skip: []string{"FETCH_HEAD"}, Check: []string{"config", "config.json"}},
			{ID: "git", Env: "CARGO_HOME/git", At: []string{".cargo/git", "cargo/git"}, Keep: []string{"db"}, Skip: []string{"FETCH_HEAD"}, Check: []string{"config"}}}}, // it names the address, with a login in it
	{ID: "cargo-target", Locks: []string{"Cargo.lock"}, Line: "RUN --mount=type=cache,target=/app/target cargo build --release --locked && cp target/release/app /app/bin",
		Folders: []Folder{{ID: "target", Env: "CARGO_TARGET_DIR", At: []string{"target"}, Project: true, Skip: []string{"incremental"}, Own: true}}},
	{ID: "uv", Locks: []string{"uv.lock", "requirements*.txt"}, Line: "RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev --link-mode=copy",
		Folders: []Folder{{ID: "uv", Env: "UV_CACHE_DIR", At: []string{".cache/uv", "uv-cache"}, Keep: []string{"archive-v*", "wheels-v*/pypi", "wheels-v*/index", "simple-v*", "sdists-v*/pypi", "sdists-v*/index"},
			Check: []string{"*.http", "*.rev", "*.msgpack", "*.rkyv"}}}},
	{ID: "pip", Locks: []string{"requirements*.txt", "pyproject.toml"}, Line: "RUN --mount=type=cache,target=/root/.cache/pip pip install -r requirements.txt",
		Folders: []Folder{{ID: "pip", Env: "PIP_CACHE_DIR", At: []string{".cache/pip", "pip-cache"}, Keep: []string{"http*"}, Check: []string{"*"}}}},
	{ID: "poetry", Locks: []string{"poetry.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/pypoetry poetry install --only main",
		Folders: []Folder{{ID: "poetry", Env: "POETRY_CACHE_DIR", At: []string{".cache/pypoetry"}, Keep: []string{"artifacts", "cache/repositories"}, Check: []string{"*"}}}},
	{ID: "gradle", Locks: []string{"*.gradle", "*.gradle.kts", "gradle.lockfile", "libs.versions.toml", "gradle-wrapper.properties"}, Line: "RUN --mount=type=cache,target=/root/.gradle ./gradlew build",
		Folders: []Folder{{ID: "gradle", Env: "GRADLE_USER_HOME", At: []string{".gradle"}, Keep: []string{"caches/modules-*", "wrapper/dists"}, Skip: []string{"*.lock"}, Check: []string{"caches/modules-*/metadata-*"}},
			{ID: "gradle-caches", At: []string{".gradle/caches"}, Keep: []string{"modules-*"}, Skip: []string{"*.lock"}, Check: []string{"modules-*/metadata-*"}}}},
	{ID: "maven", Locks: []string{"pom.xml", "deps.edn", "project.clj"}, Line: "RUN --mount=type=cache,target=/root/.m2/repository mvn package",
		Folders: []Folder{{ID: "maven", At: []string{".m2/repository"}, Skip: mavenSkip, Check: mavenCheck, Local: mavenLocal},
			{ID: "maven-home", At: []string{".m2"}, Keep: []string{"repository"}, Skip: mavenSkip, Check: mavenCheck, Local: mavenLocal}}},
	{ID: "sbt", Locks: []string{"build.sbt", "build.properties", "plugins.sbt"}, Line: "RUN --mount=type=cache,target=/root/.cache/coursier sbt stage",
		Folders: []Folder{{ID: "coursier", Env: "COURSIER_CACHE/..", At: []string{".cache/coursier"}, Keep: []string{"v1"}, Skip: []string{"*%40*", "*@*"}}, // a folder of an address with a login
			{ID: "ivy", At: []string{".ivy2"}, Keep: []string{"cache"}, Check: []string{"*.properties"}}}},
	{ID: "go", Locks: []string{"go.sum"}, Line: "RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build go build -o /app .",
		Folders: []Folder{{ID: "mod", Env: "GOMODCACHE", At: []string{"go/pkg/mod"}, Keep: []string{"cache/download"}, Check: []string{"*.info"}},
			{ID: "go-build", Env: "GOCACHE", At: []string{".cache/go-build"}, Own: true}}},
	{ID: "nuget", Locks: []string{"packages.lock.json", "*.csproj", "*.fsproj", "Directory.Packages.props"}, Line: "RUN --mount=type=cache,target=/root/.nuget/packages dotnet publish -c Release -o /app",
		Folders: []Folder{{ID: "nuget", Env: "NUGET_PACKAGES", At: []string{".nuget/packages"}, Check: []string{".nupkg.metadata"}, Local: nugetLocal}}},
	{ID: "composer", Locks: []string{"composer.lock"}, Line: "RUN --mount=type=cache,target=/tmp/cache composer install --no-dev",
		Folders: []Folder{{ID: "composer", Env: "COMPOSER_CACHE_DIR", At: []string{".cache/composer", ".composer/cache", "cache/composer", "tmp/cache"}, Keep: []string{"files", "repo"}, Check: []string{"repo/*"}}}},
	{ID: "bundler", Locks: []string{"Gemfile.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/bundle/cache bundle install",
		Folders: []Folder{{ID: "gems", Env: "BUNDLE_USER_CACHE", At: []string{".bundle/cache"}, Keep: []string{"gems/rubygems.org.443.*"}}, // the name of another source's folder has its user, which can be a token
			{ID: "gem-home", At: []string{"usr/local/bundle/cache"}, Keep: []string{"*.gem"}}}},
	{ID: "hex", Locks: []string{"mix.lock"}, Line: "RUN --mount=type=cache,target=/root/.hex/packages mix deps.get --only prod",
		Folders: []Folder{{ID: "hex-packages", At: []string{".hex/packages", ".cache/hex/packages"}},
			{ID: "hex", Env: "HEX_HOME", At: []string{".hex", ".cache/hex"}, Keep: []string{"packages"}}}},
	{ID: "rebar3", Locks: []string{"rebar.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/rebar3 rebar3 as prod release",
		Folders: []Folder{{ID: "rebar3", At: []string{".cache/rebar3"}, Keep: []string{"hex"}}}},
	{ID: "dart", Locks: []string{"pubspec.lock"}, Line: "RUN --mount=type=cache,target=/root/.pub-cache dart pub get",
		Folders: []Folder{{ID: "pub", Env: "PUB_CACHE", At: []string{".pub-cache"}, Keep: []string{"hosted", "hosted-hashes"}, Skip: []string{"*%40*", "*%64*"}, Check: []string{"*-versions.json"}}}}, // as sbt's
}

var mavenSkip, mavenCheck = []string{"maven-metadata-local.xml"}, []string{"*.lastUpdated", "*.properties", "_remote.repositories"}

// mavenLocal: Maven writes where each file came from in _remote.repositories, with
// nothing after ">" for one that `mvn install` made. Gradle's publishToMavenLocal
// writes no such file.
func mavenLocal(root fs.FS, dir string) bool {
	es, err := fs.ReadDir(root, dir)
	if err != nil {
		return false
	}
	artifact := false
	for _, e := range es {
		artifact = artifact || e.Type().IsRegular() && slices.Contains([]string{".pom", ".jar", ".module"}, path.Ext(e.Name()))
	}
	if !artifact {
		return false
	}
	b, err := readSmall(root, path.Join(dir, "_remote.repositories"))
	if err != nil {
		return true
	}
	for _, l := range strings.Fields(string(b)) {
		if strings.HasSuffix(l, ">=") {
			return true
		}
	}
	return false
}

// nugetLocal: a package from a folder and not from a feed.
func nugetLocal(root fs.FS, dir string) bool {
	b, err := readSmall(root, path.Join(dir, ".nupkg.metadata"))
	if err != nil {
		return false
	}
	var m struct{ Source string }
	_ = json.Unmarshal(b, &m)
	return !strings.HasPrefix(strings.ToLower(m.Source), "http")
}

func readSmall(root fs.FS, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// Lookup finds a tool by id.
func Lookup(id string) (Tool, bool) {
	for _, t := range Tools {
		if t.ID == id {
			return t, true
		}
	}
	return Tool{}, false
}

// Command is what Line runs: an example for use outside a Dockerfile.
func (t Tool) Command() string {
	words := strings.Fields(t.Line)[1:]
	for strings.HasPrefix(words[0], "--mount=") {
		words = words[1:]
	}
	cmd, _, _ := strings.Cut(strings.Join(words, " "), " && ")
	return cmd
}

// Folder finds a folder of the tool by id.
func (t Tool) Folder(id string) (Folder, bool) {
	for _, f := range t.Folders {
		if f.ID == id {
			return f, true
		}
	}
	return Folder{}, false
}

// Find says what is mounted at target. The longest end wins, so /root/.m2/repository
// is not taken for a home of Maven. target can be relative to the work directory.
func Find(target string) (Tool, Folder, bool) {
	target = "/" + strings.Trim(path.Clean(target), "/")
	var tool Tool
	var folder Folder
	longest := 0
	for _, t := range Tools {
		for _, f := range t.Folders {
			for _, at := range f.At {
				if len(at) > longest && strings.HasSuffix(target, "/"+at) {
					tool, folder, longest = t, f, len(at)
				}
			}
		}
	}
	return tool, folder, longest > 0
}

// under says whether name is one of the paths in keep or below it, and whether
// it is a directory on the way there.
func under(keep []string, name string) (in, above bool) {
	if len(keep) == 0 {
		return true, false
	}
	at := strings.Split(name, "/")
	for _, k := range keep {
		want := strings.Split(k, "/")
		same := true
		for i := range min(len(at), len(want)) {
			ok, _ := path.Match(want[i], at[i])
			same = same && ok
		}
		if same && len(at) >= len(want) {
			return true, false
		}
		above = above || same
	}
	return false, above
}

// kept is under without what the folder skips.
func (f Folder) kept(name string) (in, above bool) {
	for _, s := range strings.Split(name, "/") {
		if slices.ContainsFunc(f.Skip, func(skip string) bool { ok, _ := path.Match(skip, s); return ok }) {
			return false, false
		}
	}
	return under(f.Keep, name)
}

// checked says whether the file is looked through for a login.
func (f Folder) checked(name string) bool {
	return slices.ContainsFunc(f.Check, func(c string) bool {
		if strings.Contains(c, "/") {
			in, _ := under([]string{c}, name)
			return in
		}
		ok, _ := path.Match(c, path.Base(name))
		return ok
	})
}

// The parts of a repository where nobody keeps a lockfile of their own, and how
// much of it is looked at.
var notSource = []string{".git", "node_modules", "vendor", "target", ".next", "deps", "_build", ".venv"}

const mostSource, mostLock = 100_000, 32 << 20

// Locks hashes the lockfiles of each tool in a checkout: tool → hash, without the
// tools that have none. dir is not trusted: no link is followed.
func Locks(dir string) map[string]string {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	sums := map[string][]string{} // tool → "path hash"
	seen := 0
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if seen++; seen > mostSource {
			return fs.SkipAll
		}
		if err != nil {
			return nil //nolint:nilerr // what cannot be read says nothing about the cache
		}
		if d.IsDir() {
			if slices.Contains(notSource, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		sum := ""
		for _, t := range Tools {
			if !slices.ContainsFunc(t.Locks, func(l string) bool { ok, _ := path.Match(l, d.Name()); return ok }) {
				continue
			}
			if sum == "" {
				sum = hashFile(root, p)
			}
			sums[t.ID] = append(sums[t.ID], p+" "+sum)
		}
		return nil
	})
	out := map[string]string{}
	for id, l := range sums {
		slices.Sort(l)
		out[id] = short(strings.Join(l, "\n"))
	}
	return out
}

func hashFile(root *os.Root, p string) string {
	f, err := root.Open(p)
	if err != nil {
		return "unreadable"
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	_, _ = io.Copy(h, io.LimitReader(f, mostLock))
	return hex.EncodeToString(h.Sum(nil))
}

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// NoLock is the last part of the key of a folder that no lockfile describes.
const NoLock = "none"

// Key names an archive: group is what an older one may stand in for, and the last
// part says which versions are in it. own keeps apart what is made of the code.
func Key(f Folder, arch, own, lock string) (group, exact string) {
	group = f.ID + "/" + arch
	if f.Own {
		group += "/" + short(own)
	}
	if lock == "" {
		lock = NoLock
	}
	return group, lock
}
