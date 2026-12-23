package presets

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Diagnostic is one error or warning about a function's source.
type Diagnostic struct {
	File      string // the user's path; "" when it is about no file of theirs
	Line      int    // from 1; 0: unknown
	Column    int    // from 1, in UTF-16 units; 0: unknown
	EndLine   int
	EndColumn int    // just after the last character
	Severity  string // "error" or "warning"
	Code      string // E0425
	Message   string
	Hint      string // the fix, when the tool or Kild knows one
	Generated bool   // the place is in code that Kild, the tools or a package brought
}

const (
	maxMessage = 4 << 10
	maxCode    = 64
	maxLine    = 1 << 20  // a longer line of the output is no message
	maxCounted = 64 << 20 // columns after it are left out: 100000 errors in one line of 5 MB
	maxOutput  = 32 << 20 // out is cut by the build; this is for a caller that has more
)

// Diagnostics reads what the build of a function of language id printed (its
// file out). files are the bytes that were compiled: columns are counted in
// them. At most limit are returned, errors first; more says how many were left
// out. failed: the exit status was not 0. Then there is at least one error,
// also when nothing could be read out of the output.
//
// out is what programs of the user's printed too: nothing in it is trusted. A
// file is only named when it is one of files.
func Diagnostics(id string, out []byte, files []File, failed bool, memoryMB, limit int) (list []Diagnostic, more int) {
	if len(out) > maxOutput {
		out = slices.Concat(out[:maxOutput/2], []byte("\n"), out[len(out)-maxOutput/2:])
	}
	r := &reader{id: id, files: map[string]*source{}, seen: map[Diagnostic]bool{}, folder: "."}
	for _, f := range files {
		r.files[f.Path] = &source{content: f.Content}
	}
	for rest := out; len(rest) > 0; {
		var l []byte
		l, rest, _ = bytes.Cut(rest, []byte("\n"))
		if len(l) <= maxLine {
			r.line(bytes.TrimSuffix(l, []byte("\r")))
		}
	}
	r.finish(failed, memoryMB)
	if limit = max(limit, 1); len(r.list) > limit {
		return r.list[:limit], len(r.list) - limit
	}
	return r.list, 0
}

type source struct {
	content []byte
	starts  []int // of its lines; made when the first place in it is asked for
}

// line is the text of line n without its end.
func (s *source) line(n int) ([]byte, bool) {
	if s.starts == nil {
		s.starts = []int{0}
		for i, b := range s.content {
			if b == '\n' {
				s.starts = append(s.starts, i+1)
			}
		}
	}
	if n < 1 || n > len(s.starts) {
		return nil, false
	}
	end := len(s.content)
	if n < len(s.starts) {
		end = s.starts[n] - 1
	}
	return bytes.TrimSuffix(s.content[s.starts[n-1]:end], []byte("\r")), true
}

var bom = []byte("\uFEFF")

// column turns the column of a tool, from 1 in its unit, into one in UTF-16 units; 0 when it has none.
func column(text []byte, first bool, n int, unit string) int {
	if n < 1 {
		return 0
	}
	n--
	if first && bytes.HasPrefix(text, bom) { // an editor does not show it, and Go counts it
		text = text[len(bom):]
		if unit == "byte" && n >= len(bom) {
			n -= len(bom)
		}
	}
	units := 0
	for i, seen := 0, 0; i < len(text); seen++ {
		c, size := utf8.DecodeRune(text[i:])
		if unit == "byte" && i+size > n || unit == "char" && seen >= n || unit == "utf16" && units >= n {
			break
		}
		i += size
		units++
		if c > 0xFFFF {
			units++
		}
	}
	return units + 1
}

type reader struct {
	id     string
	files  map[string]*source
	list   []Diagnostic
	seen   map[Diagnostic]bool
	folder string // where Go ran: its paths start there
	exit   int
	told   int // how many of list are from Kild's scripts, which come before all output

	counted  int      // how much text columns were counted in
	text     []string // what is no message, for the errors that have no place
	textSize int
	goAt     int // the message that indented lines still belong to; 0: none
	network  bool
	memory   bool
}

