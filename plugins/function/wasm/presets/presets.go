// Package presets compiles a function's source files to a WebAssembly
// component for f/wasm: one toolchain image per language, and a Dockerfile
// that runs it over the files. It also reads what the compilers print.
//
// The build of a user's code runs in the builder's container and nowhere
// else. What it leaves is read as untrusted input.
package presets

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed all:files
var embedded embed.FS

// File is one source file of a function; Path is relative, with slashes.
type File struct {
	Path    string
	Content []byte
}

// Language is one that Kild compiles to WebAssembly.
type Language struct {
	ID, Label string
	Runtime   string           // for the capabilities: "rust 1.100"
	Ext       []string         // what the entry may end in
	Image     string           // default base image, pinned by digest
	Download  map[string]int64 // GOARCH -> about how many bytes Get downloads

	starter   string   // its starter's entry
	manifest  string   // the dependency file
	locks     []string // any of these pins what the manifest asks for
	lockTool  string   // writes the first of them
	toolchain func(d *dockerfile)
}

// Languages in the order in which they are offered.
var Languages = []Language{
	{
		ID: "rust", Label: "Rust", Runtime: "rust 1.100", Ext: []string{".rs"},
		Image:    "docker.io/library/rust:1.100-slim-trixie@sha256:bdf548b9314415469f081d13981d641e7720fb716ca288af2006993cdf8fd819",
		Download: map[string]int64{"amd64": 361_000_000, "arm64": 321_000_000},
		starter:  "src/main.rs", manifest: "Cargo.toml", locks: []string{"Cargo.lock"}, lockTool: "cargo generate-lockfile", toolchain: rustToolchain,
	},
	{
		ID: "go", Label: "Go", Runtime: "go 1.27", Ext: []string{".go"},
		Image:    "docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa",
		Download: map[string]int64{"amd64": 110_000_000, "arm64": 106_000_000},
		starter:  "function.go", manifest: "go.mod", locks: []string{"go.sum"}, lockTool: "go mod tidy", toolchain: goToolchain,
	},
	{
		ID: "javascript", Label: "JavaScript or TypeScript", Runtime: "starlingmonkey (componentize-js 0.25)", Ext: []string{".ts", ".tsx", ".mts", ".js", ".jsx", ".mjs"},
		Image:    "docker.io/library/node:24-bookworm-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202",
		Download: map[string]int64{"amd64": 204_000_000, "arm64": 200_000_000},
		starter:  "function.ts", manifest: "package.json", locks: []string{"package-lock.json", "npm-shrinkwrap.json"}, lockTool: "npm install", toolchain: javascriptToolchain,
	},
	{
		ID: "python", Label: "Python", Runtime: "python 3.15", Ext: []string{".py"},
		Image:    "docker.io/library/python:3.15.2-slim@sha256:08a4c22c92b79ec821a7ad49768480039ee5b7accac3955228e75366e30abc8e",
		Download: map[string]int64{"amd64": 70_900_000, "arm64": 71_200_000},
		starter:  "main.py", manifest: "requirements.txt", toolchain: pythonToolchain,
	},
}

// Of is the language called id; nil when there is none.
func Of(id string) *Language {
	for i := range Languages {
		if Languages[i].ID == id {
			return &Languages[i]
		}
	}
	return nil
}

// IDs are the languages' ids, in their order.
func IDs() []string {
	var out []string
	for _, l := range Languages {
		out = append(out, l.ID)
	}
	return out
}

// goBase is what componentize-go runs on: it needs glibc, which the small Go image (Alpine) has not.
const goBase = "docker.io/library/debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c"

// componentizeGo is the release file of each architecture and its SHA-256.
var componentizeGo = [][2]string{
	{"amd64", "51083f38c1a4b50887e6e53b94aa14fe3b55c3f18faaee0c47c7f136f7417486"},
	{"arm64", "6f771e0da7a90688af541567712ee585bf7f5a2444344a37e91c35d562bc985a"},
}

