package presets

import (
	"fmt"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	severityError   = "error"
	severityWarning = "warning"
)

type checker struct {
	l     *Language
	entry string
	files []File
	found []Diagnostic
}

func (c *checker) add(severity, file, message, hint string) {
	c.found = append(c.found, Diagnostic{File: file, Severity: severity, Message: message, Hint: hint})
}

func (c *checker) has(name string) bool {
	_, ok := content(name, c.files)
	return ok
}

// says reports whether any source file of the language matches: what a macro or another file hides is not said to be missing.
func (c *checker) says(re *regexp.Regexp) bool {
	return slices.ContainsFunc(c.files, func(f File) bool { return slices.Contains(c.l.Ext, path.Ext(f.Path)) && re.Match(f.Content) })
}

// Check is what can be said without compiling. An error means that the build cannot work.
func Check(id, entry string, files []File) []Diagnostic {
	l := Of(id)
	if l == nil {
		return []Diagnostic{{Severity: severityError, Message: fmt.Sprintf("Kild does not compile %q to WebAssembly", id), Hint: "Use one of " + strings.Join(IDs(), ", ") + "."}}
	}
	c := &checker{l: l, entry: entry, files: files}
	c.names()
	if !c.entryFile() {
		return c.found
	}
	switch id {
	case "rust":
		c.rust()
	case "go":
		c.golang()
	case "python":
		c.python()
	}
	c.lock()
	return c.found
}