// userFile is the function's file that a tool calls name, seen from folder.
func (r *reader) userFile(name, folder string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	if inside, ok := strings.CutPrefix(name, "/app/"); ok {
		name = path.Clean(inside)
	} else if path.IsAbs(name) {
		return ""
	} else {
		name = path.Join(folder, name)
	}
	if r.files[name] == nil {
		return ""
	}
	return name
}

type place struct {
	file                             string
	line, column, endLine, endColumn int
	unit                             string // of the columns: byte, char or utf16
}

// locate puts a place into d. A line that the file does not have is dropped: better none than a wrong one.
func (r *reader) locate(d *Diagnostic, p place) {
	f := r.files[p.file]
	if f == nil {
		return
	}
	d.File = p.file
	text, ok := f.line(p.line)
	if !ok {
		return
	}
	d.Line = p.line
	if r.counted += len(text); r.counted > maxCounted {
		return
	}
	d.Column = column(text, p.line == 1, p.column, p.unit)
	end, ok := f.line(p.endLine)
	if !ok || d.Column == 0 || p.endColumn < 1 {
		return
	}
	last := column(end, p.endLine == 1, p.endColumn, p.unit)
	if p.endLine > p.line || p.endLine == p.line && last > d.Column {
		d.EndLine, d.EndColumn = p.endLine, last
	}
}

var (
	escapes  = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|.)?")
	safeCode = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_:./@-]*$`)
)

// clean is text that is safe to show: no colours, no control characters, none
// that change the direction of the text, at most size bytes.
func clean(text string, size int) string {
	if len(text) > size*4 {
		text = text[:size*4]
	}
	text = escapes.ReplaceAllString(strings.ToValidUTF8(text, "\uFFFD"), "")
	text = strings.Map(func(c rune) rune {
		switch {
		case c == '\n' || c == '\t':
			return c
		case unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c) || c == 0xFEFF || c == 0x2028 || c == 0x2029:
			return -1
		}
		return c
	}, text)
	text = strings.TrimSpace(text)
	if len(text) > size {
		cut := size - len("…")
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

func (r *reader) add(d Diagnostic) {
	d.Message, d.Hint = clean(d.Message, maxMessage), clean(d.Hint, maxMessage)
	if len(d.Code) > maxCode || !safeCode.MatchString(d.Code) {
		d.Code = ""
	}
	if d.Severity != severityWarning {
		d.Severity = severityError
	}
	if d.Message == "" || r.seen[d] {
		return
	}
	r.seen[d] = true
	r.list = append(r.list, d)
}

const ours = "kild-diagnostic: "

func (r *reader) line(l []byte) {
	if rest, ok := bytes.CutPrefix(l, []byte(ours)); ok {
		r.kild(rest)
		return
	}
	if rest, ok := bytes.CutPrefix(l, []byte("kild-folder: ")); ok {
		r.folder = path.Clean(string(rest))
		return
	}
	if rest, ok := bytes.CutPrefix(l, []byte("kild-exit: ")); ok {
		r.exit, _ = strconv.Atoi(string(rest))
		return
	}
	if r.id == "rust" && bytes.HasPrefix(l, []byte("{")) {
		r.rust(l)
		return
	}
	text := string(l)
	if r.id == "go" && text == goAgain {
		for _, d := range r.list[r.told:] {
			delete(r.seen, d)
		}
		r.list, r.text, r.textSize, r.goAt, r.network, r.memory = r.list[:r.told], nil, 0, 0, false, false
		return
	}
	r.text = append(r.text, text)
	if r.textSize += len(text) + 1; r.textSize > 2<<20 { // the end says more than the beginning
		r.text, r.textSize = slices.Clone(r.text[len(r.text)/2:]), r.textSize/2
	}
	r.memory = r.memory || outOfMemory.MatchString(text)
	r.network = r.network || noNetwork.MatchString(text)
	if r.id == "go" {
		r.golang(text)
	}
}

var (
	outOfMemory = regexp.MustCompile(`(?i)\bout of memory\b|memory allocation of \d+ bytes failed|cannot allocate memory|signal: killed|signal: 9|SIGKILL|heap limit`)
	noNetwork   = regexp.MustCompile(`(?i)could not resolve host|no such host|temporary failure in name resolution|network is unreachable|dial tcp|i/o timeout|TLS handshake timeout|spurious network error|couldn't connect to server|EAI_AGAIN|ENOTFOUND|NameResolutionError`)
)

