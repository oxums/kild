package issues

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Rules is the version of the rules that make a fingerprint. It is part of
// each one and kept with the issue: better rules make new fingerprints for new
// events and leave the issues there are alone. Raise it with every change
// that would give a recorded trace another fingerprint.
const Rules = 1

// What is not the app's own code, by where its file is or how its function is called.
var (
	libFiles = []string{"node_modules/", "node:", "internal/", "ext:", "bun:", "native", "<anonymous>", "jsr.io/", "deno.land/", // JavaScript
		"site-packages/", "dist-packages/", "/lib/python", "<frozen ", // Python
		"/go/pkg/mod/", "/vendor/", "_testmain.go", // Go, PHP
		"/gems/", "/lib/ruby/", "<internal:", // Ruby
		"/rustc/", "/library/std/", "/library/core/", "/library/alloc/", ".cargo/registry/", ".cargo/git/", // Rust
		"dart:", "[internal function]"}
	libCalls = []string{"java.", "javax.", "jakarta.", "jdk.", "sun.", "com.sun.", "kotlin.", "kotlinx.", "scala.", "groovy.", "clojure.",
		"org.springframework.", "org.apache.", "org.hibernate.", "org.eclipse.jetty.", "org.junit.", "io.netty.", "io.undertow.", "reactor.", "io.quarkus.", "io.micronaut.",
		"com.zaxxer.hikari.", "org.postgresql.", "com.mysql.", "com.mongodb.", "com.fasterxml.", "com.google.", "io.grpc.", "software.amazon.", "com.amazonaws.",
		"System.", "Microsoft.", "Npgsql.", "MySqlConnector.", "StackExchange.Redis.", "Grpc."} // Java and .NET
	rustCalls = []string{"std::", "core::", "alloc::", "<alloc::", "<core::", "<std::", "rust_", "__rust", "_rust", "_main", "__libc", "_start", "tokio::", "<tokio::"}
	// Elixir's frames name the application a file is from.
	elixirApps = []string{"elixir", "stdlib", "kernel", "erts", "logger", "ex_unit", "mix", "iex", "eex", "ssl", "crypto", "inets", "phoenix", "phoenix_live_view", "phoenix_html",
		"phoenix_pubsub", "plug", "plug_cowboy", "bandit", "thousand_island", "cowboy", "ranch", "ecto", "ecto_sql", "db_connection", "postgrex", "myxql", "telemetry", "finch", "mint",
		"req", "tesla", "oban", "broadway", "gen_stage", "absinthe", "jason"}
	goStd = []string{"archive", "cmp", "compress", "container", "embed", "flag", "hash", "image", "mime", "path", "unicode", "runtime", "net", "os", "sync", "syscall", "internal", "reflect", "encoding", "testing", "database", "bufio", "bytes", "context", "fmt", "io", "strings", "time",
		"sort", "slices", "maps", "errors", "log", "math", "crypto", "html", "text", "regexp", "strconv", "iter", "unsafe"}
)

// marker says which frames are the app's own.
type marker struct{ exclude, include []string }

func (m marker) mark(tr *IssueTrace) {
	for i := range tr.Exceptions {
		for k := range tr.Exceptions[i].Frames {
			f := &tr.Exceptions[i].Frames[k]
			f.App = m.app(tr.Language, *f)
		}
	}
}

