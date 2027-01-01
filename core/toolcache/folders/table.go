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
	"regexp"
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
	// Pick says what is kept when it takes more than a name (pick.go), with what Want
	// finds in the lockfiles.
	Pick func(root fs.FS, want wanted) (picker, error)
	Want func(name string, lock []byte) []string
	// Unit is how many directories deep a package is. Of a folder over its limits whole
	// packages are kept, or a tool takes half of one for all of it. 0: each file is one.
	Unit int
	// Mixed: the project's own may lie among what was fetched and cannot be told from it,
	// so no other project ever reads the folder. mine are lockfiles that say so.
	Mixed bool
	mine  *regexp.Regexp
	// Own: made from the project's code, so it is kept for one service alone, and no
	// other project ever reads it. Over its limits it is not kept at all.
	Own bool
	// Compiled: of dependencies, by the compiler and with the libraries of the image, so
	// it is kept apart by the recipe of the build as well.
	Compiled bool
	// Exact: the tool does not see that it was compiled for other versions or settings.
	// Only an archive of the same lockfiles is unpacked, and only of a folder that had
	// nothing of others in it one is made. Pair: with the folder next to it or not at all.
	Exact, Pair bool
	// Locks are the files that say what is in it, when they are not the tool's.
	Locks []string
	// Link allows a link out of the folder.
	Link func(name, to string) bool
}

// Tool is a tool with cache folders.
type Tool struct {
	ID      string
	Folders []Folder
	Locks   []string // files that say what is in the folders: names, or paths when there is a slash; not those with ! before them
	Line    string   // the instruction that mounts it in a Dockerfile
}

var jsLocks = []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"}