// ---- messages of Kild's own scripts ----

type kildMessage struct {
	Severity, Code, Message, File, Unit string
	Line, Column, EndLine, EndColumn    int
	Generated                           bool
	Kind, Name, By                      string
}

func (r *reader) kild(l []byte) {
	var m kildMessage
	if json.Unmarshal(l, &m) != nil {
		return
	}
	d := Diagnostic{Severity: m.Severity, Code: m.Code, Message: m.Message, Generated: m.Generated}
	r.locate(&d, place{file: m.File, line: m.Line, column: m.Column, endLine: m.EndLine, endColumn: m.EndColumn, unit: m.Unit})
	if m.File != "" && d.File == "" {
		d.Generated = true
	}
	name := clean(m.Name, 100)
	switch m.Kind {
	case "network":
		d.Hint = offline
	case "handler":
		d.Message, d.Hint = "The function has no handler that Kild could call", missingHandler[r.id]
	case "native":
		d.Message, d.Hint = nativeMessage(name, clean(m.By, 100)), nativeHint(name)
	case "distribution":
		if _, native := nativeOnly[normalName(name)]; native {
			d.Message, d.Hint = nativeMessage(name, ""), nativeHint(name)
		} else {
			d.Hint = "Check the name and the version. If both are right, the package has no ready made file for Python 3.15, and Kild does not run a package's own install script."
		}
	case "module":
		if d.Hint = ""; r.id == "python" { // a part of Python itself that is not here, not a package
			d.Hint = pythonHint(d.Code, d.Message)
		}
		if d.Hint == "" {
			d.Hint = missingModule(r.id, name)
		}
	case "node":
		d.Hint = "WebAssembly has none of Node's own modules. Use the web's APIs (fetch, crypto.subtle, URL, streams) or a package for browsers, or run this function in a container with the Node preset (runner Source functions)."
	case "npm":
		d.Hint = "Run npm install on your computer to see the same error, then deploy package.json and package-lock.json together."
	case "start":
		d.Hint = startHint(d.Message)
	case "rust-target":
		d.Message = "cargo built no WebAssembly from the entry file"
		d.Hint = "The entry has to be a program (src/main.rs, or a [[bin]] in Cargo.toml) or a library (src/lib.rs)."
	case "go-wasi":
		d.Message, d.Hint = "go.mod does not ask for go.bytecodealliance.org/wasi, which connects a Go function to HTTP", "Run go get go.bytecodealliance.org/wasi/wasihttp and use it: "+missingHandler["go"]
	}
	if r.id == "python" && d.Hint == "" {
		d.Hint = pythonHint(d.Code, d.Message)
	}
	r.add(d)
	r.told = len(r.list)
}

const offline = "Check the server's connection to the internet and its DNS. Packages that were downloaded for this function before are used again without it, as long as the dependency files stay as they are."

func missingModule(id, name string) string {
	if name == "" {
		return ""
	}
	switch id {
	case "python":
		if _, native := nativeOnly[normalName(name)]; native {
			return nativeMessage(name, "") + ". " + nativeHint(name)
		}
		return "Add " + name + " to requirements.txt, or the file " + name + ".py to the function. A package's name can differ from its module's."
	case "go":
		return "Run go get " + name + ", or write it into go.mod."
	case "rust":
		return "If " + name + " is a crate, add it: cargo add " + name + "."
	}
	if parts := strings.Split(name, "/"); strings.HasPrefix(name, "@") {
		name = strings.Join(parts[:min(2, len(parts))], "/")
	} else {
		name = parts[0]
	}
	return "Install it: npm install " + name + ". Deploy package.json and package-lock.json with the function."
}