const componentizeGoURL = "https://github.com/bytecodealliance/componentize-go/releases/download/v0.5.4/componentize-go-linux-"

type dockerfile struct {
	strings.Builder
	base string
}

func (d *dockerfile) line(format string, a ...any) { _, _ = fmt.Fprintf(d, format+"\n", a...) }

// argBytes is how much of a file goes into one line: BuildKit refuses a line over
// 65,535 bytes (Base64 makes it a third longer), Linux an argument over 128 KiB.
const argBytes = 45_000

// put writes files of Kild's own: path, content, path, content... Base64, so
// that nothing in them means anything to Docker or the shell.
func (d *dockerfile) put(kv ...string) {
	var run strings.Builder
	flush := func() {
		if run.Len() > 0 {
			d.line("RUN %s", run.String())
			run.Reset()
		}
	}
	var dirs []string
	for i := 0; i < len(kv); i += 2 {
		dirs = append(dirs, "'"+path.Dir(kv[i])+"'")
	}
	slices.Sort(dirs)
	run.WriteString("mkdir -p " + strings.Join(slices.Compact(dirs), " "))
	for i := 0; i < len(kv); i += 2 {
		to := ">"
		for rest := []byte(kv[i+1]); len(rest) > 0 || to == ">"; to = ">>" {
			part := rest[:min(len(rest), argBytes)]
			rest = rest[len(part):]
			step := fmt.Sprintf("echo '%s' | base64 -d %s '%s'", base64.StdEncoding.EncodeToString(part), to, kv[i])
			if run.Len()+len(step) > argBytes*3/2 {
				flush()
			}
			if run.Len() > 0 {
				step = " \\\n && " + step
			}
			run.WriteString(step)
		}
	}
	flush()
}

// embed is a file of files/.
func file(name string) string {
	b, err := embedded.ReadFile("files/" + name)
	if err != nil {
		panic(err) // embedded
	}
	return string(b)
}

// tree lists the files under files/<root> as put wants them, in the folder to.
func tree(root, to string) (kv []string) {
	for _, f := range folder(root) {
		kv = append(kv, path.Join(to, f.Path), string(f.Content))
	}
	return kv
}

// Toolchain is the Dockerfile of a language's toolchain image, on the base
// image; it has nothing of a user's. "" for a language that does not exist.
//
// /kild/seed is what every function's cache mount starts with: a mount hides
// what the image has at its place, so it is copied in when the mount is empty.
func Toolchain(id, base string) string {
	l := Of(id)
	if l == nil {
		return ""
	}
	d := &dockerfile{base: base}
	d.line("# Kild's %s toolchain for WebAssembly functions.", l.Label)
	l.toolchain(d)
	return d.String()
}

// warm builds the starter in the cache's folder, so that its dependencies are there, and keeps that as the seed.
func (d *dockerfile) warm(id, build string) {
	d.put(tree(id+"/starter", "/kild/warm")...)
	d.line("RUN mkdir -p /kild/cache && cd /kild/warm && %s \\\n && cd /kild && rm -rf /kild/warm && mv /kild/cache /kild/seed", build)
}

func rustToolchain(d *dockerfile) {
	d.line("FROM %s", d.base)
	d.line("RUN rustup target add wasm32-wasip2")
	d.line("WORKDIR /kild")
	d.line("ENV CARGO_HOME=/kild/cache/cargo CARGO_TARGET_DIR=/kild/cache/target")
	d.warm("rust", "CARGO_INCREMENTAL=0 cargo build --locked --release --target wasm32-wasip2")
}

