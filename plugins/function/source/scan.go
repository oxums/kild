package source

import (
	"bytes"
	"fmt"
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	toml "github.com/pelletier/go-toml/v2"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
)

// What the generator reads out of the user's code without running it: which
// handlers there are, and the names the shim needs to reach them. A function
// without any handler is refused when it is saved, not after a build.

// found is what a file defines: the handlers of it (by kild's own names) and everything that could have been meant.
type found struct {
	has   map[string]bool // handle, scheduled, queue
	other []string
}

func (f found) names() []string {
	var out []string
	for _, n := range []string{"handle", "scheduled", "queue"} {
		if f.has[n] {
			out = append(out, n)
		}
	}
	return out
}

func (f *found) add(name string, handlers ...string) {
	if i := slices.Index(handlers, name); i >= 0 {
		if f.has == nil {
			f.has = map[string]bool{}
		}
		f.has[[]string{"handle", "scheduled", "queue"}[i]] = true
	} else if !slices.Contains(f.other, name) {
		f.other = append(f.other, name)
	}
}

// missing says what was found and what is expected.
func (f found) missing(d *manifest.Diag, entry string, expected ...string) {
	if len(f.has) > 0 {
		return
	}
	what := "defines no function Kild could call"
	if n := len(f.other); n > 0 {
		what = "defines " + strings.Join(f.other[:min(n, 5)], ", ")
		if n > 5 {
			what += fmt.Sprintf(" and %d more", n-5)
		}
		what += ", but none of the handlers Kild calls"
	}
	d.Error("/entry", "no_handler", "%s %s. Add %s for HTTP, %s for schedules or %s for queues; names count, upper and lower case too", entry, what, expected[0], expected[1], expected[2])
}

// A comment, or a string: what looks like a comment inside one is none.
var comments = map[string]*regexp.Regexp{
	".java": regexp.MustCompile(`"""(?s:\\.|[^\\])*?"""|` + cComments),
	".cs":   regexp.MustCompile(`"""(?s:.*?)"""|@\$?"(?:[^"]|"")*"|` + cComments),
	".rs":   regexp.MustCompile(`\br#"(?s:.*?)"#|\br"[^"]*"|"(?s:\\.|[^"\\])*"|'(?:\\[^'\n]+|\\'|[^'\\\n])'|/\*(?s:.*?)\*/|//[^\n]*`),
	".php":  regexp.MustCompile(`"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|/\*(?s:.*?)\*/|//[^\n]*|#(?:[^\[\n][^\n]*)?`), // #[ is an attribute
	".rb":   regexp.MustCompile(`"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|#[^\n]*`),
}

const cComments = `"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])'|/\*(?s:.*?)\*/|//[^\n]*`

const bom = "\ufeff" // Visual Studio and others begin a file with it

// uncomment takes the comments out of text and empties its strings.
func uncomment(text, ext string) string {
	return comments[ext].ReplaceAllStringFunc(strings.TrimPrefix(text, bom), func(s string) string {
		if s[0] == '/' || s[0] == '#' {
			return " "
		}
		return `""`
	})
}

