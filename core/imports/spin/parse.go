// Package spin reads a Spin application's manifest (spin.toml, versions 1 and
// 2) and says what each part of it becomes in Kild (D367). It is pure: files,
// registries and the environment are the API's business (core/api,
// ops_imports_spin.go).
//
// The format, from Spin's own source at commit 61483f9
// (github.com/spinframework/spin): crates/manifest/src/schema/{v1,v2,common}.rs,
// crates/http/src/config.rs, crates/routes/src/lib.rs (which route wins) and
// crates/outbound-networking-config/src/allowed_hosts.rs. A preview that
// changes nothing and lists everything before one button is how Render's
// Blueprints, Railway's staged changes and Terraform's plan do it.
package spin

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// Limits bound what a manifest may hold (settings imports.spin.*).
type Limits struct {
	MaxBytes      int
	MaxComponents int
	MaxEntries    int // variables, and triggers
}

// Error is why a manifest cannot be read, where, and what to change.
type Error struct {
	Line      int // 0: the file as a whole
	What, Fix string
}

func (e *Error) Error() string {
	at := ""
	if e.Line > 0 {
		at = fmt.Sprintf("line %d: ", e.Line)
	}
	return at + e.What + ". " + e.Fix
}

// App is a manifest, both versions in one shape.
type App struct {
	Version    int
	Name       string
	Variables  []Variable  // by name
	Components []Component // in id order (version 1: as written)
	Triggers   []Trigger
	Notes      []Note
}

// Note is something in the file that is not used, and why.
type Note struct {
	Line int
	Text string
}

// Variable is one of the application's variables.
type Variable struct {
	Name, Description string
	Default           string
	HasDefault        bool
	Required, Secret  bool
	Line              int
}

// Component is one WebAssembly component.
type Component struct {
	ID           string
	Source       Source
	Files        bool
	Outbound     []string // allowed_outbound_hosts as written; empty: none
	KV           []string
	SQLite       []string
	AI           []string
	Env          map[string]string
	Vars         map[string]string // templates
	Build        *Build
	Dependencies bool
	Line         int
}

// Source is where the component's binary is: one of Path, URL or Package.
type Source struct {
	Path                       string
	URL, Digest                string
	Registry, Package, Version string
}

// Build is how the author builds it.
type Build struct{ Command, Workdir string }

// Trigger starts a component, or answers by itself (Static).
type Trigger struct {
	Type      string
	Component string // "" when Static
	Route     string
	Private   bool
	Static    *Static
	Wagi      bool
	Middle    bool // has middleware
	Cron      string
	Line      int
}

// Static is a fixed answer of a route.
type Static struct {
	Status int
	Body   bool
}

const maxDepth = 16

var (
	idRE    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	varRE   = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	labelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	typeRE  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	segRE   = regexp.MustCompile(`^[A-Za-z0-9._~!$&'()*+,;=:@%-]+$`)
	paramRE = regexp.MustCompile(`^:[A-Za-z_][A-Za-z0-9_-]*$`)
)

// Clean is a text from the file for people to read: one line, no control or
// invisible direction characters, not endless.
func Clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	if rs := []rune(s); len(rs) > 160 {
		s = string(rs[:160]) + "…"
	}
	return s
}

