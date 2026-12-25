package iac

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// The live project as a Terraform and OpenTofu configuration for the provider
// in sdk/terraform (D376), with import blocks, so that a project can be taken
// over without making anything anew.

// TerraformProject is what the file describes.
type TerraformProject struct {
	ID, Name, Description string
	URL                   string                     // the server's address
	Kinds                 map[string]json.RawMessage // kind → JSON Schema of its settings, or the name of a kind with the same
	First                 string                     // the environment that belongs to kild_project, written here or not
	Environments          []TerraformEnvironment
}

// TerraformEnvironment is one environment of it.
type TerraformEnvironment struct {
	ID, Name   string
	Protected  bool
	Protection any
	Body       *Body
	Waits      map[string][]string // key → the keys it starts after
}

// terraformSource is the provider's name in the registries. The owner of its
// repository there decides it (sdk/terraform/PUBLISHING.md).
const terraformSource = "oxums/kild"

// terraformKinds are the kinds the provider has a resource for.
var terraformKinds = []domain.ResourceKind{domain.KindVolume, domain.KindBucket, domain.KindKV, domain.KindQueue, domain.KindDatabase, domain.KindService, domain.KindFunction, domain.KindCron, domain.KindStatic}

// Terraform writes the file. Everything in it that has a value of its own
// place in Kild comes back with an empty plan.
func Terraform(p TerraformProject) []byte {
	w := &hcl{}
	w.line("# %s from Kild, for Terraform or OpenTofu 1.11 and newer. Guide: https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/terraform.mdx", oneLine(p.Name))
	w.line("# If the provider is not in a registry yet, install it first: the guide says how.")
	w.line("# The import blocks take over what is there: nothing is made anew. Delete them after the first apply.")
	w.line("# The values of secrets are not in here. null keeps the one Kild has.")
	w.line("")
	w.block("terraform", func() {
		w.attr("required_version", ">= 1.11")
		w.block("required_providers", func() { w.raw("kild", "{ source = "+quote(terraformSource)+" }") })
	})
	w.block(`provider "kild"`, func() {
		w.attr("url", p.URL)
		w.line("# The token comes from the environment variable KILD_TOKEN.")
	})

	names := map[string]bool{}
	name := func(typ string, parts ...string) string { // a name of its own per type
		n := strings.Trim(notIdent.ReplaceAllString(strings.ToLower(strings.Join(parts, "_")), "_"), "_")
		if n == "" || n[0] >= '0' && n[0] <= '9' {
			n = "_" + n
		}
		for i, base := 2, n; names[typ+"."+n]; i++ {
			n = fmt.Sprintf("%s_%d", base, i)
		}
		names[typ+"."+n] = true
		return n
	}
	res := func(addr, id string, body func()) {
		typ, n, _ := strings.Cut(addr, ".")
		w.block("import", func() { w.raw("to", addr); w.attr("id", id) })
		w.block(fmt.Sprintf("resource %q %q", typ, n), body)
	}
	// kild_project is the project and its first environment. When that one is not
	// written here, neither is the project: what the file does not say about it
	// (its protection) would be taken for what it should be.
	project, projectID := "", quote(p.ID)
	if i := slices.IndexFunc(p.Environments, func(e TerraformEnvironment) bool { return e.Name == p.First }); i >= 0 {
		project = "kild_project." + name("kild_project", p.Name)
		projectID = project + ".id"
		res(project, p.ID, func() {
			w.attr("name", p.Name)
			if p.Description != "" {
				w.attr("description", p.Description)
			}
			w.attr("environment", p.First)
			protection(w, p.Environments[i])
		})
	} else {
		w.line("# The project itself is not in here, because its first environment is not: the two are one resource.")
		w.line("")
	}
	for _, e := range p.Environments {
		t := &tfEnv{hcl: w, e: e, kinds: p.Kinds, at: project + ".environment_id", addr: map[string]string{}, shared: map[string]string{}}
		var prefix []string
		if e.Name != p.First {
			t.at = "kild_environment." + name("kild_environment", e.Name)
			res(t.at, e.ID, func() {
				w.raw("project", projectID)
				w.attr("name", e.Name)
				protection(w, e)
			})
			t.at += ".id"
			prefix = []string{e.Name}
		}
		if e.Body == nil {
			continue
		}
		for _, n := range sortedKeys(e.Body.SharedVariables) {
			t.shared[n] = "kild_shared_variable." + name("kild_shared_variable", append(prefix, n)...)
		}
		keys := []string{}
		for _, k := range terraformKinds {
			for _, key := range sortedKeys(e.Body.Resources) {
				if e.Body.Resources[key].Kind == k {
					keys = append(keys, key)
					t.addr[key] = "kild_" + string(k) + "." + name("kild_"+string(k), append(prefix, key)...)
				}
			}
		}
		t.edges(keys)
		for _, n := range sortedKeys(e.Body.SharedVariables) {
			res(t.shared[n], e.ID+"/"+n, func() { t.variable(n, e.Body.SharedVariables[n]) })
		}
		for _, key := range keys {
			res(t.addr[key], e.ID+"/"+key, func() { t.resource(key, e.Body.Resources[key]) })
		}
		t.rest()
	}
	return []byte(strings.TrimRight(w.String(), "\n") + "\n")
}