func startHint(message string) string {
	switch {
	case strings.Contains(message, "Intl"):
		return "The JavaScript engine of WebAssembly functions has no Intl. Format dates and numbers yourself or with a package that brings its own data."
	case strings.Contains(message, "during request handling"), strings.Contains(message, "initialization"), strings.Contains(message, "was called while"):
		return "Code outside of the handlers runs once, while the function is compiled: there are no timers, no requests and no variables then. Move this into a handler."
	case strings.Contains(message, "regular expression"), strings.Contains(message, "regexp"):
		return "The JavaScript engine of WebAssembly functions has no \\p{...} in regular expressions. List the characters instead."
	}
	return "Code outside of the handlers runs once, while the function is compiled. This error happened there."
}

func pythonHint(code, message string) string {
	switch {
	case strings.Contains(message, "_ssl") || strings.Contains(message, "_socket"):
		return "Python has no sockets and no TLS of its own in WebAssembly. Send HTTP requests with poll_loop.send of componentize-py, or use a Python function in a container (runner Source functions)."
	case code == "KeyError" || code == "FileNotFoundError":
		return "Code outside of the handlers runs once, while the function is compiled: variables are not set then, and only the function's own files are there."
	}
	return ""
}

// ---- cargo ----

type rustSpan struct {
	File        string  `json:"file_name"`
	Line        int     `json:"line_start"`
	EndLine     int     `json:"line_end"`
	Column      int     `json:"column_start"`
	EndColumn   int     `json:"column_end"`
	Primary     bool    `json:"is_primary"`
	Label       string  `json:"label"`
	Replacement *string `json:"suggested_replacement"`
	Expansion   *struct {
		Span rustSpan `json:"span"`
	} `json:"expansion"`
}

type rustMessage struct {
	Reason   string `json:"reason"`
	Manifest string `json:"manifest_path"`
	Message  struct {
		Message string `json:"message"`
		Level   string `json:"level"`
		Code    *struct {
			Code string `json:"code"`
		} `json:"code"`
		Spans    []rustSpan `json:"spans"`
		Children []struct {
			Message string     `json:"message"`
			Level   string     `json:"level"`
			Spans   []rustSpan `json:"spans"`
		} `json:"children"`
	} `json:"message"`
}

var (
	rustSummary = regexp.MustCompile(`^(aborting due to |could not compile |\d+ warnings? emitted|For more information |Some errors have detailed )`)
	rustCrateOf = regexp.MustCompile("(?:unresolved import `|unlinked crate `|undeclared crate or module `|can't find crate for `|crate or module `)(?:::)?([A-Za-z_][A-Za-z0-9_]*)")
	linkReason  = regexp.MustCompile(`(?:undefined symbol|error): .*`)
	ownModules  = []string{"crate", "self", "super", "std", "core", "alloc"}
)

