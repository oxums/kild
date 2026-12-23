package source

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
)

//go:embed presets
var presetFiles embed.FS

// preset is one language of f/source.
type preset struct {
	name, label string
	runtime     string // for the capabilities: "go 1.27"
	languages   []string
	ext         []string // what the entry file may end in
	starter     string   // its starter's entry file; "": core/functions has it
	manifest    string   // the dependency file
	locks       []string // any of these pins what the dependency file asks for
	reserved    []string // names in the function's folder that the build uses
	missing     func(m *functionv1.Manifest, d *manifest.Diag)
	build       func(b *build)
}

var presets = []preset{
	{name: "node", label: "Node", runtime: "node 24", languages: []string{"javascript", "typescript"}, manifest: "package.json", locks: []string{"package-lock.json", "npm-shrinkwrap.json"}, build: buildNode},
	{name: "bun", label: "Bun", runtime: "bun 1", languages: []string{"javascript", "typescript"}, manifest: "package.json", locks: []string{"bun.lock", "bun.lockb"}, build: buildBun},
	{name: "python", label: "Python", runtime: "python 3.13", languages: []string{"python"}, ext: []string{".py"}, manifest: "requirements.txt", build: buildPython},
	{name: "go", label: "Go", runtime: "go 1.27", languages: []string{"go"}, ext: []string{".go"}, starter: "function.go", manifest: "go.mod", locks: []string{"go.sum"}, reserved: []string{goMain}, missing: goHandlers, build: buildGo},
	{name: "rust", label: "Rust", runtime: "rust 1.97", languages: []string{"rust"}, ext: []string{".rs"}, starter: "src/lib.rs", manifest: "Cargo.toml", locks: []string{"Cargo.lock"}, missing: rustHandlers, build: buildRust},
	{name: "php", label: "PHP", runtime: "php 8.5", languages: []string{"php"}, ext: []string{".php"}, starter: "index.php", manifest: "composer.json", locks: []string{"composer.lock"}, build: buildPHP},
	{name: "ruby", label: "Ruby", runtime: "ruby 4.0", languages: []string{"ruby"}, ext: []string{".rb"}, starter: "function.rb", manifest: "Gemfile", locks: []string{"Gemfile.lock"}, reserved: []string{"Gemfile.kild", "Gemfile.kild.lock"}, missing: rubyHandlers, build: buildRuby},
	{name: "java", label: "Java", runtime: "java 25", languages: []string{"java"}, ext: []string{".java"}, starter: "Function.java", missing: methodHandlers, build: buildJava},
	{name: "dotnet", label: ".NET", runtime: "dotnet 10", languages: []string{"csharp"}, ext: []string{".cs"}, starter: "Function.cs", locks: []string{"packages.lock.json"}, missing: methodHandlers, build: buildDotnet},
}

// Presets are the languages f/source builds.
var Presets = func() (out []string) {
	for _, p := range presets {
		out = append(out, p.name)
	}
	return out
}()

func presetOf(name string) *preset {
	for i := range presets {
		if presets[i].name == name {
			return &presets[i]
		}
	}
	return nil
}

func presetList() string {
	return strings.Join(Presets[:len(Presets)-1], ", ") + " or " + Presets[len(Presets)-1]
}

// packages says in a starter's README where dependencies go.
var packages = map[string]string{
	"go":     "List them in `go.mod` and `go.sum` (`go get`, `go mod tidy`).",
	"rust":   "List them in `Cargo.toml` (`cargo add`).",
	"php":    "List them in a `composer.json` (`composer require`). The PHP extensions are those of the PHP image, a component setting.",
	"ruby":   "List them in a `Gemfile` (`bundle add`).",
	"java":   "Add a `pom.xml` and move the code to `src/main/java`. Maven builds it then. Gradle is not supported.",
	"dotnet": "List them in the `.csproj` (`dotnet add package`), with `<RestorePackagesWithLockFile>true</RestorePackagesWithLockFile>`.",
}