func protection(w *hcl, e TerraformEnvironment) {
	if e.Protected {
		w.attr("protected", true)
	}
	if v := jsonValue(e.Protection); v != nil {
		w.attr("protection", v)
	}
}

var notIdent = regexp.MustCompile(`[^a-z0-9_]+`)

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

type tfEnv struct {
	*hcl
	e      TerraformEnvironment
	kinds  map[string]json.RawMessage
	at     string              // the expression of its id
	addr   map[string]string   // key → address
	shared map[string]string   // shared variable → address
	needs  map[string][]string // address → what it has to wait for
}

// edges finds what waits for what: Terraform sees a reference only when it is
// one of its own expressions, and ${{ … }} is a text to it. Two services may
// name each other in Kild and not in Terraform, so an edge that closes a circle
// is left out.
func (t *tfEnv) edges(keys []string) {
	t.needs = map[string][]string{}
	byName := map[string]string{}
	for _, key := range keys {
		byName[strings.ToLower(t.e.Body.Resources[key].Name)] = key
	}
	reaches := func(from, to string) bool {
		seen := map[string]bool{from: true}
		for next := []string{from}; len(next) > 0; {
			at := next[len(next)-1]
			next = next[:len(next)-1]
			if at == to {
				return true
			}
			for _, n := range t.needs[at] {
				if !seen[n] {
					seen[n], next = true, append(next, n)
				}
			}
		}
		return false
	}
	add := func(from, to string) {
		if to != "" && !slices.Contains(t.needs[from], to) && !reaches(to, from) {
			t.needs[from] = append(t.needs[from], to)
		}
	}
	scan := func(from string, vs map[string]Var) {
		for _, n := range sortedKeys(vs) {
			for _, ref := range vars.Parse(vs[n].Value) {
				ns := strings.ToLower(ref.NS)
				if ns == "shared" {
					add(from, t.shared[ref.Key])
				} else if key, ok := byName[ns]; ok {
					add(from, t.addr[key])
				} else {
					add(from, t.addr[ns])
				}
			}
		}
	}
	for _, n := range sortedKeys(t.e.Body.SharedVariables) {
		scan(t.shared[n], map[string]Var{n: t.e.Body.SharedVariables[n]})
	}
	for _, key := range keys { // first, as Kild refuses to delete what another one starts after
		for _, on := range t.e.Waits[key] {
			add(t.addr[key], t.addr[on])
		}
	}
	for _, key := range keys {
		scan(t.addr[key], t.e.Body.Resources[key].Variables)
	}
}

func (t *tfEnv) dependsOn(addr string) {
	if l := t.needs[addr]; len(l) > 0 {
		t.raw("depends_on", "["+strings.Join(l, ", ")+"]")
	}
}

func (t *tfEnv) variable(n string, v Var) {
	t.raw("environment", t.at)
	t.attr("name", n)
	if v.Secret {
		t.attr("secret", true)
	} else {
		t.attr("value", v.Value)
	}
	if v.Scope != "" {
		t.attr("scope", string(v.Scope))
	}
	t.dependsOn(t.shared[n])
}