// Parse reads a manifest.
func Parse(data []byte, l Limits) (app *App, err error) {
	if len(data) > l.MaxBytes {
		return nil, &Error{0, fmt.Sprintf("the manifest has %d bytes, more than the %d allowed", len(data), l.MaxBytes), "Check that it is a spin.toml, or have an admin raise imports.spin.max_bytes"}
	}
	if !utf8.Valid(data) {
		return nil, &Error{0, "the manifest is not UTF-8 text", "Save spin.toml as UTF-8 and try again"}
	}
	w := &walk{lines: map[string]int{}}
	defer func() { // tbl.fail: the first problem ends the reading
		if r := recover(); r != nil {
			e, ok := r.(*Error)
			if !ok {
				panic(r)
			}
			app, err = nil, e
		}
	}()
	w.index(data)
	m := map[string]any{}
	if uerr := toml.Unmarshal(data, &m); uerr != nil {
		line, what := 0, uerr.Error()
		var de *toml.DecodeError
		if errors.As(uerr, &de) {
			line, _ = de.Position()
		}
		return nil, &Error{line, "this is not valid TOML (" + Clean(what) + ")", "Correct that line; `spin doctor` finds such mistakes too"}
	}
	root := tbl{w, "", m}
	version := root.m["spin_manifest_version"]
	if version == nil {
		version = root.m["spin_version"]
	}
	app = &App{}
	switch v := fmt.Sprint(version); v {
	case "2":
		app.Version = 2
		app.v2(root, l)
	case "1":
		app.Version = 1
		app.v1(root, l)
	case "<nil>":
		return nil, &Error{0, "there is no spin_manifest_version", "Give the spin.toml of a Spin application, or add spin_manifest_version = 2 at its top"}
	default:
		root.fail("spin_manifest_version", fmt.Sprintf("manifest version %q is not one Kild knows", Clean(v)), "Kild reads versions 1 and 2")
	}
	app.check(l)
	app.Notes = w.notes
	return app, nil
}

// components is asked before they are read, so that the first of ten thousand is not what the error is about.
func (l Limits) components(n int) {
	if n > l.MaxComponents {
		panic(&Error{0, fmt.Sprintf("the application has %d components, more than the %d allowed", n, l.MaxComponents), "Split the application, or have an admin raise imports.spin.max_components"})
	}
}

// check is what both versions have in common.
func (a *App) check(l Limits) {
	l.components(len(a.Components)) // again: version 2 can write them into triggers
	if n := max(len(a.Variables), len(a.Triggers)); n > l.MaxEntries {
		panic(&Error{0, fmt.Sprintf("the application has %d variables or triggers, more than the %d allowed", n, l.MaxEntries), "Remove some, or have an admin raise imports.spin.max_entries"})
	}
	ids := map[string]bool{}
	for _, c := range a.Components {
		if ids[c.ID] {
			panic(&Error{c.Line, fmt.Sprintf("two components are called %q", c.ID), "Give each component its own id"})
		}
		ids[c.ID] = true
	}
	for _, t := range a.Triggers {
		if t.Component != "" && !ids[t.Component] {
			panic(&Error{t.Line, fmt.Sprintf("the %s trigger starts the component %q, which the file does not have", t.Type, Clean(t.Component)), fmt.Sprintf("Add [component.%s], or correct the name", Clean(t.Component))})
		}
	}
	known := map[string]bool{}
	for _, v := range a.Variables {
		known[v.Name] = true
	}
	for _, c := range a.Components {
		for _, k := range slices.Sorted(maps.Keys(c.Vars)) {
			names, err := templateNames(c.Vars[k])
			if err != nil {
				panic(&Error{c.Line, fmt.Sprintf("the variable %s of component %s: %v", k, c.ID, err), "Write it like \"{{ name }}\""})
			}
			for _, n := range names {
				if !known[n] {
					panic(&Error{c.Line, fmt.Sprintf("the variable %s of component %s uses {{ %s }}, which is not under [variables]", k, c.ID, Clean(n)), fmt.Sprintf("Add %s to [variables], or correct the name", Clean(n))})
				}
			}
		}
	}
}