// Starter is a new function called title in preset, for the six languages
// whose starter is here and not in core/functions; entry is "" for the others.
func Starter(title, name string) (entry string, files []*functionv1.File) {
	p := presetOf(name)
	if p == nil || p.starter == "" {
		return "", nil
	}
	root := "presets/" + name + "/starter"
	err := fs.WalkDir(presetFiles, root, func(at string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := presetFiles.ReadFile(at)
		// .txt keeps Go's own tools away from function.go and go.mod.
		files = append(files, &functionv1.File{Path: strings.TrimSuffix(strings.TrimPrefix(at, root+"/"), ".txt"), Content: b})
		return err
	})
	if err != nil {
		panic(err) // embedded
	}
	if title = strings.TrimSpace(title); title == "" {
		title = "My function"
	}
	readme := strings.NewReplacer("{{name}}", title, "{{entry}}", p.starter, "{{packages}}", packages[name]).Replace(shimFile("starter.md"))
	return p.starter, append(files, &functionv1.File{Path: "README.md", Content: []byte(readme)})
}

// build writes one function's Dockerfile. What a user wrote gets into it in
// three places only, each checked: the entry file's name (safePath), names
// read out of the user's code (identifiers) and whether well-known files are
// there. The files themselves are beside it, in files/ (core/deploy).
type build struct {
	strings.Builder
	cfg  Config
	m    *functionv1.Manifest
	p    *preset
	port uint32
	has  map[string]bool
}

var unsafeID = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func (b *build) id() string { return unsafeID.ReplaceAllString(b.m.FunctionId, "_") }

func (b *build) line(format string, a ...any) { _, _ = fmt.Fprintf(b, format+"\n", a...) }

func (b *build) from(setting, as string) {
	if as != "" {
		as = " AS " + as
	}
	b.line("FROM %s%s\nWORKDIR /app", b.cfg.str(setting), as)
}

// put writes files of Kild's own (a shim is a few KB) in one step: path, content, path, content...
func (b *build) put(kv ...string) {
	dirs := map[string]bool{}
	var w strings.Builder
	for i := 0; i < len(kv); i += 2 {
		dirs["'"+path.Dir(kv[i])+"'"] = true
		fmt.Fprintf(&w, " \\\n && echo '%s' | base64 -d > '%s'", base64.StdEncoding.EncodeToString([]byte(kv[i+1])), kv[i])
	}
	b.line("RUN mkdir -p %s%s", strings.Join(sortedKeys(dirs), " "), w.String())
}

func shimFile(p string) string {
	b, err := presetFiles.ReadFile("presets/" + p)
	if err != nil {
		panic(err) // embedded
	}
	return string(b)
}

// copyMode makes the files readable for whoever the function runs as,
// whatever the umask was where they were unpacked. A number, not a=rX: older
// versions of BuildKit leave folders without x then, and nothing in them opens.
const copyMode = "COPY --chmod=755 "

func (b *build) files() { b.line("%sfiles/ /app/", copyMode) }

// copyOnly copies those of names that the function has, before the rest: the
// step after it runs again only when one of them changed.
func (b *build) copyOnly(names ...string) {
	var have []string
	for _, n := range names {
		if b.has[n] {
			have = append(have, "files/"+n)
		}
	}
	b.line("%s%s /app/", copyMode, strings.Join(have, " "))
}

// run is a RUN with caches that stay between builds: name=directory. Every
// build on the machine that names the same id shares the directory and could
// plant something in it, so the id has a hash of the function's secret: a
// function's own id is public (/fn/<id>). Without a secret there is no cache.
func (b *build) run(caches []string, cmd string) {
	b.WriteString("RUN")
	for _, c := range caches {
		name, dir, _ := strings.Cut(c, "=")
		if b.m.TriggerToken != "" {
			secret := sha256.Sum256([]byte("kild-build-cache\x00" + b.m.TriggerToken))
			_, _ = fmt.Fprintf(b, " --mount=type=cache,sharing=locked,id=kild-fn-%s-%x-%s,target=%s", b.id(), secret[:10], name, dir)
		}
	}
	b.line(" %s", cmd)
}