func (m marker) app(lang string, f IssueFrame) bool {
	file := strings.ReplaceAll(f.File, `\`, "/")
	if hasPattern(m.include, file, f.Function) {
		return true
	}
	if hasPattern(m.exclude, file, f.Function) || f.Library || file == "" && f.Function == "" {
		return false
	}
	prefix := func(list []string, s string) bool {
		return slices.ContainsFunc(list, func(p string) bool { return strings.HasPrefix(s, p) })
	}
	switch lang {
	case "java", "dotnet":
		return !prefix(libCalls, strings.TrimPrefix(f.Function, "app//")) && !strings.Contains(f.Function, "$$Lambda")
	case "rust":
		if prefix(rustCalls, f.Function) || f.Function != "" && f.File == "" {
			return false
		}
	case "elixir":
		if app, _, ok := strings.Cut(file, "/"); ok && slices.Contains(elixirApps, app) || file == "" {
			return false
		}
	case "go":
		if f.Function == "panic" || strings.Contains(file, "@v") { // -trimpath writes a module's version
			return false
		}
		if i := strings.LastIndex(file, "/go/src/"); i >= 0 { // the toolchain's, or an app under GOPATH
			file = file[i+len("/go/src/"):]
		}
		if first, _, ok := strings.Cut(file, "/"); ok && first != "" && slices.Contains(goStd, first) {
			return false
		}
	case "php":
		if file == "" {
			return false
		}
	case "javascript":
		if file == "" {
			return false
		}
	}
	return !slices.ContainsFunc(libFiles, func(p string) bool {
		if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") && p != "internal/" {
			return strings.Contains(file, p)
		}
		return strings.HasPrefix(file, p)
	})
}

// hasPattern: a pattern is a part of the file's path or of the function's name; * stands for anything.
func hasPattern(list []string, file, fn string) bool {
	return slices.ContainsFunc(list, func(p string) bool { return wild(p, file) || wild(p, fn) })
}

func wild(p, s string) bool {
	if s == "" {
		return false
	}
	for _, part := range strings.Split(p, "*") {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return true
}

// fingerprint names the kind of an error: the type of the innermost one and
// its topmost frames that are the app's own (all, when none is), or, without a
// trace, the type and the message without what changes from one print to the
// next. Google Error Reporting and Sentry group the same way.
//
// frames below zero asks for all there is to tell errors apart by: every frame
// and the message. "These are different" ends there (Service.Split).
func fingerprint(tr *IssueTrace, frames int) string {
	e := tr.cause()
	list := topFrames(tr.origin())
	if frames >= 0 {
		list = list[:min(frames, len(list))]
	}
	h := sha256.New()
	add := func(s string) { h.Write([]byte(s)); h.Write([]byte{0}) }
	add(itoa(Rules))
	add(steady(e.Type))
	for _, f := range list {
		add(f)
	}
	if len(list) == 0 || frames < 0 || !slices.ContainsFunc(list, func(f string) bool { return f[0] != '|' }) {
		add(template(e.Message))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// customPrint is a fingerprint that the app made itself; {{ default }} in it stands for Kild's.
func customPrint(parts []string, base string) string {
	byDefault := func(p string) bool { return strings.ReplaceAll(p, " ", "") == "{{default}}" }
	if len(parts) == 1 && byDefault(parts[0]) {
		return base
	}
	h := sha256.New()
	h.Write([]byte("custom\x00"))
	for _, p := range parts {
		if byDefault(p) {
			p = base
		}
		h.Write([]byte(p + "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// origin is the error whose frames say where it came from: the cause, or, when no
// frame of that is the app's (a driver's error a library wrapped), the nearest one that has some.
func (t *IssueTrace) origin() *IssueException {
	own := func(i int) bool {
		return i >= 0 && i < len(t.Exceptions) && slices.ContainsFunc(t.Exceptions[i].Frames, func(f IssueFrame) bool { return f.App })
	}
	for d := range t.Exceptions {
		for _, i := range []int{t.Cause - d, t.Cause + d} {
			if own(i) {
				return &t.Exceptions[i]
			}
		}
	}
	return t.cause()
}

// topFrames are the names of the frames that count, repeated runs written once.
func topFrames(e *IssueException) []string {
	app := slices.ContainsFunc(e.Frames, func(f IssueFrame) bool { return f.App })
	var out []string
	for _, f := range e.Frames {
		if app && !f.App {
			continue
		}
		out = append(out, steady(f.Function)+"|"+steadyFile(f.File))
		for p := 1; p <= 12 && 2*p <= len(out); p++ { // a sequence printed again: recursion
			if slices.Equal(out[len(out)-2*p:len(out)-p], out[len(out)-p:]) {
				out = out[:len(out)-p]
				break
			}
		}
	}
	return out
}

var (
	reAddress  = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	reLambda   = regexp.MustCompile(`\$\$?Lambda[$/\w.]*|\$\$[A-Za-z]+\$\$[0-9a-f]+|(lambda\$\w+\$|GeneratedMethodAccessor|GeneratedConstructorAccessor|c__DisplayClass|b__|d__|g__\w+\|)[\d_]+|\.func\d+(?:\.\d+)*|::h[0-9a-f]{16}$`)
	reGenerics = regexp.MustCompile(`\[(?:\.\.\.|[\w./*,\s]+)\]`)
	reHashDir  = regexp.MustCompile(`^(?:[0-9a-f]{7,}|\d{4,}|[0-9a-f]{8}-[0-9a-f-]{27})$`)
	reTemplate = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|` + "`[^`]*`" + `|“[^”]*”` +
		`|[\w.+-]+@[\w-]+\.[\w.-]+` + // mail
		`|\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b` +
		`|\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun),? \d.*?\d\d:\d\d:\d\d|\b0x[0-9a-fA-F]+\b|\b[0-9a-fA-F]*\d[0-9a-fA-F]{7,}\b` +
		`|\b[\w]*_[0-9A-Za-z]*\d[0-9A-Za-z]{7,}\b` + // ids with a prefix: usr_01hx…
		`|[-+]?\d[\d.,:]*(?:[a-zµ]{1,2}\b)?`)
	reQuoted = regexp.MustCompile(`(^|[\s(\[{=:,])'[^']*'`)
)

// steady is a name without addresses and the numbers compilers make up.
func steady(s string) string {
	s = reAddress.ReplaceAllString(s, "*")
	s = reLambda.ReplaceAllString(s, "${1}*")
	return reGenerics.ReplaceAllString(s, "")
}

// steadyFile is a file's path without the hash a build put into its name, and
// without folders that are a hash or a number.
func steadyFile(f string) string {
	f = strings.ReplaceAll(f, `\`, "/")
	if i := strings.Index(f, "://"); i >= 0 {
		f = f[i+3:]
	}
	f, _, _ = strings.Cut(f, "?")
	parts := strings.Split(f, "/")
	for i, p := range parts {
		if i < len(parts)-1 {
			if reHashDir.MatchString(p) {
				parts[i] = "*"
			}
			continue
		}
		ext := path.Ext(p)
		base := strings.TrimSuffix(p, ext)
		cut := 0
		for k := 0; k <= len(base); k++ {
			if k < len(base) && base[k] != '-' && base[k] != '.' && base[k] != '_' {
				continue
			}
			if tok := base[cut:k]; cut > 0 && madeUp(tok) || reHashDir.MatchString(base[cut:k]) {
				base = base[:cut] + "*" + base[k:]
				k = cut + 1
			}
			cut = k + 1
		}
		parts[i] = base + ext
	}
	return strings.Join(parts, "/")
}

// madeUp: a part of a file name that a bundler wrote: index-a1b2c3.js, index-DiwrgTda.js.
func madeUp(s string) bool {
	if len(s) < 6 || len(s) > 64 {
		return false
	}
	digit, upper, lower := 0, 0, 0
	for i := range len(s) {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digit++
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= 'a' && c <= 'z':
			lower++
		default:
			return false
		}
	}
	return digit > 0 || len(s) == 8 && upper > 0 && lower > 0 && s[0] >= 'A' && s[0] <= 'Z' && s[1:] != strings.ToLower(s[1:]) || upper == len(s) && len(s) == 8
}

// template is a message without numbers, ids, quoted text, addresses and dates.
func template(msg string) string {
	msg, _, _ = strings.Cut(strings.TrimSpace(msg), "\n")
	msg = cut(msg, 300)
	msg = reQuoted.ReplaceAllString(msg, "${1}*")
	msg = reTemplate.ReplaceAllString(msg, "*")
	return strings.Join(strings.Fields(msg), " ")
}

// culprit is where an error came from: the topmost frame of the app.
func culprit(e *IssueException) (fn, file string, line int) {
	for _, f := range e.Frames {
		if f.App {
			return f.Function, f.File, f.Line
		}
	}
	if len(e.Frames) > 0 {
		return e.Frames[0].Function, e.Frames[0].File, e.Frames[0].Line
	}
	return "", "", 0
}