func (r *reader) rust(l []byte) {
	var m rustMessage
	if json.Unmarshal(l, &m) != nil || m.Reason != "compiler-message" {
		return
	}
	say := m.Message
	d := Diagnostic{Message: say.Message, Severity: severityError}
	if say.Level == severityWarning {
		d.Severity = severityWarning
	} else if !strings.HasPrefix(say.Level, severityError) {
		return
	}
	if rustSummary.MatchString(say.Message) {
		return
	}
	if say.Code != nil {
		d.Code = say.Code.Code
	}
	if len(m.Manifest) > 4096 {
		return
	}
	folder := path.Dir(m.Manifest)
	label := ""
	for _, s := range say.Spans {
		if !s.Primary {
			continue
		}
		if label == "" {
			label = s.Label
		}
		if p, ok := r.rustPlace(&s, folder); ok {
			r.locate(&d, p)
			label = s.Label
			break
		}
	}
	if label != "" && !strings.Contains(say.Message, label) {
		d.Message += "\n" + label
	}
	if d.File == "" && len(say.Spans) > 0 {
		d.Generated = true
		if d.Severity == severityWarning {
			return // nobody can do something about it
		}
		if name := path.Base(folder); name != "app" && name != "." && name != "/" {
			d.Message = "in the crate " + name + ": " + d.Message
		}
	}
	for _, c := range say.Children {
		if c.Level != "help" || d.Hint != "" {
			continue
		}
		d.Hint = c.Message
		for _, s := range c.Spans {
			if s.Replacement != nil && strings.TrimSpace(*s.Replacement) != "" {
				d.Hint += ": " + strings.TrimSpace(*s.Replacement)
				break
			}
		}
	}
	if strings.HasPrefix(say.Message, "linking with ") { // its reason is among the notes, after a command line of many kilobytes
		reasons := 0
		for _, c := range say.Children {
			for l := range strings.Lines(c.Message) {
				if at := linkReason.FindString(l); at != "" && reasons < 10 {
					d.Message += "\n" + strings.TrimSpace(at)
					reasons++
				}
			}
		}
		if strings.Contains(d.Message, "undefined symbol") {
			d.Hint = "The function or one of its crates calls a function that nothing here has, mostly one of a C library, and WebAssembly has no C libraries. Look for a crate, or a feature of it, that uses Rust only."
		}
	}
	if name := rustCrateOf.FindStringSubmatch(say.Message); name != nil && d.File != "" && (d.Code == "E0432" || d.Code == "E0433" || d.Code == "E0463") && !slices.Contains(ownModules, name[1]) {
		d.Hint = strings.TrimSpace(missingModule("rust", name[1]) + " " + d.Hint)
	}
	if d.Code == "E0601" {
		d.Hint = missingHandler["rust"]
	}
	r.add(d)
}

// rustPlace is where s is in the function's own code: a place in a macro of a
// package is followed outwards to the line that used the macro.
func (r *reader) rustPlace(s *rustSpan, folder string) (place, bool) {
	for range 64 {
		// rustc names files from the workspace's folder, which is the crate's or one above it.
		for dir, up := folder, 0; up < 8 && (dir == "/app" || strings.HasPrefix(dir, "/app/")); dir, up = path.Dir(dir), up+1 {
			if f := r.userFile(s.File, strings.TrimPrefix(strings.TrimPrefix(dir, "/app"), "/")); f != "" {
				return place{f, s.Line, s.Column, s.EndLine, s.EndColumn, "char"}, true
			}
			if dir == "/app" {
				break
			}
		}
		if s.Expansion == nil {
			break
		}
		s = &s.Expansion.Span
	}
	return place{}, false
}

var (
	cargoArrow    = regexp.MustCompile(`^\s*--> (.+?):(\d+):(\d+)$`)
	cargoManifest = regexp.MustCompile("manifest at `([^`]+)`")
	cargoLine     = regexp.MustCompile(`TOML parse error at line (\d+), column (\d+)`)
	cargoPackage  = regexp.MustCompile("no matching package (?:named|found) `?([A-Za-z0-9_-]+)")
	cargoStart    = regexp.MustCompile(`^error(\[\w+\])?: (.*)$`)
)