// compile runs a compiler through compile.sh with the preset's memory limit.
func (b *build) compile(caches []string, before, cmd, after string) {
	key := b.p.name + "BuildMemoryMB"
	b.run(caches, before+fmt.Sprintf("sh /kild/compile.sh %s %d ", key, b.cfg.num(key))+cmd+after)
}

func (b *build) buildMB() int { return b.cfg.num(b.p.name + "BuildMemoryMB") }

func (b *build) end(env, cmd string) {
	if env != "" {
		env = " " + env
	}
	b.line("ENV KILD_ENTRY='/app/%s' PORT=%d%s", b.m.Entry, b.port, env)
	b.line("LABEL dev.kild.start-seconds=%d", b.cfg.num(b.p.name+"StartSeconds")) // core/deploy reads it
	b.line("EXPOSE %d", b.port)
	if u := b.cfg.str("user"); u != "root" {
		b.line("USER %s", u)
	}
	b.line("CMD %s", cmd)
}

// Dockerfile writes the build of a source function: Kild's shim, then the
// function's files from files/ of the build context, then its dependencies.
func Dockerfile(cfg *Config, m *functionv1.Manifest, port uint32) (string, error) {
	p := presetOf(m.Preset)
	if p == nil {
		return "", fmt.Errorf("unknown preset %q: use %s", m.Preset, presetList())
	}
	if !safePath.MatchString(m.Entry) {
		return "", fmt.Errorf("the entry file %q has characters it cannot have: use letters, digits, . _ - and /", m.Entry)
	}
	b := &build{cfg: *cfg, m: m, p: p, port: port, has: map[string]bool{}}
	for _, f := range m.Files {
		b.has[f.Path] = true
	}
	b.line("# Built by f/source for function %s.", b.id())
	p.build(b)
	return b.String(), nil
}

func (b *build) content(name string) string { return contentOf(b.m, name) }

func contentOf(m *functionv1.Manifest, name string) string {
	for _, f := range m.Files {
		if f.Path == name {
			return strings.TrimPrefix(string(f.Content), bom)
		}
	}
	return ""
}

// interpreted is the build of a language without a compiler: the shim, the
// dependencies, the files. The dependencies come first, and are not installed
// again for a change of code, when their file alone says all about them.
func (b *build) interpreted(alone bool, first []string, caches []string, install string) {
	if install == "" {
		b.files()
		return
	}
	if alone {
		b.copyOnly(first...)
		b.run(caches, install)
		b.files()
		return
	}
	b.files()
	b.run(caches, install)
}