// names checks the paths: they reach a tar archive and a file system, never a command line, so only
// what those cannot hold is refused.
func (c *checker) names() {
	folders, seen := map[string]bool{}, map[string]bool{}
	for _, f := range c.files {
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			folders[dir] = true
		}
	}
	for _, f := range c.files {
		p := f.Path
		switch {
		case p == "" || p == "." || p == ".." || path.Clean(p) != p || path.IsAbs(p) || strings.HasPrefix(p, "../") || strings.Contains(p, `\`):
			c.add(severityError, p, fmt.Sprintf("%q is not a path inside of the function", p), "Use a relative path with / between folders and without .. in it.")
		case strings.ContainsFunc(p, unicode.IsControl):
			c.add(severityError, p, fmt.Sprintf("%q has a line break or another control character in its name", p), "Rename the file.")
		case slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return len(s) > 255 }):
			c.add(severityError, p, "The name of this file is longer than the 255 bytes a file name may have", "Shorten it.")
		case folders[p]:
			c.add(severityError, p, p+" is a file and a folder at once", "Rename one of them.")
		case seen[p]:
			c.add(severityError, p, p+" is there twice", "Keep one of them.")
		}
		seen[p] = true
	}
	for _, name := range append([]string{c.l.manifest}, c.l.locks...) {
		if folders[name] {
			c.add(severityError, "", fmt.Sprintf("%s is a folder, but the build reads a file of that name", name), "Rename the folder.")
		}
	}
}

func (c *checker) entryFile() bool {
	endings := strings.Join(c.l.Ext, ", ")
	switch {
	case c.entry == "":
		c.add(severityError, "", "The function has no entry file", fmt.Sprintf("Set the entry to the file with the handlers, e.g. %s.", c.l.starter))
	case !c.has(c.entry):
		c.add(severityError, "", fmt.Sprintf("The entry file %s is not among the function's files", c.entry), "Add it, or set the entry to the file with the handlers.")
	case !safePath.MatchString(c.entry):
		c.add(severityError, c.entry, fmt.Sprintf("The entry file %q has characters that a build cannot take", c.entry), "Rename it with letters, digits, . _ - and / only.")
	case !slices.Contains(c.l.Ext, path.Ext(c.entry)):
		c.add(severityError, c.entry, fmt.Sprintf("%s is not a %s file", c.entry, c.l.Label), fmt.Sprintf("The entry file of a %s function ends in %s.", c.l.Label, endings))
	default:
		return true
	}
	return false
}

// ---- Rust and Go ----

var (
	rustHandler = regexp.MustCompile(`http_server|\bexport!\s*\(|\bincoming_handler\b`)
	goHandler   = regexp.MustCompile(`\bwasihttp\.|go\.bytecodealliance\.org/wasi|wit_exports`)
	rustConfig  = regexp.MustCompile(`(^|/)(\.cargo/config(\.toml)?|rust-toolchain(\.toml)?)$`)
)

func (c *checker) rust() {
	k := rustCrate(c.entry, c.files)
	if !k.known {
		c.add(severityError, c.entry, fmt.Sprintf("%s does not say that %s is a program of its own, so cargo would not build it", path.Join(k.folder, "Cargo.toml"), c.entry),
			"Make src/main.rs or src/lib.rs beside Cargo.toml the entry, or name this file there: [[bin]] with name = \"function\" and path = \""+strings.TrimPrefix(c.entry, k.folder+"/")+"\".")
	}
	if !c.says(rustHandler) {
		c.add(severityWarning, c.entry, "No file of the function answers HTTP requests, which is how Kild calls it", missingHandler["rust"])
	}
	for _, f := range c.files {
		if rustConfig.MatchString(f.Path) {
			c.add(severityWarning, f.Path, f.Path+" is ignored: Kild builds with its own toolchain and settings", "Move what the code needs into Cargo.toml, for example a [profile.release] section.")
		}
	}
}

func (c *checker) golang() {
	source, _ := content(c.entry, c.files)
	// A broken file is the compiler's to explain.
	if f, err := parser.ParseFile(token.NewFileSet(), c.entry, source, parser.PackageClauseOnly); err == nil && f.Name.Name != "main" {
		c.add(severityError, c.entry, fmt.Sprintf("%s is package %s, but a component is made from package main", c.entry, f.Name.Name),
			"Name it package main, add func main() {} and set the handler in an init function: wasihttp.HandleFunc(handle).")
	}
	if strings.HasSuffix(c.entry, "_test.go") {
		c.add(severityError, c.entry, c.entry+" is a test file, which Go leaves out of a build", "Rename it.")
	}
	if !c.says(goHandler) {
		c.add(severityWarning, c.entry, "No file of the function answers HTTP requests, which is how Kild calls it", missingHandler["go"])
	}
}

// ---- Python ----

// nativeOnly are packages that do not work without their machine code, and what to do instead.
var nativeOnly = map[string]string{
	"numpy": "", "pandas": "", "scipy": "", "scikit-learn": "", "matplotlib": "", "torch": "", "tensorflow": "", "opencv-python": "", "opencv-python-headless": "",
	"polars": "", "pyarrow": "", "duckdb": "", "tokenizers": "", "tiktoken": "", "grpcio": "", "gevent": "", "greenlet": "", "cffi": "", "h5py": "",
	"pydantic-core":   "Use pydantic<2, or dataclasses.",
	"fastapi":         "It needs pydantic 2. The handler fetch(request, env, ctx) takes its place here.",
	"rpds-py":         "It comes with jsonschema: jsonschema<4.18 works without it.",
	"cryptography":    "hashlib and hmac of Python itself cover hashes and signatures.",
	"bcrypt":          "hashlib.scrypt or hashlib.pbkdf2_hmac of Python itself hash passwords.",
	"argon2-cffi":     "hashlib.scrypt or hashlib.pbkdf2_hmac of Python itself hash passwords.",
	"pynacl":          "",
	"pycryptodome":    "hashlib and hmac of Python itself cover hashes and signatures.",
	"orjson":          "Use json of Python itself.",
	"ujson":           "Use json of Python itself.",
	"msgspec":         "Use json and dataclasses of Python itself.",
	"lxml":            "Use xml.etree.ElementTree of Python itself, or defusedxml.",
	"pillow":          "",
	"uvloop":          "The event loop is Kild's own here: leave it out.",
	"psycopg2":        dataAPI,
	"psycopg2-binary": dataAPI,
	"psycopg":         dataAPI,
	"asyncpg":         dataAPI,
	"mysqlclient":     dataAPI,
}

const dataAPI = "A WebAssembly function reaches a database over HTTP: draw a line from it to the database on the canvas, then send the SQL to Kild. An admin turns on the setting dataapi.sql.enabled first."

// sockets are pure Python, but open their own connections.
var sockets = []string{"requests", "httpx", "aiohttp", "urllib3", "boto3", "redis", "pymongo", "pymysql", "pg8000", "websockets", "paramiko"}

func nativeHint(name string) string {
	return strings.TrimSpace(nativeOnly[normalName(name)] + " For this package, use a Python function in a container (runner Source functions).")
}

func nativeMessage(name, by string) string {
	if by != "" {
		by = ", which " + by + " needs,"
	}
	return fmt.Sprintf("%s%s is machine code for Linux (written in C, C++ or Rust), and WebAssembly cannot load it", name, by)
}

var nameParts = regexp.MustCompile(`[-_.]+`)

// normalName is a package's name as the Python index compares it.
func normalName(name string) string {
	return nameParts.ReplaceAllString(strings.ToLower(name), "-")
}

var (
	requirement = regexp.MustCompile(`^([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(?:\[[^\]]*\])?\s*([^;#]*)`)
	pinned      = regexp.MustCompile(`^\(?\s*===?\s*[^*,]+\)?\s*$|^@`)
	belowTwo    = regexp.MustCompile(`(^|[,(\s])(<\s*2(\.0)*\b|<=\s*1\b|[~=]?=\s*1\b)`)
	pythonNames = regexp.MustCompile(`^(kild|kild_entry|wit|poll_loop|componentize_py_\w+)(\.py$|/)`)
)

func (c *checker) python() {
	for _, f := range c.files {
		if m := pythonNames.FindStringSubmatch(f.Path); m != nil {
			c.add(severityError, f.Path, fmt.Sprintf("%s is the name of a module that Kild's build brings", m[1]), "Rename it and the imports of it.")
		}
	}
	text, _ := content("requirements.txt", c.files)
	loose := false
	for i, l := range strings.Split(string(text), "\n") {
		m := requirement.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		name, version := normalName(m[1]), strings.TrimSpace(m[2])
		loose = loose || !pinned.MatchString(version)
		at := Diagnostic{File: "requirements.txt", Line: i + 1, Severity: severityError}
		_, native := nativeOnly[name]
		switch {
		case name == "pydantic" && !belowTwo.MatchString(version):
			at.Message, at.Hint = nativeMessage("pydantic-core", "pydantic 2"), nativeHint("pydantic-core")
		case native:
			at.Message, at.Hint = nativeMessage(m[1], ""), nativeHint(name)
		case slices.Contains(sockets, name):
			at.Severity = severityWarning
			at.Message = m[1] + " opens network connections itself, and a WebAssembly function has none"
			at.Hint = "Send HTTP requests with poll_loop.send of componentize-py, or use a Python function in a container (runner Source functions)."
		default:
			continue
		}
		c.found = append(c.found, at)
	}
	if loose {
		c.add(severityWarning, "requirements.txt", "requirements.txt has packages without an exact version (name==1.2.3): a later build may get other versions", "Pin them, e.g. with pip freeze.")
	}
}

// asks matches a dependency file that asks for packages whose version may move.
var asks = map[string]*regexp.Regexp{
	"rust":       regexp.MustCompile(`(?m)^\s*\[(workspace\.)?dependencies`),
	"go":         regexp.MustCompile(`(?m)^\s*require\b`),
	"javascript": regexp.MustCompile(`"(d|optionalD)ependencies"\s*:\s*\{\s*"`),
}

// lock warns when nothing pins the versions of the dependencies: a later build
// may get others, without any change of the code.
func (c *checker) lock() {
	if len(c.l.locks) == 0 {
		return
	}
	dir, _ := above(c.entry, c.l.manifest, c.files)
	if c.l.ID == "javascript" {
		dir = "."
	}
	manifest := path.Join(dir, c.l.manifest)
	text, _ := content(manifest, c.files)
	if !asks[c.l.ID].Match(text) {
		return
	}
	for _, l := range c.l.locks {
		if _, ok := above(path.Join(dir, "x"), l, c.files); ok { // a workspace has it further up
			return
		}
	}
	c.add(severityWarning, manifest, manifest+" has no lock file ("+c.l.locks[0]+"): its packages are installed, but a later build may get other versions", "Add the lock file that "+c.l.lockTool+" writes.")
}

var missingHandler = map[string]string{
	"rust":       "Add one with the crate wstd: #[wstd::http_server] async fn main(req: Request<Body>) -> Result<Response<Body>, Error>.",
	"go":         "Add one: func init() { wasihttp.HandleFunc(handle) }, from go.bytecodealliance.org/wasi/wasihttp.",
	"javascript": "Export one: export default { fetch(request) { return new Response(\"hi\") } }. Also scheduled(event) and queue(batch), if the function has such triggers.",
	"python":     "Define one: def fetch(request, env, ctx): return \"hi\". Also scheduled(event, env, ctx) and queue(batch, env, ctx), if the function has such triggers.",
}

func megabytes(n int) string { return strconv.Itoa(n) + " MB" }