func (a *App) v2(root tbl, l Limits) {
	root.known("spin_manifest_version", "application", "variables", "trigger", "component")
	ap := root.table("application")
	a.Name = ap.name()
	ap.known("name", "version", "description", "authors", "trigger")
	a.Variables = root.variables("variables")
	comps := root.table("component")
	l.components(len(comps.m))
	for _, id := range slices.Sorted(maps.Keys(comps.m)) {
		a.Components = append(a.Components, comps.table(id).component(id))
	}
	trig := root.table("trigger")
	for _, typ := range slices.Sorted(maps.Keys(trig.m)) {
		if !typeRE.MatchString(typ) {
			trig.fail(typ, fmt.Sprintf("%q is not a trigger type", Clean(typ)), "Write it like [[trigger.http]]")
		}
		for i, t := range trig.tables(typ) {
			tr := Trigger{Type: typ, Line: t.line("")}
			switch c := t.m["component"].(type) {
			case string:
				tr.Component = c
			case map[string]any: // a component written into its trigger
				tr.Component = fmt.Sprintf("%s-%d", typ, i+1)
				for n := 2; slices.ContainsFunc(a.Components, func(o Component) bool { return o.ID == tr.Component }); n++ {
					tr.Component = fmt.Sprintf("%s-%d-%d", typ, i+1, n)
				}
				a.Components = append(a.Components, t.table("component").component(tr.Component))
			}
			switch typ {
			case "http":
				t.http(&tr)
				t.known("route", "component", "static_response", "executor", "dependencies", "id")
			case "cron":
				tr.Cron = t.str("cron_expression")
				t.known("cron_expression", "component", "id")
			}
			a.Triggers = append(a.Triggers, tr)
		}
	}
}

func (a *App) v1(root tbl, l Limits) {
	root.known("spin_manifest_version", "spin_version", "name", "version", "description", "authors", "trigger", "variables", "component")
	a.Name = root.name()
	a.Variables = root.variables("variables")
	at := root.table("trigger")
	typ := at.str("type")
	if !typeRE.MatchString(typ) {
		root.fail("trigger", "the application does not say what starts it", `Add trigger = { type = "http" }, as version 1 wants`)
	}
	base := strings.TrimSuffix(at.str("base"), "/")
	comps := root.tables("component")
	l.components(len(comps))
	for _, c := range comps {
		id := c.str("id")
		// Version 1 had no list for databases, and Spin allows every one: nothing says that a component uses one.
		a.Components = append(a.Components, c.component(id))
		t := c.table("trigger")
		tr := Trigger{Type: typ, Component: id, Line: c.line("trigger"), Cron: t.str("cron_expression")}
		if typ == "http" {
			t.http(&tr)
			if base != "" && !tr.Private {
				tr.Route = t.route("base", base+tr.Route)
			}
		}
		a.Triggers = append(a.Triggers, tr)
	}
}

// http reads what an HTTP trigger has of its own.
func (t tbl) http(tr *Trigger) {
	if r, ok := t.m["route"].(map[string]any); ok {
		if r["private"] != true {
			t.fail("route", "a route is a path or { private = true }", `Write it like route = "/api/..."`)
		}
		tr.Private = true
	} else if t.m["route"] == nil {
		t.fail("", "the HTTP trigger has no route", `Add route = "/..." for every path`)
	} else {
		tr.Route = t.route("route", t.str("route"))
	}
	tr.Wagi = strings.EqualFold(t.table("executor").str("type"), "wagi")
	tr.Middle = len(t.table("dependencies").m) > 0
	if s := t.table("static_response"); t.m["static_response"] != nil {
		tr.Static = &Static{Status: 200, Body: s.str("body") != ""}
		if n, ok := s.m["status_code"].(int64); ok && n >= 100 && n < 600 {
			tr.Static.Status = int(n)
		}
	}
	if (tr.Component == "") == (tr.Static == nil) {
		t.fail("", "an HTTP trigger has either a component or a static_response", `Add component = "<id of a component>", or remove one of the two`)
	}
}

// route is a route in one form: a leading slash, no trailing one.
func (t tbl) route(key, s string) string {
	bad := func(why string) {
		t.fail(key, fmt.Sprintf("the route %q %s", Clean(s), why), `Write it like "/users/:id" or "/files/..."`)
	}
	if len(s) > 1024 {
		bad("is over 1024 characters")
	}
	parts := strings.Split(strings.Trim(s, "/"), "/")
	for i, p := range parts {
		switch {
		case p == "" && len(parts) == 1:
		case p == "...":
			if i != len(parts)-1 {
				bad("has ... before its end")
			}
		case p == "." || p == "..":
			bad("has a . or .. in it")
		case strings.HasPrefix(p, ":") && !paramRE.MatchString(p), !segRE.MatchString(p):
			bad("has a part that no path can have")
		}
	}
	return "/" + strings.Join(parts, "/")
}