func (t *tfEnv) resource(key string, r *Resource) {
	t.raw("environment", t.at)
	t.attr("key", key)
	if r.Name != "" && r.Name != key { // the key is the default
		t.attr("name", r.Name)
	}
	if r.Group != "" {
		t.attr("group", r.Group)
	}
	if r.Icon != nil {
		t.attr("icon", jsonValue(r.Icon))
	}
	src, _ := r.Spec["source"].(map[string]any)
	for _, k := range []string{"image", "repo", "branch"} {
		if s, _ := src[k].(string); s != "" {
			t.attr(k, s)
		}
	}
	cfg, _ := jsonValue(r.Spec["config"]).(map[string]any)
	attrs, rest := TerraformAttrs(t.kinds, r.Kind), map[string]any{}
	for _, k := range slices.Sorted(maps.Keys(cfg)) {
		if a := attrs[k]; a != "" {
			t.attr(a, cfg[k])
		} else if !slices.Contains(terraformSkips, k) {
			rest[k] = cfg[k]
		}
	}
	bindings := maps.Clone(r.Bindings)
	delete(bindings, "volumeDriver") // Kild keeps it by itself
	if len(bindings) > 0 {
		t.attr("bindings", jsonValue(bindings))
	}
	if len(rest) > 0 {
		t.attr("settings", rest)
	}
	plain, secrets, scopes := map[string]any{}, map[string]any{}, map[string]any{}
	for n, v := range r.Variables {
		if v.Secret {
			secrets[n] = nil
		} else {
			plain[n] = v.Value
		}
		if v.Scope != "" {
			scopes[n] = string(v.Scope)
		}
	}
	var files []any
	for _, f := range r.Files {
		m := jsonValue(f).(map[string]any)
		if f.Sealed {
			delete(m, "sealed")
			m["secret"] = fileSecretName(f.Path)
			secrets[fileSecretName(f.Path)] = nil
		}
		files = append(files, m)
	}
	for _, g := range []struct {
		name string
		m    map[string]any
	}{{"variables", plain}, {"secrets", secrets}, {"variable_scopes", scopes}} {
		if len(g.m) > 0 {
			t.attr(g.name, g.m)
		}
	}
	if len(r.SharedVariables) > 0 {
		var l []string
		for _, n := range r.SharedVariables {
			l = append(l, t.shared[n]+".name")
		}
		t.raw("shared_variables", "["+strings.Join(l, ", ")+"]")
	}
	if len(r.Volumes) > 0 {
		var l []string
		for _, v := range r.Volumes {
			vol := t.addr[v.Volume] + ".key"
			if t.addr[v.Volume] == "" {
				vol = quote(v.Volume)
			}
			s := "{ volume = " + vol + ", mount_path = " + quote(v.MountPath)
			if v.ReadOnly {
				s += ", read_only = true"
			}
			l = append(l, s+" }")
		}
		t.raw("volumes", "["+strings.Join(l, ", ")+"]")
	}
	if len(files) > 0 {
		t.attr("files", files)
	}
	if r.VolumeGroup != "" {
		t.line("# In the size group %s, which is managed in Kild.", oneLine(r.VolumeGroup))
	}
	t.dependsOn(t.addr[key])
}

// rest says what the provider has no resource for: it stays as it is in Kild.
func (t *tfEnv) rest() {
	var l []string
	for _, key := range sortedKeys(t.e.Body.Resources) {
		if t.addr[key] == "" {
			l = append(l, string(t.e.Body.Resources[key].Kind)+" "+key)
		}
	}
	for _, n := range sortedKeys(t.e.Body.VolumeGroups) {
		l = append(l, "size group "+n)
	}
	for _, n := range sortedKeys(t.e.Body.SharedFiles) {
		l = append(l, "shared file "+oneLine(n))
	}
	if len(t.e.Body.Bindings) > 0 {
		l = append(l, "the bindings of the environment")
	}
	if len(l) > 0 {
		t.line("# Not managed by the provider, and left as it is in %s: %s.", oneLine(t.e.Name), strings.Join(l, ", "))
		t.line("")
	}
}

// fileSecretName is the name of a secret file's content in secrets; the
// provider gives an imported one the same (fileSecret in sdk/terraform).
func fileSecretName(path string) string {
	return "FILE_" + strings.Trim(notUpper.ReplaceAllString(strings.ToUpper(path), "_"), "_")
}

var notUpper = regexp.MustCompile(`[^A-Z0-9]+`)

// terraformSkips are the source, which has attributes of its own, what "Rotate
// tokens" counts, and switches of Kild's demo.
var terraformSkips = []string{"image", "repo", "branch", "tokenGeneration", "simulateCrash", "simulateBuildFailure"}