// cargo reads the errors that cargo itself writes, as text: a broken Cargo.toml, a missing package, a build script.
func (r *reader) cargo() {
	for i := 0; i < len(r.text) && len(r.list) < 100; i++ {
		m := cargoStart.FindStringSubmatch(r.text[i])
		if m == nil || rustSummary.MatchString(m[2]) {
			continue
		}
		message := []string{m[2]}
		d := Diagnostic{Severity: severityError}
		for i+1 < len(r.text) && len(message) < 60 && !cargoStart.MatchString(r.text[i+1]) && !strings.HasPrefix(r.text[i+1], "warning: ") {
			i++
			l := r.text[i]
			message = append(message, l)
			if at := cargoArrow.FindStringSubmatch(l); at != nil && d.File == "" {
				if f := r.manifest(at[1]); f != "" {
					r.locate(&d, place{file: f, line: number(at[2]), column: number(at[3]), unit: "char"})
				}
			}
		}
		whole := strings.Join(message, "\n")
		if d.File == "" {
			if at := cargoManifest.FindStringSubmatch(whole); at != nil {
				p := place{file: r.manifest(at[1]), unit: "char"}
				if l := cargoLine.FindStringSubmatch(whole); l != nil {
					p.line, p.column = number(l[1]), number(l[2])
				}
				r.locate(&d, p)
			}
		}
		if d.Line > 0 { // the rest of the message draws the place again
			whole, _, _ = strings.Cut(whole, "\n")
		}
		d.Message = whole
		if p := cargoPackage.FindStringSubmatch(whole); p != nil {
			d.Hint = "Check the name of " + p[1] + " in Cargo.toml: cargo search " + p[1] + " lists the crates that are called so."
		}
		if strings.Contains(whole, "custom build command") {
			d.Hint = "The crate's build script failed. Many of them compile C code, which this build has no compiler for: look for a feature of the crate that uses Rust only."
		}
		r.add(d)
	}
}

// manifest is the Cargo.toml that cargo calls name: absolute, or seen from the crate's or the workspace's folder.
func (r *reader) manifest(name string) string {
	if f := r.userFile(name, "."); f != "" {
		return f
	}
	found := ""
	for f := range r.files {
		if strings.HasSuffix(f, "/"+name) {
			if found != "" {
				return "" // more than one: which is not said
			}
			found = f
		}
	}
	return found
}