func goToolchain(d *dockerfile) {
	d.line("FROM %s AS go", d.base)
	for _, c := range componentizeGo {
		d.line("FROM scratch AS tool-%s\nADD --checksum=sha256:%s %s%s.tar.gz /componentize-go.tar.gz", c[0], c[1], componentizeGoURL, c[0])
	}
	// BuildKit sets TARGETARCH for a FROM by itself, and builds only the stage it names.
	d.line("FROM tool-${TARGETARCH} AS tool")
	d.line("FROM %s", goBase)
	d.line("COPY --from=go /usr/local/go /usr/local/go")
	d.line("COPY --from=go /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt")
	d.line("COPY --from=tool /componentize-go.tar.gz /tmp/")
	d.line("RUN tar -xzf /tmp/componentize-go.tar.gz -C /usr/local/bin componentize-go && chmod 755 /usr/local/bin/componentize-go && rm /tmp/componentize-go.tar.gz") // 0644 in the archive
	d.line("WORKDIR /kild")
	d.line("ENV PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin GOTOOLCHAIN=local GOPATH=/kild/cache/go GOMODCACHE=/kild/cache/mod GOCACHE=/kild/cache/build")
	d.warm("go", `GOFLAGS='-trimpath -buildvcs=false -tags=timetzdata' && export GOFLAGS && go mod download && componentize-go build -o /tmp/warm.wasm && rm /tmp/warm.wasm`)
}

func javascriptToolchain(d *dockerfile) {
	d.line("FROM %s", d.base)
	d.line("WORKDIR /kild")
	d.put(append(tree("wit", "/kild/wit"),
		"/kild/tool/package.json", file("javascript/package.json"),
		"/kild/tool/package-lock.json", file("javascript/package-lock.json"))...)
	d.line("RUN cd /kild/tool && npm ci --ignore-scripts --no-audit --no-fund && rm -rf /root/.npm && cd node_modules && rm -rf %s", strings.Join(unusedModules, " "))
}

// unusedModules came with componentize-js for what Kild does not do: other engines and versions of
// it, and translating a component back to JavaScript. They are two thirds of the image's own part.
var unusedModules = []string{
	"binaryen", "typescript", "@typescript", "typescript-compiler-api", "rolldown", "@rolldown", "componentize-qjs", "@andreiltd",
	"@bytecodealliance/componentize-js-0-19-3", "@bytecodealliance/preview3-shim",
	"@bytecodealliance/componentize-js/lib/nightmonkey",
	"@bytecodealliance/componentize-js/lib/starlingmonkey_embedding.debug.wasm",
	"@bytecodealliance/componentize-js/lib/starlingmonkey_embedding_*.wasm",
	"@bytecodealliance/componentize-js/lib/starlingmonkey_ics.wevalcache",
}

func pythonToolchain(d *dockerfile) {
	d.line("FROM %s", d.base)
	d.line("WORKDIR /kild")
	d.put(append(tree("wit", "/kild/wit"), "/kild/tool.txt", file("python/tool.txt"))...)
	d.line("RUN pip install --no-cache-dir --no-deps --only-binary=:all: --require-hashes --disable-pip-version-check --root-user-action=ignore -r /kild/tool.txt")
	// componentize-py keeps the CPython it compiled to machine code in Wasmtime's cache.
	d.line("ENV XDG_CACHE_HOME=/kild/cache")
	d.put("/kild/warm/app.py", warmPython)
	d.line("RUN mkdir -p /kild/cache && cd /kild/warm && componentize-py -d /kild/wit -w kild:preset/function --no-default-registries componentize app -o /tmp/warm.wasm \\\n && cd /kild && rm -rf /kild/warm /tmp/warm.wasm && mv /kild/cache /kild/seed")
}

const warmPython = "from wit.exports.wasi.http_v0_2 import incoming_handler\n\n\n@incoming_handler.guest\nclass Handler:\n    def handle(self, request, response_out):\n        pass\n"