func (t tbl) name() string {
	n := strings.TrimSpace(t.str("name"))
	if n == "" || slug(n) == "" {
		t.fail("name", "the application has no name", `Add name = "my-app"`)
	}
	if len(n) > 100 {
		t.fail("name", "the application's name is over 100 characters", "Shorten it")
	}
	return Clean(n)
}

func (t tbl) variables(key string) []Variable {
	vs := t.table(key)
	var out []Variable
	for _, n := range slices.Sorted(maps.Keys(vs.m)) {
		if !varRE.MatchString(n) || len(n) > 128 {
			vs.fail(n, fmt.Sprintf("%q is not a variable name", Clean(n)), "Spin takes lowercase letters, digits and single underscores, starting with a letter")
		}
		v := vs.table(n)
		x := Variable{Name: n, Description: Clean(v.str("description")), Default: v.str("default"), HasDefault: v.m["default"] != nil,
			Required: v.boolean("required"), Secret: v.boolean("secret"), Line: vs.line(n)}
		if !x.HasDefault && !x.Required {
			vs.fail(n, fmt.Sprintf("the variable %s has neither required = true nor a default", n), "Add one of them")
		}
		v.known("description", "default", "required", "secret")
		out = append(out, x)
	}
	return out
}

func (t tbl) component(id string) Component {
	if !idRE.MatchString(id) {
		t.fail("", fmt.Sprintf("%q is not a component id", Clean(id)), "Use letters, digits and dashes, starting with a letter, at most 64")
	}
	c := Component{ID: id, Line: t.line(""), Files: t.m["files"] != nil, KV: t.labels("key_value_stores"), SQLite: t.labels("sqlite_databases"), AI: t.labels("ai_models"),
		Env: t.texts("environment"), Vars: t.texts("variables"), Dependencies: len(t.table("dependencies").m) > 0}
	for k, v := range t.texts("config") { // what version 1 called variables
		c.Vars[k] = v
	}
	for k := range c.Vars {
		if !varRE.MatchString(k) || len(k) > 128 {
			t.fail("variables", fmt.Sprintf("%q is not a variable name", Clean(k)), "Spin takes lowercase letters, digits and single underscores, starting with a letter")
		}
	}
	c.Outbound = t.list("allowed_outbound_hosts")
	if t.m["allowed_outbound_hosts"] == nil {
		for _, h := range t.list("allowed_http_hosts") { // the old name: hosts only
			switch {
			case h == "insecure:allow-all":
				c.Outbound = append(c.Outbound, "http://*:*", "https://*:*")
			case strings.Contains(h, "://"):
				c.Outbound = append(c.Outbound, h)
			default:
				c.Outbound = append(c.Outbound, "http://"+h, "https://"+h)
			}
		}
	}
	switch s := t.m["source"].(type) {
	case string:
		if s == "" || strings.ContainsFunc(s, unicode.IsControl) || strings.ContainsAny(s, `*?["`) {
			t.fail("source", fmt.Sprintf("%q is not a path to a .wasm file", Clean(s)), "Write the file's path without wildcards")
		}
		c.Source.Path = path.Clean(strings.ReplaceAll(s, `\`, "/"))
	case map[string]any:
		st := t.table("source")
		c.Source = Source{URL: st.str("url"), Digest: strings.ToLower(st.str("digest")), Registry: st.str("registry"), Package: st.str("package"), Version: st.str("version")}
		if (c.Source.URL == "") == (c.Source.Package == "") {
			t.fail("source", "the source is neither a file, a url nor a package", `Write it like "app.wasm", { url = "https://...", digest = "sha256:..." } or { registry = "ghcr.io", package = "acme:app", version = "1.0.0" }`)
		}
	default:
		t.fail("source", fmt.Sprintf("the component %s has no source", id), `Add source = "path/to/app.wasm"`)
	}
	if b := t.table("build"); t.m["build"] != nil {
		cmd, _ := b.m["command"].(string)
		if b.m["command"] != nil && cmd == "" {
			cmd = strings.Join(b.list("command"), " && ")
		}
		c.Build = &Build{Command: cmd, Workdir: path.Clean(strings.ReplaceAll(b.str("workdir"), `\`, "/"))}
	}
	t.known("id", "description", "source", "files", "exclude_files", "allowed_outbound_hosts", "allowed_http_hosts", "key_value_stores", "sqlite_databases", "ai_models",
		"environment", "variables", "config", "build", "dependencies", "dependencies_inherit_configuration", "trigger")
	return c
}

// ---- reading tables, with lines ----

// walk knows on which line every key is.
type walk struct {
	lines map[string]int
	notes []Note
}

// tbl is one table of the file. Its methods end the reading at the first wrong value (Parse recovers).
type tbl struct {
	w    *walk
	path string
	m    map[string]any
}

func (t tbl) at(key string) string {
	switch {
	case t.path == "":
		return key
	case key == "":
		return t.path
	}
	return t.path + "." + key
}

// line is where key is, or the nearest table around it.
func (t tbl) line(key string) int {
	for p := t.at(key); ; {
		if n := t.w.lines[p]; n > 0 {
			return n
		}
		i := strings.LastIndexByte(p, '.')
		if i < 0 {
			return 0
		}
		p = p[:i]
	}
}

func (t tbl) fail(key, what, fix string) { panic(&Error{t.line(key), what, fix}) }

func (t tbl) wrong(key, want string) {
	t.fail(key, fmt.Sprintf("%s is not %s", Clean(t.at(key)), want), "Correct its value")
}

func (t tbl) str(key string) string {
	switch v := t.m[key].(type) {
	case nil:
		return ""
	case string:
		if strings.ContainsRune(v, 0) {
			t.wrong(key, "a text: it has a NUL character")
		}
		return v
	}
	t.wrong(key, "a text in quotes")
	return ""
}

func (t tbl) boolean(key string) bool {
	switch v := t.m[key].(type) {
	case nil:
		return false
	case bool:
		return v
	}
	t.wrong(key, "true or false")
	return false
}

func (t tbl) table(key string) tbl {
	switch v := t.m[key].(type) {
	case nil:
		return tbl{t.w, t.at(key), map[string]any{}}
	case map[string]any:
		return tbl{t.w, t.at(key), v}
	}
	t.wrong(key, "a table")
	return tbl{}
}

func (t tbl) tables(key string) []tbl {
	if m, ok := t.m[key].(map[string]any); ok { // [trigger.http] for [[trigger.http]]
		return []tbl{{t.w, t.at(key), m}}
	}
	if t.m[key] == nil {
		return nil
	}
	list, ok := t.m[key].([]any)
	if !ok {
		t.wrong(key, "a list of tables")
	}
	out := make([]tbl, 0, len(list))
	for i, v := range list {
		m, ok := v.(map[string]any)
		if !ok {
			t.wrong(key, "a list of tables")
		}
		out = append(out, tbl{t.w, t.at(key) + "." + strconv.Itoa(i), m})
	}
	return out
}

func (t tbl) list(key string) []string {
	if t.m[key] == nil {
		return nil
	}
	list, ok := t.m[key].([]any)
	if !ok {
		t.wrong(key, "a list of texts")
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			t.wrong(key, "a list of texts")
		}
		if strings.ContainsFunc(s, unicode.IsControl) {
			t.wrong(key, "a list of texts: one has a control character")
		}
		out = append(out, s)
	}
	return out
}

func (t tbl) labels(key string) []string {
	out := t.list(key)
	for _, l := range out {
		if !labelRE.MatchString(l) && key != "ai_models" {
			t.fail(key, fmt.Sprintf("%q is not a label", Clean(l)), "Use letters, digits, - and _, at most 64")
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// texts is a table of texts. Numbers and booleans are written as text, as Spin's own loader does for the environment.
func (t tbl) texts(key string) map[string]string {
	s := t.table(key)
	out := map[string]string{}
	for k, v := range s.m {
		switch v.(type) {
		case int64, bool, float64:
			out[k] = fmt.Sprint(v)
		default:
			out[k] = s.str(k)
		}
	}
	return out
}

// known notes every key of the table that is not one of keys.
func (t tbl) known(keys ...string) {
	for _, k := range slices.Sorted(maps.Keys(t.m)) {
		if !slices.Contains(keys, k) {
			t.w.notes = append(t.w.notes, Note{t.line(k), fmt.Sprintf("%s is not used: it changes nothing here", Clean(t.at(k)))})
		}
	}
}

// index finds the line of every key, and refuses what is nested without end before anything else reads it.
func (w *walk) index(data []byte) {
	var p unstable.Parser
	p.Reset(data)
	line, upto := 1, 0
	lineAt := func(off int) int { // keys come in order
		if off > upto {
			line += strings.Count(string(data[upto:off]), "\n")
			upto = off
		}
		return line
	}
	arrays := map[string]int{}
	deep := func(off, n int) {
		if n > maxDepth {
			panic(&Error{lineAt(off), fmt.Sprintf("tables or lists are nested more than %d deep", maxDepth), "A spin.toml is never that deep: check that this is the right file"})
		}
	}
	var value func(at string, n *unstable.Node, depth int)
	key := func(at string, it unstable.Iterator, array bool, depth int) string {
		var parts []*unstable.Node
		for it.Next() {
			parts = append(parts, it.Node())
		}
		off := int(parts[0].Raw.Offset)
		deep(off, len(parts)+depth)
		for i, k := range parts {
			if at != "" {
				at += "."
			}
			at += string(k.Data)
			if w.lines[at] == 0 {
				w.lines[at] = lineAt(off)
			}
			last := i == len(parts)-1
			if array && last {
				arrays[at]++
			}
			if n := arrays[at]; n > 0 {
				at += "." + strconv.Itoa(n-1)
				if last {
					w.lines[at] = lineAt(off)
				}
			}
		}
		return at
	}
	value = func(at string, n *unstable.Node, depth int) {
		deep(upto, depth)
		switch n.Kind {
		case unstable.InlineTable:
			for it := n.Children(); it.Next(); {
				kv := it.Node()
				value(key(at, kv.Key(), false, depth), kv.Value(), depth+1)
			}
		case unstable.Array:
			i := 0
			for it := n.Children(); it.Next(); i++ {
				value(at+"."+strconv.Itoa(i), it.Node(), depth+1)
			}
		}
	}
	table := ""
	for p.NextExpression() {
		switch n := p.Expression(); n.Kind {
		case unstable.Table:
			table = key("", n.Key(), false, 0)
		case unstable.ArrayTable:
			table = key("", n.Key(), true, 0)
		case unstable.KeyValue:
			value(key(table, n.Key(), false, 0), n.Value(), 1)
		}
	}
}

var templateRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// templateNames are the variables a template uses.
func templateNames(s string) ([]string, error) {
	var out []string
	for _, m := range templateRE.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	if rest := templateRE.ReplaceAllString(s, ""); strings.Contains(rest, "{{") || strings.Contains(rest, "}}") {
		return nil, errors.New("it has {{ or }} without the other one")
	}
	return out, nil
}

// render fills a template in once: what a value holds is never a template itself, so nothing can go in circles.
func render(s string, value func(name string) string) string {
	return templateRE.ReplaceAllStringFunc(s, func(m string) string { return value(templateRE.FindStringSubmatch(m)[1]) })
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(slugRE.ReplaceAllString(strings.ToLower(s), "-"), "-")
}
