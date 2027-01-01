package folders

import (
	"bytes"
	"crypto/md5"  //nolint:gosec // as Gradle does
	"crypto/sha1" //nolint:gosec // as Composer does
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"math/big"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// What of a folder is kept when its names alone do not say it: what a lockfile or the
// tool's own index calls fetched, never what this machine made. When in doubt an entry
// is left out, and the tool fetches or builds it again.

// wanted is what the lockfiles name (Lock.Want).
type wanted map[string]bool

// picker says whether an entry is kept. false for a directory: nothing below it is.
type picker func(name string, dir bool) bool

// ---- what lockfiles say ----

const tomlPackage = "[[package]]"

var (
	tomlName    = regexp.MustCompile(`(?m)^name = "([^"]+)"`)
	tomlVersion = regexp.MustCompile(`(?m)^version = "([^"]+)"`)
	tomlSource  = regexp.MustCompile(`(?m)^source = "`)
	poetryType  = regexp.MustCompile(`(?m)^type = "([^"]+)"`)
	poetryFile  = regexp.MustCompile(`\{file = "([^"]+)", hash = "sha256:([0-9a-f]{64})"`)
	mixHex      = regexp.MustCompile(`(?m)^\s*"([a-z0-9_]+)": \{:hex, :[^,]+, "([^"]+)"`)
	mixNeeds    = regexp.MustCompile(`\{:([a-z0-9_]+), "[^"]*", \[`)
	rebarPkg    = regexp.MustCompile(`\{<<"([^"]+)">>,\s*\{pkg,\s*<<"[^"]+">>,\s*<<"([^"]+)">>`)
	gemSpec     = regexp.MustCompile(`^    ([^ ]+) \(([^)]+)\)$`)
)

// wantCargo: "name version" of each crate that was fetched, "!name" of those that are
// code of this project: its own, a path dependency, a patch.
func wantCargo(_ string, lock []byte) (out []string) {
	for _, p := range strings.Split(string(lock), tomlPackage)[1:] {
		name, version := tomlName.FindStringSubmatch(p), tomlVersion.FindStringSubmatch(p)
		switch {
		case name == nil:
		case version == nil || !tomlSource.MatchString(p):
			out = append(out, "!"+name[1])
		default:
			out = append(out, name[1]+" "+version[1])
		}
	}
	return out
}

// wantPoetry: "file sha256" of packages from an index. One from git, a path or an address
// has a source of that type, and a wheel that was made of it can have the same name.
func wantPoetry(_ string, lock []byte) (out []string) {
	for _, p := range strings.Split(string(lock), tomlPackage)[1:] {
		if _, source, ok := strings.Cut(p, "[package.source]"); ok {
			if t := poetryType.FindStringSubmatch(source); t == nil || t[1] != "legacy" {
				continue
			}
		}
		for _, f := range poetryFile.FindAllStringSubmatch(p, -1) {
			out = append(out, f[1]+" "+f[2])
		}
	}
	return out
}

// wantComposer: the files of packages of a repository such as Packagist, which asks to be
// told of an install. One straight from a git repository or a folder has no such address.
// Composer names a file by its address, so a fork that was here before is another one.
func wantComposer(_ string, lock []byte) (out []string) {
	type pkg struct {
		Name   string
		Notify string `json:"notification-url"`
		Dist   struct{ Type, URL string }
	}
	var l struct {
		Packages []pkg
		Dev      []pkg `json:"packages-dev"`
	}
	_ = json.Unmarshal(lock, &l)
	for _, p := range append(l.Packages, l.Dev...) {
		if p.Notify != "" && p.Dist.Type != "path" && strings.HasPrefix(p.Dist.URL, "http") {
			sum := sha1.Sum([]byte(p.Dist.URL)) //nolint:gosec // Composer's name for it
			out = append(out, p.Name+"/"+hex.EncodeToString(sum[:]))
		}
	}
	return out
}

// wantGems: the gems of rubygems.org, and of no block that names another source as well.
func wantGems(_ string, lock []byte) (out []string) {
	fetched := false
	for _, l := range strings.Split(strings.ReplaceAll(string(lock), "\r", ""), "\n") {
		switch {
		case l != "" && l[0] != ' ':
			fetched = l == "GEM"
		case strings.HasPrefix(l, "  remote: "):
			fetched = fetched && strings.TrimSuffix(l, "/") == "  remote: https://rubygems.org"
		case fetched:
			if m := gemSpec.FindStringSubmatch(l); m != nil {
				out = append(out, m[1]+"-"+m[2]+".gem")
			}
		}
	}
	return out
}

// wantMix: "app version" of each package from Hex, and "app > dependency" of what it is
// compiled with.
func wantMix(name string, lock []byte) (out []string) {
	if path.Base(name) != "mix.lock" {
		return nil
	}
	for _, l := range strings.Split(string(lock), "\n") { // Mix writes one a line
		m := mixHex.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		out = append(out, m[1]+" "+m[2])
		for _, d := range mixNeeds.FindAllStringSubmatch(l, -1) {
			out = append(out, m[1]+" > "+d[1])
		}
	}
	return out
}

func wantPairs(re *regexp.Regexp) func(string, []byte) []string {
	return func(_ string, lock []byte) (out []string) {
		for _, m := range re.FindAllSubmatch(lock, -1) {
			out = append(out, string(m[1])+" "+string(m[2]))
		}
		return out
	}
}

// ---- downloads ----

// ofRegistry is where a registry of npm packages has a tarball: <name>/-/<name>-<version>.tgz,
// which GitLab writes as .../-/@scope/name-1.0.0.tgz. An archive of a repository and a
// tarball somewhere else have another address.
var ofRegistry = regexp.MustCompile(`^https?://[^?#]+/-/(?:@[^/?#]+/)?[^/?#]+-\d+\.\d+\.\d+[^/?#]*\.tgz(?:[?#]|$)`)

// pickNpm follows npm's index: its content has no names. Kept is what a registry sent:
// tarballs by their address, and what it says of a package, which is JSON. A tarball of
// this machine and a package made from git have a pacote: key.
func pickNpm(root fs.FS, _ wanted) (picker, error) {
	content, index := map[string]bool{}, map[string]bool{}
	dirs, err := fs.Glob(root, "_cacache/index-v*")
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := readSmall(root, p)
			if err != nil {
				return err
			}
			if login, err := hasLogin(bytes.NewReader(b), false); login || err != nil {
				return err
			}
			all, files := true, map[string][]string{}
			for _, l := range bytes.Split(b, []byte("\n")) {
				_, entry, ok := bytes.Cut(l, []byte("\t"))
				if !ok {
					continue
				}
				var e struct {
					Key, Integrity string
					Metadata       struct {
						ResHeaders map[string]any
					}
				}
				bad := json.Unmarshal(entry, &e) != nil
				from, fetched := strings.CutPrefix(e.Key, "make-fetch-happen:request-cache:")
				kind, _ := e.Metadata.ResHeaders["content-type"].(string)
				if bad || !fetched || !ofRegistry.MatchString(from) && !strings.Contains(kind, "json") {
					all = false
					break
				}
				files[e.Key] = contentPaths(e.Integrity) // the last one counts
			}
			if !all {
				return nil
			}
			index[p] = true
			for _, f := range files {
				for _, c := range f {
					content[c] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return func(name string, dir bool) bool {
		rest, _ := strings.CutPrefix(name, "_cacache/")
		switch {
		case strings.HasPrefix(rest, "index-v"):
			return dir || index[name]
		case strings.HasPrefix(rest, "content-v"):
			_, hash, _ := strings.Cut(rest, "/")
			return dir || content[hash]
		}
		return name == "_cacache"
	}, nil
}

// contentPaths is where cacache has what an integrity names, below content-v2.
func contentPaths(integrity string) (out []string) {
	for _, i := range strings.Fields(integrity) {
		algo, sum, _ := strings.Cut(i, "-")
		sum, _, _ = strings.Cut(sum, "?")
		b, err := base64.StdEncoding.DecodeString(sum)
		if h := hex.EncodeToString(b); err == nil && len(h) > 4 {
			out = append(out, algo+"/"+h[:2]+"/"+h[2:4]+"/"+h[4:])
		}
	}
	return out
}

// pickPnpm: index.db and what SQLite has next to it go together or not at all.
func pickPnpm(root fs.FS, _ wanted) (picker, error) {
	bad := map[string]bool{}
	dbs, err := fs.Glob(root, "v*/index.db*")
	if err != nil {
		return nil, err
	}
	for _, p := range dbs {
		f, err := root.Open(p)
		if err != nil {
			return nil, err
		}
		login, err := hasLogin(f, true)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		bad[path.Dir(p)] = bad[path.Dir(p)] || login
	}
	return func(name string, _ bool) bool {
		return !bad[path.Dir(name)] || !strings.HasPrefix(path.Base(name), "index.db")
	}, nil
}

// berryNpm: Yarn's zips say what they are of: name-npm-version-hash-checksum. What it
// made from a folder, git, an address or a patch has another word there.
var berryNpm = regexp.MustCompile(`-npm-\d+\.\d+\.\d+[^/]*-[0-9a-f]{10}-[0-9a-z]+\.zip$`)

func pickBerry(fs.FS, wanted) (picker, error) {
	return func(name string, dir bool) bool { return dir || berryNpm.MatchString(name) }, nil
}

// yarnLocal: Yarn 1 writes where a package came from.
func yarnLocal(root fs.FS, dir string) bool {
	if strings.Count(dir, "/") != 1 {
		return false
	}
	about := slices.Concat(glob(root, dir+"/node_modules/*/.yarn-metadata.json"), glob(root, dir+"/node_modules/@*/*/.yarn-metadata.json"))
	if len(about) != 1 {
		return true
	}
	b, err := readSmall(root, about[0])
	var m struct {
		Remote struct{ Type, Reference, Resolved string }
	}
	if err != nil || json.Unmarshal(b, &m) != nil {
		return true
	}
	from := m.Remote.Reference
	if from == "" {
		from = m.Remote.Resolved
	}
	return m.Remote.Type != "tarball" || !ofRegistry.MatchString(from)
}

func glob(root fs.FS, pattern string) []string {
	out, _ := fs.Glob(root, pattern)
	return out
}

// pickUv keeps an unpacked wheel only when one from an index leads to it: those that uv
// built, of its own or for this image, lie among them, and nothing else says so. An
// index can be a folder too; uv then has a .rev where it has an .http of an answer.
func pickUv(root fs.FS, _ wanted) (picker, error) {
	linked, local := map[string]bool{}, map[string]bool{}
	for _, dir := range glob(root, "wheels-v*/index/*/*") {
		local[dir] = len(glob(root, dir+"/*.rev")) > 0
	}
	in := func(name string) bool {
		for d := name; d != "."; d = path.Dir(d) {
			if local[d] {
				return true
			}
		}
		return false
	}
	for _, dir := range slices.Concat(glob(root, "wheels-v*/pypi"), glob(root, "wheels-v*/index")) {
		err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Type() != fs.ModeSymlink || in(p) {
				return err
			}
			to, err := readLink(root, p)
			linked[path.Base(to)] = true
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return func(name string, dir bool) bool {
		if strings.HasPrefix(name, "archive-v") {
			parts := strings.Split(name, "/")
			return len(parts) == 1 || linked[parts[1]]
		}
		return !dir || !local[name]
	}, nil
}

// bunPackage: Bun's name of what a registry sent. Of git, GitHub and a tarball it is
// @G@, @GH@ and @T@, with a patch of the project it ends in _patch_hash=, compiled
// sources are in @t@, and links has all of those again.
var bunPackage = regexp.MustCompile(`^[^@/]+@\d[^/]*$`)

func pickBun(fs.FS, wanted) (picker, error) {
	return func(name string, dir bool) bool {
		parts := strings.Split(name, "/")
		if strings.HasPrefix(parts[0], "@") && strings.Count(parts[0], "@") == 1 { // @scope/name@1.0.0
			if len(parts) == 1 {
				return dir
			}
			parts = parts[1:]
		}
		return bunPackage.MatchString(parts[0]) && !strings.Contains(parts[0], "_patch_hash=") || len(parts) == 1 && !dir && strings.HasSuffix(name, ".npm")
	}, nil
}

// pickPip: pip names an answer by a hash of its address, and has its headers in it. PyPI
// puts some of its own in each; what comes without can be from anywhere.
func pickPip(root fs.FS, _ wanted) (picker, error) {
	return func(name string, dir bool) bool {
		if dir {
			return true
		}
		b, err := readSmall(root, strings.TrimSuffix(name, ".body"))
		return err == nil && bytes.Contains(bytes.ToLower(b), []byte("x-pypi-"))
	}, nil
}

// ---- Maven ----

var (
	mavenRepo   = regexp.MustCompile(`(?s)<(?:repository|pluginRepository|mirror)>(.*?)</(?:repository|pluginRepository|mirror)>`)
	mavenID     = regexp.MustCompile(`<id>\s*([^<\s]+)\s*</id>`)
	mavenURL    = regexp.MustCompile(`<url>\s*([^<\s]+)\s*</url>`)
	mavenAbout  = regexp.MustCompile(`^maven-metadata-(.+?)\.xml(?:\.\w+)?$`)
	mavenKnown  = []string{"central", "clojars", mavenKey("central", "https://repo.maven.apache.org/maven2")}
	mavenIsFile = []string{".pom", ".jar", ".module", ".war", ".aar", ".zip"}
)

// mavenKey is how Maven calls a repository since 3.10: by its address as well.
func mavenKey(id, address string) string {
	sum := sha1.Sum([]byte(address)) //nolint:gosec // Maven's name for it
	return id + "-" + hex.EncodeToString(sum[:])
}

// wantMaven: the ids of repositories on the internet. Maven writes only the id of where a
// file came from, and one can be a folder of the project.
func wantMaven(_ string, pom []byte) (out []string) {
	for _, m := range mavenRepo.FindAllSubmatch(pom, -1) {
		id, url := mavenID.FindSubmatch(m[1]), mavenURL.FindSubmatch(m[1])
		if id == nil {
			continue
		}
		if url != nil && (bytes.HasPrefix(url[1], []byte("https://")) || bytes.HasPrefix(url[1], []byte("http://"))) {
			bare := strings.TrimSuffix(string(url[1]), "/")
			out = append(out, string(id[1]), mavenKey(string(id[1]), bare), mavenKey(string(id[1]), bare+"/"))
		} else {
			out = append(out, "!"+string(id[1]))
		}
	}
	return out
}

// pickMaven leaves out each version of an artifact that did not come from a known
// repository. Maven writes where each file came from in _remote.repositories, with
// nothing after ">" for one that `mvn install` made. Gradle's publishToMavenLocal leaves
// that file as it was, and both list the version in maven-metadata-local.xml.
func pickMaven(root fs.FS, want wanted) (picker, error) {
	known := func(id string) bool { return (want[id] || slices.Contains(mavenKnown, id)) && !want["!"+id] }
	return func(name string, dir bool) bool {
		if !dir {
			m := mavenAbout.FindStringSubmatch(path.Base(name))
			return m == nil || known(m[1])
		}
		if !slices.ContainsFunc(names(root, name), func(f string) bool {
			return f == "_remote.repositories" || slices.Contains(mavenIsFile, path.Ext(f))
		}) {
			return true
		}
		if own, _ := readSmall(root, path.Join(path.Dir(name), "maven-metadata-local.xml")); bytes.Contains(own, []byte("<version>"+path.Base(name)+"</version>")) {
			return false
		}
		b, err := readSmall(root, path.Join(name, "_remote.repositories"))
		if err != nil {
			return false
		}
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if l == "" || l[0] == '#' {
				continue
			}
			if _, id, ok := strings.Cut(strings.TrimSuffix(l, "="), ">"); !ok || !known(id) {
				return false
			}
		}
		return true
	}, nil
}

func pickPoetry(root fs.FS, want wanted) (picker, error) { // the folders there are hashes of an address
	files := map[string]bool{}
	for w := range want {
		name, _, _ := strings.Cut(w, " ")
		files[name] = true
	}
	return func(name string, dir bool) bool {
		if dir || !strings.HasPrefix(name, "artifacts/") {
			return true
		}
		if !files[path.Base(name)] {
			return false
		}
		f, err := root.Open(name)
		if err != nil {
			return false
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		_, err = io.Copy(h, f)
		return err == nil && want[path.Base(name)+" "+hex.EncodeToString(h.Sum(nil))]
	}, nil
}

// pickGo: a module that Go fetched straight from a repository has that one's address in
// its .info, and the clone is in cache/vcs under the same address. An answer of a proxy can
// have an address too, and one without says nothing when there are clones.
func pickGo(root fs.FS, _ wanted) (picker, error) {
	clones := map[string]bool{}
	for _, p := range glob(root, "cache/vcs/*.info") {
		b, err := readSmall(root, p)
		if err != nil {
			return nil, err
		}
		_, address, _ := strings.Cut(strings.TrimSpace(string(b)), ":") // git3:https://...
		clones[address] = true
	}
	return func(name string, dir bool) bool {
		if dir || len(clones) == 0 || path.Base(path.Dir(name)) != "@v" {
			return true
		}
		b, err := readSmall(root, strings.TrimSuffix(name, path.Ext(name))+".info")
		var v struct{ Origin struct{ URL string } }
		return err == nil && json.Unmarshal(b, &v) == nil && v.Origin.URL != "" && !clones[v.Origin.URL]
	}, nil
}

// pickGradle: the wrapper names the folder of a distribution by its address (PathAssembler:
// the MD5 in base 36). A company's own has its settings in it, with logins.
func pickGradle(fs.FS, wanted) (picker, error) {
	return func(name string, _ bool) bool {
		p := strings.Split(name, "/")
		if p[0] != "wrapper" || len(p) < 4 {
			return true
		}
		sum := md5.Sum([]byte("https://services.gradle.org/distributions/" + p[2] + ".zip")) //nolint:gosec // Gradle's name for it
		return p[3] == new(big.Int).SetBytes(sum[:]).Text(36)
	}, nil
}

func pickComposer(_ fs.FS, want wanted) (picker, error) {
	return func(name string, _ bool) bool {
		parts := strings.Split(name, "/")
		if parts[0] != "files" || len(parts) < 4 {
			return true
		}
		sum, _, _ := strings.Cut(parts[3], ".")
		return want[parts[1]+"/"+parts[2]+"/"+sum]
	}, nil
}

func pickGems(_ fs.FS, want wanted) (picker, error) {
	return func(name string, dir bool) bool { return !dir && want[name] }, nil
}

// ---- compiled dependencies ----

var (
	unitHash = regexp.MustCompile(`^(.+)-([0-9a-f]{16})$`)
	fileHash = regexp.MustCompile(`-([0-9a-f]{16})(?:\.|$)`)
	crateDir = regexp.MustCompile(`[/\\]registry[/\\][^/\\\s]+[/\\][^/\\\s]+[/\\]([^/\\\s]+)[/\\]`)
)

// pickCargo keeps of a target folder what belongs to dependencies, as Swatinem/rust-cache
// does (README, "Cache Details"): not the project's own crates and path dependencies, so
// Cargo always builds those, nor programs, examples and incremental. Cargo has two
// layouts: .fingerprint, build and deps with a hash in each name, and since 1.100
// build/<crate>/<hash>/. The .d files name the sources, and with them the version: what
// Cargo.lock no longer has goes.
func pickCargo(root fs.FS, want wanted) (picker, error) {
	crates, dirs := map[string]bool{}, map[string]bool{}
	for w := range want {
		if name, version, ok := strings.Cut(w, " "); ok && !want["!"+name] {
			crates[name], dirs[name+"-"+version] = true, true
		}
	}
	gone := func(d string) bool { // whether a .d file names a version that is not in the lockfile, or other sources
		b, err := readSmall(root, d)
		if err != nil || changeable(b) {
			return true
		}
		for _, m := range crateDir.FindAllSubmatch(b, -1) {
			if !dirs[string(m[1])] {
				return true
			}
		}
		return false
	}
	keep := map[string]bool{}
	profile := func(p string) error {
		units := map[string]string{} // hash → crate
		for _, u := range names(root, p+"/.fingerprint") {
			if m := unitHash.FindStringSubmatch(u); m != nil && crates[m[1]] {
				units[m[2]] = m[1]
			}
		}
		vendored := map[string]bool{} // crates whose build script's results go as well: no .d is next to those
		for _, d := range slices.Concat(glob(root, p+"/deps/*.d"), glob(root, p+"/build/*/*.d")) {
			if m := fileHash.FindStringSubmatch(path.Base(d)); m != nil && units[m[1]] != "" && gone(d) {
				if b, err := readSmall(root, d); err != nil || changeable(b) {
					vendored[units[m[1]]] = true
				}
				delete(units, m[1])
			}
		}
		for hash, crate := range units {
			if vendored[crate] {
				delete(units, hash)
			}
		}
		for hash, crate := range units {
			keep[p+"/.fingerprint/"+crate+"-"+hash], keep[p+"/build/"+crate+"-"+hash] = true, true
		}
		for _, f := range names(root, p+"/deps") {
			if m := fileHash.FindStringSubmatch(f); m != nil && units[m[1]] != "" {
				keep[p+"/deps/"+f] = true
			}
		}
		for crate := range crates {
			own := slices.ContainsFunc(glob(root, p+"/build/"+crate+"/*/out/*.d"), func(d string) bool { b, err := readSmall(root, d); return err != nil || changeable(b) })
			for _, hash := range names(root, p+"/build/"+crate) {
				u := p + "/build/" + crate + "/" + hash
				keep[u] = !own && !slices.ContainsFunc(glob(root, u+"/out/*.d"), gone)
			}
		}
		return nil
	}
	var profiles []string
	for _, pattern := range []string{"*", "*/*"} { // target/release, target/<triple>/release
		for _, p := range glob(root, pattern) {
			n := names(root, p)
			if slices.Contains(n, "deps") || slices.Contains(n, "build") || slices.Contains(n, ".fingerprint") {
				if slices.ContainsFunc(profiles, func(o string) bool { return strings.HasPrefix(p, o+"/") }) {
					continue // release/build has a crate called build
				}
				profiles = append(profiles, p)
				if err := profile(p); err != nil {
					return nil, err
				}
			}
		}
	}
	return func(name string, dir bool) bool {
		for _, p := range profiles {
			rest, ok := strings.CutPrefix(name, p+"/")
			if !ok {
				continue
			}
			parts := strings.Split(rest, "/")
			at := p + "/" + strings.Join(parts[:min(len(parts), 2)], "/")
			if len(parts) < 2 {
				return dir
			}
			if parts[0] == "build" && crates[parts[1]] { // the new layout
				return len(parts) == 2 && dir || len(parts) > 2 && keep[at+"/"+parts[2]]
			}
			return keep[at]
		}
		return dir
	}, nil
}

// changeable: a .d file names a source that is not from Cargo's own folders, which nobody
// edits, nor made by a build script. Cargo.lock calls a crate in vendor/ one of the
// registry, and Cargo sees a change in it by the time of the files alone.
func changeable(d []byte) bool {
	text := strings.ReplaceAll(strings.ReplaceAll(string(d), `\ `, "_"), `\`, "/")
	for _, l := range strings.Split(text, "\n") {
		_, from, ok := strings.Cut(l, ": ")
		if !ok || strings.HasPrefix(l, "#") {
			continue
		}
		for _, p := range strings.Fields(from) {
			fetched := strings.Contains(p, "/registry/src/") || strings.Contains(p, "/git/checkouts/")
			built := strings.Contains(p, "/build/") && strings.Contains(p, "/out/")
			if !fetched && !built {
				return true
			}
		}
	}
	return false
}

func names(root fs.FS, dir string) (out []string) {
	es, _ := fs.ReadDir(root, dir)
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

var appVersion = regexp.MustCompile(`\{\s*vsn\s*,\s*"([^"]*)"`)

func lockedVersions(want wanted) map[string]string {
	out := map[string]string{}
	for w := range want {
		if app, version, _ := strings.Cut(w, " "); !strings.HasPrefix(version, "> ") {
			out[app] = version
		}
	}
	return out
}

// apps keeps of folders of Erlang applications those of the lockfile, in its version:
// name is where an application is, "" when it is none. ok looks at one.
func apps(where func(name string) (app, dir string), want wanted, ok func(app, version, dir string) bool) picker {
	versions, seen := lockedVersions(want), map[string]bool{}
	return func(name string, isDir bool) bool {
		app, dir := where(name)
		if app == "" {
			return isDir
		}
		if _, known := seen[dir]; !known {
			v, locked := versions[app]
			seen[dir] = locked && ok(app, v, dir)
		}
		return seen[dir]
	}
}

// compiledApp: it was compiled from that version, and all of it is here: no link leads
// to where an empty machine has nothing.
func compiledApp(root fs.FS, link func(name, to string) bool) func(app, version, dir string) bool {
	return func(app, version, dir string) bool {
		b, err := readSmall(root, dir+"/ebin/"+app+".app")
		m := appVersion.FindSubmatch(b)
		if err != nil || m == nil || string(m[1]) != version {
			return false
		}
		return fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Type() != fs.ModeSymlink {
				return err
			}
			to, err := readLink(root, p)
			if err == nil && inside(p, to, "") == "" && (link == nil || !link(p, to)) {
				err = errBad
			}
			return err
		}) == nil
	}
}

// pickMixBuild: _build/<environment>/lib/<dependency> of packages from Hex. Mix before
// 1.20 takes what it finds for right (Mix.Dep.Loader looks for .mix/compile.fetch and
// not at the lockfile), so the version is compared here, and no project's own is kept.
// Nor one that was compiled with a dependency that is not from Hex: when that one changes,
// Mix does not compile it again.
func pickMixBuild(root fs.FS, want wanted) (picker, error) {
	needs := map[string][]string{}
	for w := range want {
		if app, dep, ok := strings.Cut(w, " > "); ok {
			needs[app] = append(needs[app], dep)
		}
	}
	whole, seen := compiledApp(root, mixLink), map[string]bool{}
	var good func(app, version, dir string) bool
	versions := lockedVersions(want)
	good = func(app, version, dir string) bool {
		if yes, ok := seen[dir]; ok {
			return yes
		}
		seen[dir] = true // for one that needs itself by way of others
		yes := whole(app, version, dir)
		for _, dep := range needs[app] {
			at := path.Join(path.Dir(dir), dep)
			if _, err := fs.Lstat(root, at); err == nil && yes { // else an optional one that is not used
				v, locked := versions[dep]
				yes = locked && good(dep, v, at)
			}
		}
		seen[dir] = yes
		return yes
	}
	return apps(func(name string) (string, string) {
		p := strings.Split(name, "/")
		if len(p) < 3 || p[1] != "lib" {
			return "", ""
		}
		return p[2], strings.Join(p[:3], "/")
	}, want, good), nil
}

// pickMixDeps: the sources next to it, without clones, which have a login in them.
func pickMixDeps(root fs.FS, want wanted) (picker, error) {
	return apps(func(name string) (string, string) {
		app, _, _ := strings.Cut(name, "/")
		return app, app
	}, want, func(_, version, dir string) bool {
		b, err := readSmall(root, dir+"/hex_metadata.config")
		return err == nil && bytes.Contains(b, []byte(`{<<"version">>,<<"`+version+`">>}`))
	}), nil
}

// pickRebar: _build/default/lib/<dependency> of packages from Hex, and what rebar3 knows
// of them (the .dag says which compiler it was: another one builds all again).
func pickRebar(root fs.FS, want wanted) (picker, error) {
	in := apps(func(name string) (string, string) {
		p := strings.Split(name, "/")
		if len(p) < 3 {
			return "", ""
		}
		return p[2], strings.Join(p[:3], "/")
	}, want, compiledApp(root, nil))
	own := len(glob(root, "*/checkouts/*")) > 0 // code of the project that the others can be compiled with, and no key has it
	return func(name string, dir bool) bool {
		if own {
			return false
		}
		if strings.HasPrefix(name, "default/lib/.rebar3") {
			return dir || path.Base(name) == "source_apps.dag"
		}
		return in(name, dir)
	}, nil
}

// mixLink: Mix links what a dependency has next to its sources: priv, include and src.
func mixLink(name, to string) bool {
	p := strings.Split(name, "/")
	return len(p) == 4 && p[1] == "lib" && slices.Contains([]string{"priv", "include", "src"}, p[3]) && to == "../../../../deps/"+p[2]+"/"+p[3]
}

func readLink(root fs.FS, name string) (string, error) {
	to, err := fs.ReadLink(root, name)
	return filepath.ToSlash(to), err
}

func readSmall(root fs.FS, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, 8<<20))
}