// Options of one compile.
type Options struct {
	Toolchain  string // image reference with digest
	Entry      string
	Files      []File
	CacheKey   string        // names this function's cache mount, hard to guess; "": no cache
	CacheBytes int64         // a cache mount over it is emptied before the build; 0: no limit
	CacheAge   time.Duration // one not emptied for longer than this is, too; 0: no limit
	MemoryMB   int
	LogBytes   int64
	Try        string // new for every compile: BuildKit remembers a RUN that ended well, and one whose downloads failed ends well too
}

var (
	safePath = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	safeKey  = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)
	safeRef  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)
)

// Build is the Dockerfile that compiles a function on its toolchain image. The
// files are beside it, in files/. What a user wrote gets into it in two places
// only: the entry's name (safePath) and whether well-known files are there.
//
// Its image has /kild-function/out and /kild-function/code, and app.wasm when it
// worked. The build itself fails only when the machine does.
func Build(id string, o Options) (string, error) {
	l := Of(id)
	switch {
	case l == nil:
		return "", fmt.Errorf("%q is not a language that Kild compiles to WebAssembly: use %s", id, strings.Join(IDs(), ", "))
	case !safeRef.MatchString(o.Toolchain):
		return "", fmt.Errorf("the toolchain image %q is not an image reference", o.Toolchain)
	case !safeKey.MatchString(o.Try):
		return "", fmt.Errorf("the name of this compile has characters it cannot have: use letters, digits, _ and -")
	case !safeKey.MatchString(o.CacheKey):
		return "", fmt.Errorf("the cache key has characters it cannot have: use letters, digits, _ and -")
	}
	for _, c := range Check(id, o.Entry, o.Files) {
		if c.Severity == severityError {
			return "", fmt.Errorf("%s", strings.TrimSpace(c.Message+" "+c.Hint))
		}
	}
	d := &dockerfile{}
	d.line("# A %s function, compiled to a WebAssembly component.", l.Label)
	d.line("FROM %s AS build\nWORKDIR /kild", o.Toolchain)

	memory := max(o.MemoryMB, 256)
	env := []string{
		"KILD_ENTRY='" + o.Entry + "'",
		fmt.Sprintf("KILD_MEMORY_MB=%d", memory),
		fmt.Sprintf("KILD_LOG_BYTES=%d", max(o.LogBytes, 4096)),
		fmt.Sprintf("KILD_CACHE_KB=%d", (o.CacheBytes+1023)/1024),
		fmt.Sprintf("KILD_CACHE_SECONDS=%d", int64(o.CacheAge/time.Second)),
		"KILD_TOOLCHAIN=" + hash(o.Toolchain),
		"KILD_TRY=" + o.Try,
	}
	put := []string{"/kild/run/compile.sh", file("compile.sh")}
	switch id {
	case "rust":
		c := rustCrate(o.Entry, o.Files)
		if c.own {
			put = append(put, "/app/Cargo.toml", defaultCargo(o.Entry, c.kind), "/app/Cargo.lock", file("rust/starter/Cargo.lock"))
		}
		env = append(env, "KILD_MANIFEST='"+path.Join("/app", c.folder, "Cargo.toml")+"'", "KILD_KIND="+c.kind, fmt.Sprintf("KILD_JOBS=%d", max(1, memory/1024)))
		put = append(put, "/kild/run/rust.sh", file("rust/rust.sh"))
	case "go":
		folder, found := above(o.Entry, "go.mod", o.Files)
		own := 1
		if !found {
			own = 0
			put = append(put, "/app/go.mod", file("go/starter/go.mod.txt"), "/app/go.sum", file("go/starter/go.sum.txt"))
		}
		env = append(env, "KILD_MODULE='"+path.Join("/app", folder)+"'", fmt.Sprintf("KILD_OWN_MODULE=%d", own), fmt.Sprintf("KILD_JOBS=%d", max(1, memory/512)))
		put = append(put, "/kild/run/go.sh", file("go/go.sh"))
	case "javascript":
		put = append(put, "/kild/run/javascript.mjs", file("javascript/javascript.mjs"), "/kild/run/runtime.js", file("javascript/runtime.js"))
	case "python":
		put = append(put, "/kild/run/python.py", file("python/python.py"), "/kild/run/kild.py", file("python/kild.py"),
			"/kild/run/kild_entry.py", strings.ReplaceAll(file("python/kild_entry.py"), "%ENTRY%", o.Entry))
	}
	d.put(put...)
	// A number, not a=rX: older versions of BuildKit leave folders without x then, and nothing in them opens.
	d.line("COPY --chmod=755 files/ /app/")
	mount := ""
	if o.CacheKey != "" {
		// Whoever knows a mount's id can plant something in it from a build of their own: the key is a secret.
		mount = fmt.Sprintf("--mount=type=cache,sharing=locked,id=kild-wasm-%s-%s,target=/kild/cache ", o.CacheKey, id)
	}
	d.line("RUN %s%s sh /kild/run/compile.sh %s", mount, strings.Join(env, " "), id)
	d.line("FROM scratch\nCOPY --from=build /kild-function/ /kild-function/")
	return d.String(), nil
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func content(name string, files []File) ([]byte, bool) {
	for _, f := range files {
		if f.Path == name {
			return f.Content, true
		}
	}
	return nil, false
}

// above is the nearest folder from file upwards that has name; "." and false when none has.
func above(entry, name string, files []File) (folder string, found bool) {
	for dir := path.Dir(entry); ; dir = path.Dir(dir) {
		if _, ok := content(path.Join(dir, name), files); ok {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return ".", false
		}
	}
}

// ---- Rust's crates ----

type crate struct {
	folder string // of its Cargo.toml
	own    bool   // it has none: Kild brings one
	kind   string // bin or lib
	known  bool   // cargo builds the entry
}

var (
	rustComment = regexp.MustCompile(`//[^\n]*|/\*(?s:.*?)\*/`)
	rustMain    = regexp.MustCompile(`\bfn\s+main\s*\(`)
	cargoPath   = regexp.MustCompile(`^\s*path\s*=\s*["']([^"']*)["']`)
	cargoTable  = regexp.MustCompile(`^\s*(\[+)\s*([A-Za-z0-9_.-]+)\s*\]+`)
	binFile     = regexp.MustCompile(`^src/bin/([^/]+\.rs|[^/]+/main\.rs)$`)
)

func rustCrate(entry string, files []File) crate {
	folder, found := above(entry, "Cargo.toml", files)
	if !found {
		source, _ := content(entry, files)
		kind := "lib"
		if rustMain.Match(rustComment.ReplaceAll(source, nil)) {
			kind = "bin"
		}
		return crate{folder: ".", own: true, kind: kind, known: true}
	}
	inside := entry
	if folder != "." {
		inside = strings.TrimPrefix(entry, folder+"/")
	}
	c := crate{folder: folder, kind: "bin", known: inside == "src/main.rs" || binFile.MatchString(inside)}
	if inside == "src/lib.rs" {
		c.kind, c.known = "lib", true
	}
	manifest, _ := content(path.Join(folder, "Cargo.toml"), files)
	table := ""
	for _, l := range bytes.Split(manifest, []byte("\n")) {
		if m := cargoTable.FindSubmatch(l); m != nil {
			table = string(m[2])
		} else if m := cargoPath.FindSubmatch(l); m != nil && (table == "bin" || table == "lib") && path.Clean(string(m[1])) == inside {
			c.kind, c.known = table, true
		}
	}
	return c
}

// defaultCargo is the Cargo.toml of a function without one: the starter's, with the entry where it is.
func defaultCargo(entry, kind string) string {
	target := fmt.Sprintf("\n[[bin]]\nname = \"function\"\npath = %q\n", entry)
	if kind == "lib" {
		target = fmt.Sprintf("\n[lib]\npath = %q\ncrate-type = [\"cdylib\"]\n", entry)
	}
	return file("rust/starter/Cargo.toml") + target
}