func buildNode(b *build) {
	b.from("nodeImage", "")
	b.put("/kild/shim.mjs", string(shimJS))
	install := ""
	if b.has["package.json"] {
		install = "npm install --omit=dev --no-audit --no-fund"
		if b.has["package-lock.json"] || b.has["npm-shrinkwrap.json"] {
			install = "npm ci --omit=dev --no-audit --no-fund"
		}
	}
	b.interpreted(packageAlone(b.content("package.json")), []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", ".npmrc"}, []string{"npm=/root/.npm"}, install)
	b.end("NODE_ENV=production", `["node", "/kild/shim.mjs"]`)
}

func buildBun(b *build) {
	b.from("bunImage", "")
	b.put("/kild/shim.mjs", string(shimJS))
	install := ""
	if b.has["package.json"] {
		install = "bun install --production"
	}
	b.interpreted(packageAlone(b.content("package.json")), []string{"package.json", "bun.lock", "bun.lockb", "bunfig.toml", ".npmrc"}, []string{"bun=/root/.bun/install/cache"}, install)
	b.end("NODE_ENV=production", `["bun", "/kild/shim.mjs"]`)
}

func buildPython(b *build) {
	b.from("pythonImage", "")
	b.put("/kild/kild.py", string(shimPy))
	install := ""
	if b.has["requirements.txt"] {
		install = "pip install -r requirements.txt"
	}
	b.interpreted(requirementsAlone(b.content("requirements.txt")), []string{"requirements.txt"}, []string{"pip=/root/.cache/pip"}, install)
	b.end("PYTHONUNBUFFERED=1", `["python", "/kild/kild.py"]`)
}

// packageAlone reports whether installing a package.json needs no other file
// of the function's: no local packages and no scripts that run at the install.
func packageAlone(text string) bool {
	var p struct {
		Workspaces, Overrides, PatchedDependencies json.RawMessage
		Scripts                                    map[string]string
		Dependencies, OptionalDependencies         map[string]string
		DevDependencies, PeerDependencies          map[string]string
	}
	if json.Unmarshal([]byte(text), &p) != nil || p.Workspaces != nil || p.Overrides != nil || p.PatchedDependencies != nil {
		return false
	}
	for _, s := range []string{"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare", "predependencies", "dependencies", "postdependencies"} {
		if p.Scripts[s] != "" {
			return false
		}
	}
	for _, deps := range []map[string]string{p.Dependencies, p.OptionalDependencies, p.DevDependencies, p.PeerDependencies} {
		for _, v := range deps {
			if localDep.MatchString(v) {
				return false
			}
		}
	}
	return true
}

var localDep = regexp.MustCompile(`^(file|link|portal|patch|workspace|catalog):|^[./~]|^[^:]+/[^:]+/`) // a/b is a GitHub repository, a/b/c a folder

// requirementsAlone reports whether a requirements.txt names packages only: no other file, no local folder.
func requirementsAlone(text string) bool {
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "#") || l == "" {
			continue
		}
		if strings.ContainsAny(l[:1], "-./") || strings.Contains(l, "file:") || strings.Contains(l, "/") && !strings.Contains(l, "://") || strings.HasSuffix(l, `\`) {
			return false
		}
	}
	return true
}

const goMain = "kildmain" // the shim's package, inside the user's module so that it may import it

func goMainFile(m *functionv1.Manifest) string {
	return keepHandlers(strings.ReplaceAll(shimFile("go/main.go.txt"), `"%IMPORT%"`, strconv.Quote(goImport(m))), goFuncs(m).has)
}

func buildGo(b *build) {
	b.from("goImage", "build")
	b.put("/kild/compile.sh", shimFile("compile.sh"),
		"/app/"+goMain+"/shim.go", shimFile("go/shim.go.txt"),
		"/app/"+goMain+"/main.go", goMainFile(b.m))
	b.files()
	mod := ""
	if !b.has["go.mod"] {
		mod = "go mod init " + goModule + " && "
	}
	if !b.has["go.sum"] {
		mod += "go mod tidy && "
	}
	caches := []string{"gomod=/go/pkg/mod", "gobuild=/root/.cache/go-build"}
	b.compile(caches, mod+fmt.Sprintf("CGO_ENABLED=0 GOMEMLIMIT=%dMiB ", b.buildMB()),
		fmt.Sprintf("go build -p %d -buildvcs=false -trimpath -tags timetzdata -ldflags '-s -w' -o /kild/function ./%s", max(1, b.buildMB()/512), goMain), "")
	b.from("goRuntimeImage", "")
	b.files()
	b.line("COPY --from=build /kild/function /kild/function")
	b.end("", `["/kild/function"]`)
}

// The placeholder is a valid package name: cargo reads every Cargo.toml of a repository it gets a crate from,
// and would show an error about this one to everybody who writes a component with sdk/rust.
func rustManifest(m *functionv1.Manifest) string {
	return strings.ReplaceAll(shimFile("rust/Cargo.toml"), "KILD_USER_PACKAGE", rustPackage(contentOf(m, "Cargo.toml")))
}

func rustMain(m *functionv1.Manifest) string {
	return keepHandlers(shimFile("rust/main.rs"), rustFuncs(m).has)
}

func buildRust(b *build) {
	b.from("rustImage", "build")
	b.put("/kild/compile.sh", shimFile("compile.sh"),
		"/kild/shim/Cargo.toml", rustManifest(b.m),
		"/kild/shim/src/shim.rs", shimFile("rust/shim.rs"),
		"/kild/shim/src/main.rs", rustMain(b.m))
	b.files()
	lock := ""
	if b.has["Cargo.lock"] {
		lock = "cp Cargo.lock /kild/shim/ && " // the versions the user locked stay; the shim's own are added
	}
	// cargo tells changed files by their time only. An older version's file may be older than the kept build of a newer one.
	touch := "find . /kild/shim -type f -exec touch {} + && "
	b.compile([]string{"cargo=/usr/local/cargo/registry", "cargogit=/usr/local/cargo/git", "target=/kild/target"}, lock+touch+fmt.Sprintf("CARGO_BUILD_JOBS=%d ", max(1, b.buildMB()/1024)),
		"cargo build --release --manifest-path /kild/shim/Cargo.toml --target-dir /kild/target", " && cp /kild/target/release/kild-function /kild/function")
	b.from("rustRuntimeImage", "")
	b.files()
	b.line("COPY --from=build /kild/function /kild/function")
	b.end("", `["/kild/function"]`)
}

func buildPHP(b *build) {
	if b.has["composer.json"] {
		// Which PHP extensions there are is the runtime image's business, not Composer's image's.
		b.from("composerImage", "vendor")
		install := "composer install --no-dev --no-scripts --no-autoloader --no-interaction --prefer-dist --ignore-platform-reqs"
		b.interpreted(!strings.Contains(b.content("composer.json"), `"repositories"`), []string{"composer.json", "composer.lock"}, []string{"composer=/tmp/cache"}, install)
		b.line("RUN composer dump-autoload --no-dev --no-scripts --no-interaction --optimize --ignore-platform-reqs && mkdir -p vendor")
	}
	b.from("phpImage", "")
	b.put("/kild/shim.php", shimFile("php/shim.php"), "/kild/apache.conf", shimFile("php/apache.conf"), "/kild/php.ini", shimFile("php/php.ini"), "/kild/start.sh", shimFile("php/start.sh"))
	b.files()
	if b.has["composer.json"] {
		b.line("COPY --from=vendor /app/vendor /app/vendor")
	}
	b.end("KILD_HANDLERS="+strings.Join(phpFuncs(b.m).names(), ","), `["sh", "/kild/start.sh"]`)
}

func buildRuby(b *build) {
	b.from("rubyImage", "gems")
	b.line("RUN apt-get update && apt-get install -y --no-install-recommends build-essential git pkg-config libyaml-dev && rm -rf /var/lib/apt/lists/*")
	b.put("/kild/shim.rb", shimFile("ruby/shim.rb"), "/app/Gemfile.kild", shimFile("ruby/Gemfile.kild"))
	b.line("ENV BUNDLE_GEMFILE=/app/Gemfile.kild BUNDLE_WITHOUT=development:test")
	install := "bundle install"
	if b.has["Gemfile.lock"] && b.has["Gemfile"] {
		install = "cp Gemfile.lock Gemfile.kild.lock && " + install // the versions the user locked stay; Puma is added
	}
	caches := []string{"gems=/usr/local/bundle/cache"}
	if b.has["Gemfile"] {
		b.interpreted(!gemfileLocal.MatchString(b.content("Gemfile")), []string{"Gemfile", "Gemfile.lock"}, caches, install)
	} else {
		b.run(caches, install)
	}
	b.from("rubyImage", "")
	b.files()
	b.line("COPY --from=gems /usr/local/bundle /usr/local/bundle\nCOPY --from=gems /kild /kild\nCOPY --from=gems /app/Gemfile.kild /app/Gemfile.kild.lock /app/")
	b.end("BUNDLE_GEMFILE=/app/Gemfile.kild BUNDLE_WITHOUT=development:test HOME=/tmp", `["ruby", "/kild/shim.rb"]`)
}

// A Gemfile is a program: anything in it that may read another file.
var gemfileLocal = regexp.MustCompile(`\b(path|gemspec|eval_gemfile|eval|require|require_relative|load|File|IO|Dir|Pathname|read|open|ruby\s+file)\b|__dir__|__FILE__`)

func buildJava(b *build) {
	b.from("javaImage", "build")
	b.put("/kild/compile.sh", shimFile("compile.sh"), "/kild/src/Shim.java", shimFile("java/Shim.java"), "/kild/javac.sh", shimFile("java/javac.sh"), "/kild/start.sh", shimFile("java/start.sh"))
	b.line("RUN javac -d /kild/shim /kild/src/Shim.java && mkdir -p /kild/classes /kild/lib")
	b.files()
	if b.has["pom.xml"] {
		b.compile([]string{"maven=/root/.m2/repository"}, fmt.Sprintf("MAVEN_OPTS=-Xmx%dm ", b.buildMB()),
			"mvn -B -q -DskipTests package org.apache.maven.plugins:maven-dependency-plugin:3.11.0:copy-dependencies -DincludeScope=runtime -DoutputDirectory=/kild/lib", " && cp -r target/classes/. /kild/classes/")
	} else {
		b.compile(nil, "", fmt.Sprintf("sh /kild/javac.sh -J-Xmx%dm -encoding UTF-8 -d /kild/classes", b.buildMB()), "")
	}
	b.from("javaRuntimeImage", "")
	b.files()
	b.line("COPY --from=build /kild/shim /kild/shim\nCOPY --from=build /kild/start.sh /kild/start.sh\nCOPY --from=build /kild/classes /kild/classes\nCOPY --from=build /kild/lib /kild/lib")
	b.end("KILD_CLASS="+javaClass(b.m), `["sh", "/kild/start.sh"]`)
}

func dotnetProgram(m *functionv1.Manifest) string {
	return strings.ReplaceAll(shimFile("dotnet/Program.cs"), "%CLASS%", "global::"+csharpClass(m))
}

func dotnetProject(project string) string {
	return strings.ReplaceAll(shimFile("dotnet/Kild.csproj"), "%PROJECT%", project)
}

func buildDotnet(b *build) {
	b.from("dotnetImage", "build")
	project := csproj(b.m)
	put := []string{"/kild/compile.sh", shimFile("compile.sh"), "/kild/shim/Program.cs", dotnetProgram(b.m)}
	if project == "" {
		project = "function.csproj"
		put = append(put, "/app/"+project, shimFile("dotnet/function.csproj"))
	}
	b.put(append(put, "/kild/shim/Kild.csproj", dotnetProject("/app/"+project))...)
	b.files()
	locked := ""
	if b.has["packages.lock.json"] {
		locked = "dotnet restore --locked-mode ./" + project + " && "
	}
	b.compile([]string{"nuget=/root/.nuget/packages"}, locked+fmt.Sprintf("DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 DOTNET_GCHeapHardLimit=0x%x ", b.buildMB()<<20),
		"dotnet publish /kild/shim/Kild.csproj -c Release -o /kild/out -nologo -maxcpucount:1 -nodeReuse:false -p:UseSharedCompilation=false", "")
	b.from("dotnetRuntimeImage", "")
	b.files()
	b.line("COPY --from=build /kild/out /kild/out")
	b.end("DOTNET_ROLL_FORWARD=Major", `["dotnet", "/kild/out/kild-shim.dll"]`)
}

// keepHandlers leaves out the lines of main.go and main.rs that name a
// handler the function does not have ("// kild:queue" at their end).
func keepHandlers(text string, has map[string]bool) string {
	lines := strings.Split(text, "\n")
	return strings.Join(slices.DeleteFunc(lines, func(l string) bool {
		_, name, ok := strings.Cut(l, "// kild:")
		return ok && !has[strings.TrimSpace(name)]
	}), "\n")
}