// TerraformAttrs is the provider's attribute for each setting of a kind that
// has one: single values and lists of texts (kind.attrs in sdk/terraform has
// the same rule). The others go into settings.
func TerraformAttrs(kinds map[string]json.RawMessage, k domain.ResourceKind) map[string]string {
	raw := kinds[string(k)]
	var same string
	if json.Unmarshal(raw, &same) == nil {
		raw = kinds[same]
	}
	var s struct {
		Properties map[string]struct {
			Type  any
			Items struct{ Type any }
		}
	}
	_ = json.Unmarshal(raw, &s)
	out := map[string]string{}
	for key, p := range s.Properties {
		switch p.Type {
		case "string", "boolean", "integer", "number":
		case "array":
			if p.Items.Type != "string" {
				continue
			}
		default:
			continue
		}
		if !slices.Contains(terraformSkips, key) {
			out[key] = strings.ToLower(upperLetter.ReplaceAllString(key, "_$0"))
		}
	}
	return out
}

var upperLetter = regexp.MustCompile(`[A-Z]`)

// hcl writes blocks and attributes as terraform fmt would.
type hcl struct {
	strings.Builder
	depth int
	group [][2]string // attributes of one line each whose = go below each other
}

func (w *hcl) flush() {
	width := 0
	for _, g := range w.group {
		width = max(width, len(g[0]))
	}
	for _, g := range w.group {
		w.indent()
		_, _ = fmt.Fprintf(w, "%-*s = %s\n", width, g[0], g[1])
	}
	w.group = nil
}

func (w *hcl) indent() { w.WriteString(strings.Repeat("  ", w.depth)) }

func (w *hcl) line(format string, args ...any) {
	w.flush()
	if s := fmt.Sprintf(format, args...); s != "" {
		w.indent()
		w.WriteString(s)
	}
	w.WriteByte('\n')
}

func (w *hcl) block(head string, body func()) {
	if w.depth > 0 {
		w.line("")
	}
	w.line("%s {", head)
	w.depth++
	body()
	w.flush()
	w.depth--
	w.line("}")
	if w.depth == 0 {
		w.line("")
	}
}

func (w *hcl) raw(name, expr string) {
	if strings.Contains(expr, "\n") {
		w.flush()
		w.indent()
		_, _ = fmt.Fprintf(w, "%s = %s\n", name, expr)
		return
	}
	w.group = append(w.group, [2]string{name, expr})
}

func (w *hcl) attr(name string, v any) { w.raw(name, w.value(v, w.depth)) }

var ident = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func (w *hcl) value(v any, depth int) string {
	pad := strings.Repeat("  ", depth+1)
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case string:
		return quote(t)
	case []any:
		if len(t) == 0 {
			return "[]"
		}
		short, long := make([]string, len(t)), false
		for i, x := range t {
			short[i] = w.value(x, depth+1)
			long = long || strings.Contains(short[i], "\n")
		}
		if one := "[" + strings.Join(short, ", ") + "]"; !long && len(one) < 80 {
			return one
		}
		return "[\n" + pad + strings.Join(short, ",\n"+pad) + ",\n" + strings.Repeat("  ", depth) + "]"
	case map[string]any:
		if len(t) == 0 {
			return "{}"
		}
		in := &hcl{depth: depth + 1}
		for _, k := range slices.Sorted(maps.Keys(t)) {
			name := k
			if !ident.MatchString(k) || k == "null" || k == "true" || k == "false" || k == "for" {
				name = quote(k)
			}
			in.raw(name, w.value(t[k], depth+1))
		}
		in.flush()
		return "{\n" + in.String() + strings.Repeat("  ", depth) + "}"
	}
	return quote(fmt.Sprint(v))
}

// quote writes a text so that Terraform reads back exactly it: ${ and %{ would
// start its own templates.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	rs := []rune(s)
	for i, r := range rs {
		next := func(n int, want rune) bool { return i+n < len(rs) && rs[i+n] == want }
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < ' ' || r == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, r)
		case (r == '$' || r == '%') && next(1, '{'):
			b.WriteRune(r)
			b.WriteRune(r)
		case (r == '$' || r == '%') && next(1, r) && next(2, '{'): // $${ would be read as an escape
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