func number(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ---- Go ----

var (
	goPlace   = regexp.MustCompile(`^(?:Error: )?(?:'go build' command failed: )?(?:go: )?(.+?\.go|(?:.*/)?go\.(?:mod|work|sum)):(\d+)(?::(\d+))?: (.*)$`)
	goModule  = regexp.MustCompile(`(?:no required module provides package|cannot find module providing package|missing go\.sum entry for module providing package) ([^\s;:]+)`)
	goStd     = regexp.MustCompile(`package (\S+) is not in std`)
	goNoise   = regexp.MustCompile(`^(go: (downloading|finding|found|added|upgraded|to add|warning)|# |Trying again )`)
	goVersion = regexp.MustCompile(`requires go >= ([0-9.a-z]+)`)
	goNeedsC  = regexp.MustCompile(`build constraints exclude all Go files|C source files not allowed when not using cgo|could not import C `)
)

// goAgain is what go.sh prints before it builds once more: the errors before it may be solved.
const goAgain = "Trying again with the modules that the code asks for."

func (r *reader) golang(l string) {
	if strings.HasPrefix(l, "\t") && r.goAt > 0 { // "\thave (int)", "\tgo get x"
		d := &r.list[r.goAt-1]
		if goModule.MatchString(d.Message) || len(d.Message)+len(l) > maxMessage {
			return // the hint says it
		}
		delete(r.seen, *d)
		d.Message += "\n" + clean(l, maxMessage)
		r.seen[*d] = true
		return
	}
	r.goAt = 0
	m := goPlace.FindStringSubmatch(l)
	if m == nil {
		return
	}
	d := Diagnostic{Message: m[4], Severity: severityError}
	file := r.userFile(m[1], r.folder)
	if file == "" { // go.mod is named from the module's folder, a package's files from where go ran
		file = r.userFile(m[1], ".")
	}
	if file != "" {
		r.locate(&d, place{file: file, line: number(m[2]), column: number(m[3]), unit: "byte"})
	} else {
		d.Generated = true
		d.Message = "in " + path.Base(path.Dir(m[1])) + "/" + path.Base(m[1]) + ": " + d.Message
	}
	d.Hint = goHint(m[4])
	n := len(r.list)
	r.add(d)
	if len(r.list) > n {
		r.goAt = len(r.list)
	}
}

func goHint(message string) string {
	if m := goModule.FindStringSubmatch(message); m != nil {
		return missingModule("go", clean(m[1], 200))
	}
	if m := goStd.FindStringSubmatch(message); m != nil {
		return "Go itself has no package " + clean(m[1], 200) + ". A package of yours starts with the module's name in go.mod, one from elsewhere with its site: go get example.com/name."
	}
	if m := goVersion.FindStringSubmatch(message); m != nil {
		return "Kild compiles with " + Of("go").Runtime + ". Lower the go line in go.mod, or the version of the module that asks for a newer one; or set a newer image in functions.wasm.build.images.go."
	}
	if strings.Contains(message, "updates to go.mod needed") || strings.Contains(message, "missing go.sum entry") {
		return "go.mod and go.sum do not fit together. Run go mod tidy on your computer and deploy both files."
	}
	if goNeedsC.MatchString(message) {
		return "This package needs C code or is made for another system, and a WebAssembly function has neither. Look for a package that is Go only, or run this function in a container (runner Source functions)."
	}
	if strings.Contains(message, "function main is undeclared") {
		return "Add func main() {}: it is never called, but Go wants one."
	}
	return ""
}

// goText reads the errors of the go command that have no place.
func (r *reader) goText() {
	for i, l := range r.text {
		l = strings.TrimPrefix(strings.TrimPrefix(l, "Error: "), "'go build' command failed: ")
		if goNoise.MatchString(l) || goPlace.MatchString(r.text[i]) {
			continue
		}
		if strings.HasPrefix(l, "go: ") || goStd.MatchString(l) || strings.Contains(l, "function main is undeclared") || goModule.MatchString(l) || goNeedsC.MatchString(l) {
			r.add(Diagnostic{Severity: severityError, Message: strings.TrimPrefix(l, "go: "), Hint: goHint(l)})
		}
	}
}

// ---- the end ----

func (r *reader) errors() bool {
	return slices.ContainsFunc(r.list, func(d Diagnostic) bool { return d.Severity == severityError })
}

func (r *reader) finish(failed bool, memoryMB int) {
	if !failed { // it worked in the end: an error is of a first try
		r.list = slices.DeleteFunc(r.list, func(d Diagnostic) bool { return d.Severity == severityError })
		return
	}
	var first []Diagnostic
	if r.exit == 137 || r.memory && !r.errors() {
		first = append(first, Diagnostic{Severity: severityError, Message: "The compiler ran out of memory",
			Hint: "It may use " + megabytes(memoryMB) + ": the setting functions.wasm.build.memory_mb. If the server's own memory ran out, lower it or give the server more memory; otherwise raise it."})
	}
	missing := slices.ContainsFunc(r.list, func(d Diagnostic) bool { return goModule.MatchString(d.Message) })
	if r.network && (missing || !r.errors()) { // Go also names the module that it could not download
		first = append(first, Diagnostic{Severity: severityError, Message: "The packages of the function could not be downloaded", Hint: offline})
	}
	if !r.errors() && len(first) == 0 {
		switch r.id {
		case "rust":
			r.cargo()
		case "go":
			r.goText()
		}
	}
	if !r.errors() && len(first) == 0 {
		first = append(first, Diagnostic{Severity: severityError, Message: r.last(), Hint: "Read all that the compiler printed: Show the compiler's output in the menu below the code, kild function <name> compile --output in a terminal, or the build log of the deployment."})
	}
	slices.SortStableFunc(r.list, func(a, b Diagnostic) int {
		switch a.Severity {
		case b.Severity:
			return 0
		case severityError:
			return -1
		}
		return 1
	})
	r.list = append(first, r.list...)
}

// last is the end of the output, for a failure that nothing explains.
func (r *reader) last() string {
	var lines []string
	for i := len(r.text) - 1; i >= 0 && len(lines) < 10; i-- {
		if l := clean(r.text[i], 400); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return fmt.Sprintf("The compiler ended with status %d and printed nothing", max(r.exit, 1))
	}
	slices.Reverse(lines)
	return "The compiler failed:\n" + strings.Join(lines, "\n")
}