// code is the text of files with ext, comments taken out.
func code(m *functionv1.Manifest, ext string) string {
	var b strings.Builder
	for _, f := range m.Files {
		if path.Ext(f.Path) == ext {
			b.WriteString(uncomment(string(f.Content), ext))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func scan(text string, re *regexp.Regexp, handlers ...string) (f found) {
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		f.add(m[1], handlers...)
	}
	return f
}

// ---- Go ----

const goModule = "function" // the module's name when there is no go.mod

var (
	goModuleLine = regexp.MustCompile("(?m)^[ \\t]*module[ \\t]+[\"`]?([^\\s\"`]+)[\"`]?[ \\t]*(?://.*)?\\r?$")
	goPath       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._~/-]*$`)
)

// goPackage parses the files of the entry's folder; broken ones as far as they go.
// Files that the build leaves out (tests, other systems, //go:build ignore) do not count.
// broken is the first syntax error.
func goPackage(m *functionv1.Manifest) (files map[string]*ast.File, broken error) {
	files = map[string]*ast.File{}
	target := gobuild.Default
	target.GOOS, target.GOARCH, target.CgoEnabled = "linux", "amd64", false
	for _, f := range m.Files {
		if path.Dir(f.Path) != path.Dir(m.Entry) || path.Ext(f.Path) != ".go" || strings.HasSuffix(f.Path, "_test.go") {
			continue
		}
		target.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.Content)), nil }
		if in, err := target.MatchFile(".", path.Base(f.Path)); err == nil && !in {
			continue
		}
		a, err := parser.ParseFile(token.NewFileSet(), f.Path, f.Content, parser.SkipObjectResolution)
		if a != nil {
			files[f.Path] = a
		}
		if broken == nil {
			broken = err
		}
	}
	return files, broken
}

func goFuncs(m *functionv1.Manifest) (f found) {
	files, _ := goPackage(m)
	for _, a := range files {
		for _, d := range a.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				f.add(fn.Name.Name, "Handle", "Scheduled", "Queue")
			}
		}
	}
	return f
}

// goImport is the import path of the user's package; "" when go.mod has none that Go takes.
func goImport(m *functionv1.Manifest) string {
	mod := goModule
	if text := contentOf(m, "go.mod"); text != "" {
		line := goModuleLine.FindStringSubmatch(text)
		if line == nil || !goPath.MatchString(line[1]) {
			return ""
		}
		mod = line[1]
	}
	return path.Join(mod, path.Dir(m.Entry))
}

func goHandlers(m *functionv1.Manifest, d *manifest.Diag) {
	files, broken := goPackage(m)
	for name, a := range files {
		if a.Name != nil && a.Name.Name == "main" {
			d.Error("/entry", "package_main", "%s is package main, but Kild brings the main package and calls yours: name it package function and move what main does into Handle", name)
			return
		}
	}
	if goImport(m) == "" {
		d.Error("/files", "module", "go.mod has no module line with a valid path: write one like module example.com/hello")
	}
	f := goFuncs(m)
	if len(f.has) == 0 && broken != nil {
		d.Error("/entry", "syntax", "%s", broken)
		return
	}
	f.missing(d, m.Entry, "func Handle(w http.ResponseWriter, r *http.Request)", "func Scheduled(ctx context.Context, event Event) error", "func Queue(ctx context.Context, batch Batch) (retry []string, err error)")
}

// ---- Rust ----

var (
	rustFn  = regexp.MustCompile(`\bpub\s+(?:async\s+)?fn\s+(\w+)`)
	rustUse = regexp.MustCompile(`\bpub\s+use\s([^;]*);`)
	crate   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
)

func rustFuncs(m *functionv1.Manifest) found {
	handlers := []string{"handle", "scheduled", "queue"}
	text := rustTop(contentOf(m, m.Entry))
	f := scan(text, rustFn, handlers...)
	for _, use := range rustUse.FindAllStringSubmatch(text, -1) {
		for _, item := range strings.FieldsFunc(use[1], func(r rune) bool { return strings.ContainsRune("(),", r) }) {
			// api::handle, or api::answer as handle: the last word is the name.
			words := strings.FieldsFunc(item, func(r rune) bool { return r == ':' || unicode.IsSpace(r) })
			if len(words) == 0 {
				continue
			}
			if name := words[len(words)-1]; name != "*" {
				f.add(name, handlers...)
				continue
			}
			for _, file := range m.Files { // everything of a module: whichever file that is
				if path.Ext(file.Path) == ".rs" {
					for name := range scan(rustTop(string(file.Content)), rustFn, handlers...).has {
						f.add(name, handlers...)
					}
				}
			}
		}
	}
	return f
}

// rustTop is the code of a file outside of all braces: a method called queue is
// no handler. The braces of a use are turned into parentheses first.
func rustTop(text string) string {
	text = rustUse.ReplaceAllStringFunc(uncomment(text, ".rs"), strings.NewReplacer("{", "(", "}", ")").Replace)
	var b strings.Builder
	depth := 0
	for _, r := range text {
		switch {
		case r == '{':
			depth++
			b.WriteByte(' ')
		case r == '}':
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	if depth != 0 { // read wrongly, or broken: better too many names than a valid function refused
		return text
	}
	return b.String()
}

// rustPackage is the package's name in a Cargo.toml; "" when it has none.
func rustPackage(text string) string {
	var c struct {
		Package struct{ Name string }
	}
	if toml.Unmarshal([]byte(text), &c) != nil || !crate.MatchString(c.Package.Name) {
		return ""
	}
	return c.Package.Name
}

func rustHandlers(m *functionv1.Manifest, d *manifest.Diag) {
	if rustPackage(contentOf(m, "Cargo.toml")) == "" {
		d.Error("/files", "package", "a Rust function needs a Cargo.toml with [package] and a name, e.g. name = \"function\": add it beside src/")
	}
	if m.Entry != "src/lib.rs" {
		d.Error("/entry", "invalid", "a Rust function is a library: its entry is src/lib.rs, not %s", m.Entry)
	}
	rustFuncs(m).missing(d, m.Entry, "pub async fn handle(req: Request<Bytes>) -> Response<String>", "pub async fn scheduled(event: Event)", "pub async fn queue(batch: Batch) -> Vec<String>")
}

// ---- PHP and Ruby ----

var (
	phpFn     = regexp.MustCompile(`(?im)(?:^|<\?php|[;{}\]])\s*function\s+&?\s*(\w+)\s*\(`)
	rubyConst = regexp.MustCompile(`(?m)^\s*([A-Z]\w*)\s*=[^=~>]`)
)

// phpFuncs has no error for a function without handlers: a plain page is one.
func phpFuncs(m *functionv1.Manifest) (f found) {
	for _, fn := range phpFn.FindAllStringSubmatch(code(m, ".php"), -1) {
		f.add(strings.ToLower(fn[1]), "handle", "scheduled", "queue") // PHP's function names have no case
	}
	return f
}

func rubyHandlers(m *functionv1.Manifest, d *manifest.Diag) {
	scan(code(m, ".rb"), rubyConst, "HANDLE", "SCHEDULED", "QUEUE").missing(d, m.Entry, `HANDLE = ->(env) { [200, {}, ["hi"]] }`, "SCHEDULED = ->(event) { }", "QUEUE = ->(batch) { }")
}

// ---- Java and .NET ----

var (
	method        = regexp.MustCompile(`\bpublic\s+(?:[\w.<>\[\],?@()]+\s+)+?(\w+)\s*\(`)
	javaPackage   = regexp.MustCompile(`(?m)^\s*package\s+([\w.]+)\s*;`)
	csharpPackage = regexp.MustCompile(`(?m)^\s*namespace\s+([\w.]+)`)
	identifier    = regexp.MustCompile(`^[A-Za-z_]\w*(\.[A-Za-z_]\w*)*$`)
)

// className is the entry's class: named after its file, in the namespace the file declares.
func className(m *functionv1.Manifest, ext string, namespace *regexp.Regexp) string {
	name := strings.TrimSuffix(path.Base(m.Entry), ext)
	if p := namespace.FindStringSubmatch(uncomment(contentOf(m, m.Entry), ext)); p != nil {
		name = p[1] + "." + name
	}
	if !identifier.MatchString(name) {
		return ""
	}
	return name
}

func javaClass(m *functionv1.Manifest) string   { return className(m, ".java", javaPackage) }
func csharpClass(m *functionv1.Manifest) string { return className(m, ".cs", csharpPackage) }

// csproj is the project file at the top of the function; "" when there is none.
func csproj(m *functionv1.Manifest) string {
	for _, f := range m.Files {
		if path.Ext(f.Path) == ".csproj" && !strings.Contains(f.Path, "/") && safePath.MatchString(f.Path) {
			return f.Path
		}
	}
	return ""
}

func methodHandlers(m *functionv1.Manifest, d *manifest.Diag) {
	ext, class := ".java", javaClass(m)
	handlers := []string{"handle", "scheduled", "queue"}
	expected := []string{"public void handle(HttpExchange exchange)", "public void scheduled(Map<String, Object> event)", "public List<String> queue(Map<String, Object> batch)"}
	if m.Preset == "dotnet" {
		ext, class = ".cs", csharpClass(m)
		handlers = []string{"Handle", "Scheduled", "Queue"}
		expected = []string{"public async Task Handle(HttpContext context)", "public Task Scheduled(Event e)", "public IEnumerable<string> Queue(Batch batch)"}
		n := 0
		for _, f := range m.Files {
			if path.Ext(f.Path) == ".csproj" && !strings.Contains(f.Path, "/") {
				n++
				if !safePath.MatchString(f.Path) {
					d.Error("/files", "invalid", "the project file %q has characters a build cannot take: use letters, digits, . _ and -", f.Path)
				}
			}
		}
		if n > 1 {
			d.Error("/files", "projects", "there are %d .csproj files at the top of the function: keep one there and move the others into folders", n)
		}
	}
	if class == "" {
		d.Error("/entry", "invalid", "%s is not named like a class: the entry file has the name of its class, e.g. Function%s", m.Entry, ext)
		return
	}
	name := path.Ext("." + class)[1:]
	if !regexp.MustCompile(`\b(class|record|struct|enum)\s+` + name + `\b`).MatchString(uncomment(contentOf(m, m.Entry), ext)) {
		d.Error("/entry", "no_class", "%s defines no class %s. Kild calls the class that has the entry file's name: rename one of them", m.Entry, name)
		return
	}
	if ext == ".cs" && !regexp.MustCompile(`\bpublic\s+(\w+\s+)*(class|record|struct)\s+`+name+`\b`).MatchString(uncomment(contentOf(m, m.Entry), ext)) {
		d.Error("/entry", "not_public", "the class %s in %s is not public, so Kild cannot call it: write public class %s", name, m.Entry, name)
		return
	}
	f := scan(code(m, ext), method, handlers...)
	f.other = slices.DeleteFunc(f.other, func(n string) bool { return n == name }) // the constructor
	f.missing(d, m.Entry, expected...)
}

// ---- checks every language has ----

// checkFiles checks the names: they reach a tar archive and a file system,
// never a command line, so only what those cannot hold is refused.
func checkFiles(m *functionv1.Manifest, p *preset, d *manifest.Diag) {
	folders := map[string]bool{}
	for _, f := range m.Files {
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			folders[dir] = true
		}
	}
	if p != nil {
		for _, name := range append([]string{p.manifest, "pom.xml", "function.csproj"}, p.locks...) {
			if folders[name] {
				d.Error("/files", "invalid", "%s is a folder, but the build reads a file of that name: rename the folder", name)
			}
		}
	}
	for i, f := range m.Files {
		at := fmt.Sprintf("/files/%d/path", i)
		top, _, _ := strings.Cut(f.Path, "/")
		switch {
		case f.Path == ".":
			d.Error(at, "invalid", "a file cannot be called . (a dot): rename it")
		case strings.ContainsFunc(f.Path, unicode.IsControl):
			d.Error(at, "invalid", "%q has a line break or another control character in its name: rename it", f.Path)
		case slices.ContainsFunc(strings.Split(f.Path, "/"), func(s string) bool { return len(s) > 255 }):
			d.Error(at, "too_long", "%.60s… is longer than the 255 bytes a file name may have: shorten it", f.Path)
		case folders[f.Path]:
			d.Error(at, "duplicate", "%s is a file and a folder at once: rename one of them", f.Path)
		case p != nil && slices.Contains(p.reserved, top):
			d.Error(at, "reserved", "%s is a name Kild's build uses in %s functions: rename it", top, p.label)
		}
	}
}

// checkLock warns when nothing pins the versions of the dependencies: the
// next build may get others, without any change of the code.
func checkLock(m *functionv1.Manifest, p *preset, d *manifest.Diag) {
	file := p.manifest
	if p.name == "dotnet" {
		file = csproj(m)
	}
	text := contentOf(m, file)
	if file == "" || text == "" || !asks[p.name].MatchString(text) {
		return
	}
	for _, l := range p.locks {
		if contentOf(m, l) != "" {
			return
		}
	}
	if p.name == "python" {
		d.Warn("/files", "no_lockfile", "requirements.txt has packages without an exact version (name==1.2.3): they are installed, but a later build may get other versions. Pin them, e.g. with pip freeze")
		return
	}
	d.Warn("/files", "no_lockfile", "%s has no lock file (%s): its packages are installed, but a later build may get other versions. Add the lock file that %s writes", file, p.locks[0], lockTool[p.name])
}

// asks matches a dependency file that asks for packages whose version may move.
var asks = map[string]*regexp.Regexp{
	"node":   regexp.MustCompile(`"(d|optionalD|peerD)ependencies"\s*:\s*\{\s*"`),
	"bun":    regexp.MustCompile(`"(d|optionalD|peerD)ependencies"\s*:\s*\{\s*"`),
	"python": regexp.MustCompile(`(?m)^\s*[A-Za-z0-9][^=@#\n]*(?:[<>~!]=[^=@#\n]*)?\s*(?:#.*)?$`),
	"go":     regexp.MustCompile(`(?m)^\s*require\b`),
	"rust":   regexp.MustCompile(`(?m)^\s*\[dependencies`),
	"php":    regexp.MustCompile(`"require"\s*:\s*\{[^}]*"[^"/{}]+/[^"]+"\s*:`),
	"ruby":   regexp.MustCompile(`(?m)^\s*gem\b`),
	"dotnet": regexp.MustCompile(`<PackageReference\b`),
}

var lockTool = map[string]string{"node": "npm install", "bun": "bun install", "go": "go mod tidy", "rust": "cargo generate-lockfile", "php": "composer update", "ruby": "bundle lock",
	"dotnet": "dotnet restore --use-lock-file"}