// Tools is the table. Where each folder is and what is in it: docs/36, D470.
var Tools = []Tool{
	{ID: "npm", Locks: []string{"package-lock.json", "npm-shrinkwrap.json"}, Line: "RUN --mount=type=cache,target=/root/.npm npm ci",
		Folders: []Folder{{ID: "npm", Env: "npm_config_cache", At: []string{".npm"}, Keep: []string{"_cacache"}, Pick: pickNpm}}},
	{ID: "pnpm", Locks: []string{"pnpm-lock.yaml"}, Line: "RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm install --frozen-lockfile",
		Folders: []Folder{{ID: "pnpm", At: []string{".local/share/pnpm/store", "pnpm/store", ".pnpm-store"}, Keep: []string{"v*"}, Skip: []string{"projects"}, Check: []string{"v*/index"}, Pick: pickPnpm, Mixed: true}}},
	{ID: "yarn", Locks: []string{"yarn.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/share/.cache/yarn yarn install --frozen-lockfile",
		Folders: []Folder{{ID: "yarn", Env: "YARN_CACHE_FOLDER", At: []string{".cache/yarn", "usr/local/share/.cache/yarn"}, Keep: []string{"v*"}, Check: []string{".yarn-metadata.json"}, Local: yarnLocal, Unit: 2},
			{ID: "yarn-berry", At: []string{".yarn/berry/cache", ".yarn/cache"}, Keep: []string{"*.zip"}, Pick: pickBerry}}},
	{ID: "bun", Locks: []string{"bun.lock", "bun.lockb"}, Line: "RUN --mount=type=cache,target=/root/.bun/install/cache bun install --frozen-lockfile",
		Folders: []Folder{{ID: "bun", Env: "BUN_INSTALL_CACHE_DIR", At: []string{".bun/install/cache"}, Skip: []string{"*.git", "@G@*", "@GH@*", "@T@*"}, Check: []string{"*.npm"}, Unit: 1}}}, // clones, and what is of git or a tarball
	{ID: "deno", Locks: []string{"deno.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/deno deno task build",
		Folders: []Folder{{ID: "deno", Env: "DENO_DIR", At: []string{".cache/deno", "deno-dir"}, Keep: []string{"npm", "remote", "deps"}, Check: []string{"registry.json", "remote/*", "deps/*"}, Unit: 3}}},
	{ID: "next", Locks: jsLocks, Line: "RUN --mount=type=cache,target=/app/.next/cache npm run build",
		Folders: []Folder{{ID: "next", At: []string{".next/cache"}, Project: true, Own: true}}},
	{ID: "webpack", Locks: jsLocks, Line: "RUN --mount=type=cache,target=/app/node_modules/.cache npm run build",
		Folders: []Folder{{ID: "webpack", At: []string{"node_modules/.cache"}, Project: true, Own: true}}},
	{ID: "cargo", Locks: []string{"Cargo.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/cargo/registry --mount=type=cache,target=/app/target cargo build --release --locked && cp target/release/app /app/bin",
		Folders: []Folder{{ID: "registry", Env: "CARGO_HOME/registry", At: []string{".cargo/registry", "cargo/registry"}, Keep: []string{"index", "cache"}, Skip: []string{"FETCH_HEAD", "-*"}, // a registry in a folder has no host before the -
			Check: []string{"config", "config.json"}},
			{ID: "git", Env: "CARGO_HOME/git", At: []string{".cargo/git", "cargo/git"}, Keep: []string{"db"}, Skip: []string{"FETCH_HEAD"}, Check: []string{"config"}, Unit: 2, Mixed: true}, // it names the address, with a login in it
			{ID: "target", Env: "CARGO_TARGET_DIR", At: []string{"target"}, Project: true, Keep: []string{"*/.fingerprint", "*/build", "*/deps", "*/*/.fingerprint", "*/*/build", "*/*/deps"}, Pick: pickCargo, Want: wantCargo, Own: true, Compiled: true}}},
	{ID: "uv", Locks: []string{"uv.lock", "requirements*.txt"}, Line: "RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev --link-mode=copy",
		Folders: []Folder{{ID: "uv", Env: "UV_CACHE_DIR", At: []string{".cache/uv", "uv-cache"}, Keep: []string{"archive-v*", "wheels-v*/pypi", "wheels-v*/index", "simple-v*", "sdists-v*/pypi", "sdists-v*/index"},
			Check: []string{"*.http", "*.rev", "*.msgpack", "*.rkyv"}, Pick: pickUv, Unit: 2}}},
	{ID: "pip", Locks: []string{"requirements*.txt", "pyproject.toml"}, Line: "RUN --mount=type=cache,target=/root/.cache/pip pip install -r requirements.txt",
		Folders: []Folder{{ID: "pip", Env: "PIP_CACHE_DIR", At: []string{".cache/pip", "pip-cache"}, Keep: []string{"http*"}, Check: []string{"*"}}}},
	{ID: "poetry", Locks: []string{"poetry.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/pypoetry poetry install --only main",
		Folders: []Folder{{ID: "poetry", Env: "POETRY_CACHE_DIR", At: []string{".cache/pypoetry"}, Keep: []string{"artifacts", "cache/repositories"}, Check: []string{"*"}, Pick: pickPoetry, Want: wantPoetry}}},
	{ID: "gradle", Locks: []string{"*.gradle", "*.gradle.kts", "gradle.lockfile", "libs.versions.toml", "gradle-wrapper.properties"}, Line: "RUN --mount=type=cache,target=/root/.gradle ./gradlew build",
		Folders: []Folder{{ID: "gradle", Env: "GRADLE_USER_HOME", At: []string{".gradle"}, Keep: []string{"caches/modules-*", "wrapper/dists"}, Skip: []string{"*.lock"}, Check: []string{"caches/modules-*/metadata-*"}},
			{ID: "gradle-caches", At: []string{".gradle/caches"}, Keep: []string{"modules-*"}, Skip: []string{"*.lock"}, Check: []string{"modules-*/metadata-*"}}}},
	{ID: "maven", Locks: []string{"pom.xml", "deps.edn", "project.clj"}, Line: "RUN --mount=type=cache,target=/root/.m2/repository mvn package",
		Folders: []Folder{{ID: "maven", At: []string{".m2/repository"}, Skip: mavenSkip, Check: mavenCheck, Local: mavenLocal, mine: mavenMine},
			{ID: "maven-home", At: []string{".m2"}, Keep: []string{"repository"}, Skip: mavenSkip, Check: mavenCheck, Local: mavenLocal, mine: mavenMine}}},
	{ID: "sbt", Locks: []string{"build.sbt", "build.properties", "plugins.sbt"}, Line: "RUN --mount=type=cache,target=/root/.cache/coursier sbt stage",
		Folders: []Folder{{ID: "coursier", Env: "COURSIER_CACHE/..", At: []string{".cache/coursier"}, Keep: []string{"v1/http*"}, Skip: []string{"*%40*", "*@*"}}, // a folder of an address with a login
			{ID: "ivy", At: []string{".ivy2"}, Keep: []string{"cache"}, Check: []string{"*.properties"}, Mixed: true}}},
	{ID: "go", Locks: []string{"go.sum"}, Line: "RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build go build -o /app .",
		Folders: []Folder{{ID: "mod", Env: "GOMODCACHE", At: []string{"go/pkg/mod"}, Keep: []string{"cache/download"}, Check: []string{"*.info"}},
			{ID: "go-build", Env: "GOCACHE", At: []string{".cache/go-build"}, Own: true}}},
	{ID: "nuget", Locks: []string{"packages.lock.json", "*.csproj", "*.fsproj", "Directory.Packages.props"}, Line: "RUN --mount=type=cache,target=/root/.nuget/packages dotnet publish -c Release -o /app",
		Folders: []Folder{{ID: "nuget", Env: "NUGET_PACKAGES", At: []string{".nuget/packages"}, Check: []string{".nupkg.metadata"}, Local: nugetLocal, Unit: 2}}},
	{ID: "composer", Locks: []string{"composer.lock"}, Line: "RUN --mount=type=cache,target=/tmp/cache composer install --no-dev",
		Folders: []Folder{{ID: "composer", Env: "COMPOSER_CACHE_DIR", At: []string{".cache/composer", ".composer/cache", "cache/composer", "tmp/cache"}, Keep: []string{"files", "repo/http*"}, Check: []string{"repo/*"}, Pick: pickComposer, Want: wantComposer}}},
	{ID: "bundler", Locks: []string{"Gemfile.lock"}, Line: "RUN --mount=type=cache,target=/usr/local/bundle/cache bundle install",
		Folders: []Folder{{ID: "gems", Env: "BUNDLE_USER_CACHE", At: []string{".bundle/cache"}, Keep: []string{"gems/rubygems.org.443.*"}}, // the name of another source's folder has its user, which can be a token
			{ID: "gem-home", At: []string{"usr/local/bundle/cache"}, Keep: []string{"*.gem"}, Pick: pickGems, Want: wantGems}}},
	{ID: "hex", Locks: []string{"mix.lock"}, Line: "RUN --mount=type=cache,target=/root/.hex/packages --mount=type=cache,target=/app/deps --mount=type=cache,target=/app/_build mix do deps.get --only prod + release --path /app/rel",
		Folders: []Folder{{ID: "hex-packages", At: []string{".hex/packages", ".cache/hex/packages"}},
			{ID: "hex", Env: "HEX_HOME", At: []string{".hex", ".cache/hex"}, Keep: []string{"packages"}},
			{ID: "deps", At: []string{"deps"}, Project: true, Pick: pickMixDeps, Want: wantPairs(mixHex), Locks: mixLocks, Own: true, Compiled: true, Exact: true, Pair: true},
			{ID: "build", At: []string{"_build"}, Project: true, Keep: []string{"*/lib/*"}, Pick: pickMixBuild, Want: wantPairs(mixHex), Locks: mixLocks, Link: mixLink, Own: true, Compiled: true, Exact: true, Pair: true}}},
	{ID: "rebar3", Locks: []string{"rebar.lock"}, Line: "RUN --mount=type=cache,target=/root/.cache/rebar3 --mount=type=cache,target=/app/_build rebar3 as prod release -o /app/rel",
		Folders: []Folder{{ID: "rebar3", At: []string{".cache/rebar3"}, Keep: []string{"hex"}},
			{ID: "build", At: []string{"_build"}, Project: true, Keep: []string{"default/lib/*"}, Pick: pickRebar, Want: wantPairs(rebarPkg), Locks: []string{"rebar.lock", "rebar.config", "rebar.config.script"}, Own: true, Compiled: true, Exact: true}}},
	{ID: "dart", Locks: []string{"pubspec.lock"}, Line: "RUN --mount=type=cache,target=/root/.pub-cache dart pub get",
		Folders: []Folder{{ID: "pub", Env: "PUB_CACHE", At: []string{".pub-cache"}, Keep: []string{"hosted", "hosted-hashes"}, Skip: []string{"*%40*", "*%64*"}, Check: []string{"*-versions.json"}, Unit: 3}}}, // as sbt's
}

// mixLocks: a dependency is compiled with the settings of the project too, and Mix does
// not see that one changed. config/runtime.exs is read when the program starts.
var mixLocks = []string{"mix.lock", "mix.exs", "config/*.exs", "!config/runtime.exs"}

// mavenMine: a repository in a folder is the project's own, and Maven writes only its name.
var mavenMine = regexp.MustCompile(`<url>\s*(file:|\$\{(project\.)?basedir)`)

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
	if strings.Count(dir, "/") != 1 { // <id>/<version>
		return false
	}
	b, err := readSmall(root, path.Join(dir, ".nupkg.metadata"))
	if err != nil {
		return true
	}
	var m struct{ Source string }
	_ = json.Unmarshal(b, &m)
	return !strings.HasPrefix(strings.ToLower(m.Source), "http")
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
// is not taken for a home of Maven. target can be relative to the work directory. Whose
// a folder of the project is, only its lockfile says: /app/target is Maven's as well,
// and _build is of Mix, rebar3 and others. nil: the first that could be.
func Find(target string, locks map[string]Lock) (Tool, Folder, bool) {
	target = "/" + strings.Trim(path.Clean(target), "/")
	var tool Tool
	var folder Folder
	longest := 0
	for _, t := range Tools {
		for _, f := range t.Folders {
			for _, at := range f.At {
				if l := locks[t.ID+"/"+f.ID]; locks != nil && f.Own && (l.Hash == NoLock || f.Want != nil && len(l.Want) == 0) {
					continue
				}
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

// Lock is what the lockfiles say of a folder.
type Lock struct {
	Hash string   // NoLock: there are none
	Want []string // what Pick needs of them
	// Mixed: they name what is the project's own, which cannot be told from the rest.
	Mixed bool
}

const mostWant = 200_000

// is says whether the file p is one of the locks.
func is(p string, locks []string) (yes bool) {
	for _, l := range locks {
		l, not := strings.CutPrefix(l, "!")
		at := strings.Split(p, "/")
		if ok, _ := path.Match(l, strings.Join(at[max(0, len(at)-1-strings.Count(l, "/")):], "/")); ok {
			yes = !not
		}
	}
	return yes
}

// Locks reads the lockfiles of every folder in a checkout, by "tool/folder". dir is not
// trusted: no link is followed.
func Locks(dir string) map[string]Lock {
	out := map[string]Lock{}
	sums := map[string][]string{} // tool/folder → "path hash"
	if root, err := os.OpenRoot(dir); err == nil {
		defer func() { _ = root.Close() }()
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
			var text []byte
			sum := ""
			for _, t := range Tools {
				for _, f := range t.Folders {
					locks := f.Locks
					if locks == nil {
						locks = t.Locks
					}
					if !is(p, locks) {
						continue
					}
					if sum == "" {
						text, sum = readLock(root, p)
					}
					id := t.ID + "/" + f.ID
					sums[id] = append(sums[id], p+" "+sum)
					l := out[id]
					if f.Want != nil && len(l.Want) < mostWant {
						l.Want = append(l.Want, f.Want(p, text)...)
					}
					l.Mixed = l.Mixed || f.mine != nil && f.mine.Match(text)
					out[id] = l
				}
			}
			return nil
		})
	}
	for _, t := range Tools {
		for _, f := range t.Folders {
			id := t.ID + "/" + f.ID
			l := out[id]
			if l.Hash = NoLock; len(sums[id]) > 0 {
				slices.Sort(sums[id])
				l.Hash = short(strings.Join(sums[id], "\n"))
			}
			slices.Sort(l.Want)
			l.Want = slices.Compact(l.Want)
			out[id] = l
		}
	}
	return out
}

func readLock(root *os.Root, p string) (text []byte, sum string) {
	f, err := root.Open(p)
	if err != nil {
		return nil, "unreadable"
	}
	defer func() { _ = f.Close() }()
	text, _ = io.ReadAll(io.LimitReader(f, mostLock))
	h := sha256.Sum256(text)
	return text, hex.EncodeToString(h[:])
}

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// NoLock stands for the lockfiles of a folder that has none.
const NoLock = "none"

// Whose is what keeps the archives of two builds apart.
type Whose struct {
	Arch   string
	Owner  string // who the build is of, and where it has the folder
	Recipe string // what says how it is built: a Dockerfile, a plan
}

// Key names an archive: group is what an older one may stand in for, and the last
// part says which versions are in it.
func Key(f Folder, w Whose, lock Lock) (group, exact string) {
	group, exact = f.ID+"/"+w.Arch, lock.Hash
	own := w.Owner
	if f.Compiled {
		own += "\n" + w.Recipe
	}
	if f.Exact { // no older one may
		own += "\n" + exact
	}
	if f.Own {
		group += "/" + short(own)
	} else if exact == NoLock { // "none" of two projects has nothing in common
		exact += "-" + short(own)
	}
	return group, exact
}
