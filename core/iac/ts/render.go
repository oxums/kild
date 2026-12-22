package ts

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
)

// Starter is a first project file: one small web service.
func Starter(project string, envs []string) []byte {
	return []byte(`// Kild project file: what runs in each environment of ` + comment(project) + `.
// See what it would change with kild plan, then make it so with kild apply.
import { defineProject, image, service } from "./` + GenFile + `";

export default defineProject({ project: ` + str(project) + `, environments: [` + strings.ReplaceAll(union(envs), " | ", ", ") + `] }, (env) => {
  const web = service("web", {
    source: image("nginx:1.29-alpine"),
    config: {
      replicas: env.isProduction ? 2 : 1,
      domains: [{ kind: "generated", port: 80 }],
    },
  });

  // Add a database: import { database } above, then
  //   const db = database("db", { template: "postgres" });
  // and give the service variables: { DATABASE_URL: db.ref("DATABASE_URL") }.

  return [web];
});
`)
}

// prName is what env.name and env.pick call the PR environments' block.
const prName = "pr"

// Render writes a parsed project file as TypeScript: one constant per
// resource, helpers where one fits, and env.pick where environments differ.
// The same file gives the same bytes.
func Render(p *iac.Parsed) ([]byte, error) {
	r := &renderer{imports: map[string]bool{"defineProject": true}, consts: map[string]string{}, scope: p.Environments()}
	bodies := map[string]map[string]any{}
	for _, n := range r.scope {
		if n == prName && p.HasPR() || n == "default" { // both mean something else to env.pick
			return nil, fmt.Errorf("the project has an environment named %q, a name a TypeScript project file uses for something else; rename the environment, or keep the YAML file", n)
		}
		b, err := p.Body(n)
		if err != nil {
			return nil, err
		}
		bodies[n] = plainBody(b)
	}
	if p.HasPR() {
		b, err := p.Body(iac.PREnv)
		if err != nil {
			return nil, err
		}
		bodies[prName] = plainBody(b)
		r.scope = append(r.scope, prName)
	}

	resources := r.collect(bodies)
	lines := make([]string, 0, len(resources))
	returned := make([]string, 0, len(resources))
	for _, res := range resources {
		lines = append(lines, r.resource(res))
		item := res.name
		if len(res.in) < len(r.scope) {
			item = "env.is(" + strings.ReplaceAll(union(res.names()), " | ", ", ") + ") && " + item
			r.env = true
		}
		returned = append(returned, item)
	}
	result := brackets("[", returned, "]", "  ")
	var rest []string
	for _, k := range []string{"sharedVariables", "bindings", "volumeGroups", "sharedFiles"} {
		if vals := pluck(r.all(bodies), k); len(vals) > 0 {
			rest = append(rest, k+": "+r.merge(vals, r.scope, "/"+k, "    "))
		}
	}
	if len(rest) > 0 {
		result = brackets("{", append([]string{"resources: " + brackets("[", returned, "]", "    ")}, rest...), "}", "  ")
	}

	opts := []string{}
	if p.File.Project != "" {
		opts = append(opts, "project: "+str(p.File.Project))
	}
	if p.File.Workspace != "" {
		opts = append(opts, "workspace: "+str(p.File.Workspace))
	}
	opts = append(opts, "environments: ["+strings.ReplaceAll(union(p.Environments()), " | ", ", ")+"]")
	if p.HasPR() {
		opts = append(opts, "pr: true")
	}
	if p.File.Automations != nil {
		raw, _ := json.Marshal(p.File.Automations)
		opts = append(opts, "automations: "+literal(decode(raw), "  "))
	}
	arg := "()"
	if r.env {
		arg = "(env)"
	}
	b := &strings.Builder{}
	fmt.Fprintf(b, "import { %s } from \"./%s\";\n\nexport default defineProject(%s, %s => {\n", strings.Join(slices.Sorted(maps.Keys(r.imports)), ", "), GenFile, object(opts, ""), arg)
	for _, l := range lines {
		b.WriteString(l + "\n\n")
	}
	b.WriteString("  return " + result + ";\n});\n")
	body := b.String()
	return []byte("// Kild project file (docs/24-iac-file.md). Edit it, then: kild plan, kild apply. Secrets are never stored here.\n" +
		"// Written by kild pull, checksum " + checksum(body) + ". Once you edit the file, kild pull asks before replacing it.\n" + body), nil
}

// plainBody is a body as JSON values, without nulls: a merge patch, which an
// environment is in the evaluated document, cannot hold one.
func plainBody(b *iac.Body) map[string]any {
	raw, _ := json.Marshal(b)
	m, _ := domain.MergePatch(map[string]any{}, decode(raw)).(map[string]any)
	return m
}

// at is a value in one environment.
type at struct {
	env string
	v   any
}

// res is one resource to write: what it is in each environment that has it.
type res struct {
	key, name string // name is its constant
	kind      domain.ResourceKind
	in        []at
	needs     []string // keys it refers to
}

func (r *res) names() []string {
	out := make([]string, len(r.in))
	for i, a := range r.in {
		out[i] = a.env
	}
	return out
}

type renderer struct {
	scope   []string // every environment, then pr
	imports map[string]bool
	env     bool              // the function uses env
	consts  map[string]string // key → constant, for the resources written so far that are always of one kind
	where   map[string][]string
}

func (r *renderer) use(name string) string {
	r.imports[name] = true
	return name
}

func (r *renderer) all(bodies map[string]map[string]any) []at {
	var out []at
	for _, n := range r.scope {
		out = append(out, at{n, bodies[n]})
	}
	return out
}

// pluck is one field of the objects in vals, for the environments that have it.
func pluck(vals []at, key string) []at {
	var out []at
	for _, a := range vals {
		if m, _ := a.v.(map[string]any); m != nil {
			if v, ok := m[key]; ok {
				out = append(out, at{a.env, v})
			}
		}
	}
	return out
}

// reference matches a whole value that is one plain reference.
var reference = regexp.MustCompile(`^\$\{\{ ([a-z0-9-]+)\.([A-Za-z_][A-Za-z0-9_]*) \}\}$`)

// collect lists the resources by key and kind, the ones referred to first.
func (r *renderer) collect(bodies map[string]map[string]any) []*res {
	byKey := map[string]*res{} // key and kind
	for _, a := range pluck(r.all(bodies), "resources") {
		m, _ := a.v.(map[string]any)
		for _, key := range sortedKeys(m) {
			body, _ := m[key].(map[string]any)
			kind, _ := body["kind"].(string)
			id := key + "\x00" + kind
			if byKey[id] == nil {
				byKey[id] = &res{key: key, kind: domain.ResourceKind(kind)}
			}
			byKey[id].in = append(byKey[id].in, at{a.env, body})
		}
	}
	taken := map[string]bool{"env": true}
	for _, w := range reserved {
		taken[w] = true
	}
	ids := slices.Sorted(maps.Keys(byKey))
	kinds := map[string]int{}
	r.where = map[string][]string{}
	for _, id := range ids {
		x := byKey[id]
		kinds[x.key]++
		r.where[x.key] = x.names()
		x.name = constant(x.key, x.kind, taken)
		walk(x.in, func(s string) {
			if m := reference.FindStringSubmatch(s); m != nil {
				x.needs = append(x.needs, m[1])
			}
		})
		for _, v := range pluck(x.in, "volumes") {
			list, _ := v.v.([]any)
			for _, m := range list {
				if m, _ := m.(map[string]any); m != nil {
					if vol, _ := m["volume"].(string); vol != "" {
						x.needs = append(x.needs, vol)
					}
				}
			}
		}
	}
	for key, n := range kinds {
		if n > 1 {
			delete(r.where, key) // another kind elsewhere: always written by key
		}
	}
	var out []*res
	seen := map[string]bool{}
	var visit func(id string)
	visit = func(id string) {
		if seen[id] {
			return // written, or a cycle: the later one refers by text
		}
		seen[id] = true
		for _, need := range slices.Sorted(slices.Values(byKey[id].needs)) {
			for _, other := range ids {
				if byKey[other].key == need {
					visit(other)
				}
			}
		}
		out = append(out, byKey[id])
	}
	for _, id := range ids {
		visit(id)
	}
	return out
}

func walk(vals []at, f func(string)) {
	var in func(v any)
	in = func(v any) {
		switch t := v.(type) {
		case string:
			f(t)
		case []any:
			for _, x := range t {
				in(x)
			}
		case map[string]any:
			for _, x := range t {
				in(x)
			}
		}
	}
	for _, a := range vals {
		in(a.v)
	}
}

// reserved are the names a constant cannot have: JavaScript's words and the generated file's exports.
var reserved = func() []string {
	out := strings.Fields(`arguments await break case catch class const continue debugger default delete do else enum eval export extends false finally for
		function if implements import in instanceof interface let new null package private protected public return static super switch this throw true try
		typeof undefined var void while with yield defineProject image repo secret fromEnv`)
	for _, k := range domain.ResourceKinds {
		out = append(out, maker(k))
	}
	return out
}()

// constant names a resource's constant after its key: my-api is myApi.
func constant(key string, kind domain.ResourceKind, taken map[string]bool) string {
	name := ""
	for i, part := range strings.FieldsFunc(key, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
		if i > 0 {
			part = upper(part)
		}
		name += part
	}
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		name = "r" + name
	}
	if taken[name] {
		name += upper(maker(kind))
	}
	for n, base := 2, name; taken[name]; n++ {
		name = fmt.Sprint(base, n)
	}
	taken[name] = true
	return name
}

// fieldOrder is the order a resource's fields are written in.
var fieldOrder = []string{"name", "icon", "group", "source", "config", "variables", "sharedVariables", "volumes", "volumeGroup", "bindings", "files", "spec"}

func (r *renderer) resource(x *res) string {
	flat := make([]at, len(x.in)) // spec.source and spec.config beside the other fields
	for i, a := range x.in {
		m := maps.Clone(a.v.(map[string]any))
		delete(m, "kind")
		if spec, _ := m["spec"].(map[string]any); spec != nil {
			spec = maps.Clone(spec)
			delete(m, "spec")
			for _, k := range []string{"source", "config"} {
				if v, ok := spec[k].(map[string]any); ok {
					m[k] = v
					delete(spec, k)
				}
			}
			if len(spec) > 0 {
				m["spec"] = spec
			}
		}
		flat[i] = at{a.env, m}
	}
	args := str(x.key)
	if fields := r.fields(flat, x.names(), "", "  ", fieldOrder); len(fields) > 0 {
		args += ", {\n    " + strings.Join(fields, ",\n    ") + ",\n  }"
	}
	line := "  const " + x.name + " = " + r.use(maker(x.kind)) + "(" + args + ");"
	if r.where[x.key] != nil {
		r.consts[x.key] = x.name
	}
	return line
}

// fields merges the objects in vals key by key. envs are the environments the object is written for.
func (r *renderer) fields(vals []at, envs []string, path, indent string, order []string) []string {
	keys := map[string]any{}
	for _, a := range vals {
		maps.Copy(keys, a.v.(map[string]any))
	}
	names := sortedKeys(keys)
	slices.SortStableFunc(names, func(a, b string) int { return rank(order, a) - rank(order, b) })
	var out []string
	for _, k := range names {
		out = append(out, prop(k)+": "+r.merge(pluck(vals, k), envs, path+"/"+k, indent+"  "))
	}
	return out
}

func rank(order []string, k string) int {
	if i := slices.Index(order, k); i >= 0 {
		return i
	}
	return len(order)
}

// merge is one expression for a value that may differ between envs. vals has
// only the environments that set it.
func (r *renderer) merge(vals []at, envs []string, path, indent string) string {
	same, objects := true, true
	for _, a := range vals {
		same = same && reflect.DeepEqual(a.v, vals[0].v)
		_, isMap := a.v.(map[string]any)
		objects = objects && isMap
	}
	if same && len(vals) == len(envs) {
		return r.value(vals[0].v, envs, path, indent)
	}
	if objects && len(vals) == len(envs) && !atomic(path) {
		return object(r.fields(vals, envs, path, indent, nil), indent)
	}
	r.env = true
	most, count := -1, 1 // the value most environments share becomes the default, unless some have none
	for i, a := range vals {
		n := 0
		for _, b := range vals {
			if reflect.DeepEqual(a.v, b.v) {
				n++
			}
		}
		if n > count && len(vals) == len(envs) {
			most, count = i, n
		}
	}
	var entries []string
	for _, a := range vals {
		if most < 0 || !reflect.DeepEqual(a.v, vals[most].v) {
			entries = append(entries, prop(a.env)+": "+r.value(a.v, []string{a.env}, path, indent+"  "))
		}
	}
	if most >= 0 {
		entries = append(entries, "default: "+r.value(vals[most].v, envs, path, indent+"  "))
	}
	return "env.pick(" + object(entries, indent) + ")"
}

var (
	variablePath = regexp.MustCompile(`^(/variables|/sharedVariables)/[^/]*$`)
	volumesPath  = "/volumes"
)

// atomic values are picked whole: half a secret is not one.
func atomic(path string) bool { return variablePath.MatchString(path) }

// value writes one value, with a helper where one says exactly the same.
func (r *renderer) value(v any, envs []string, path, indent string) string {
	m, _ := v.(map[string]any)
	only := func(keys ...string) bool {
		for k := range m {
			if !slices.Contains(keys, k) {
				return false
			}
		}
		return m != nil
	}
	switch {
	case variablePath.MatchString(path):
		if s, ok := v.(string); ok {
			if ref := reference.FindStringSubmatch(s); ref != nil && r.reach(ref[1], envs) {
				return r.consts[ref[1]] + ".ref(" + str(ref[2]) + ")"
			}
			return str(s)
		}
		if only("secret", "value", "fromEnv") && m["secret"] == true && (m["value"] == nil || m["fromEnv"] == nil) {
			if from, ok := m["fromEnv"].(string); ok {
				return r.use("fromEnv") + "(" + str(from) + ")"
			}
			if gen, ok := m["value"].(string); ok {
				return r.use("secret") + "(" + str(gen) + ")"
			}
			return r.use("secret") + "()"
		}
	case path == "/source":
		if img, ok := m["image"].(string); ok && only("image") {
			return r.use("image") + "(" + str(img) + ")"
		}
		if url, ok := m["repo"].(string); ok && only("repo", "branch") {
			if branch, ok := m["branch"].(string); ok {
				return r.use("repo") + "(" + str(url) + ", " + str(branch) + ")"
			}
			return r.use("repo") + "(" + str(url) + ")"
		}
	case path == volumesPath:
		list, _ := v.([]any)
		items := make([]string, len(list))
		for i, x := range list {
			m, _ := x.(map[string]any)
			items[i] = object(sortedEntries(m, func(k string) string {
				if vol, ok := m[k].(string); ok && k == "volume" && r.reach(vol, envs) {
					return r.consts[vol]
				}
				return literal(m[k], indent+"    ")
			}), indent+"  ")
		}
		return brackets("[", items, "]", indent)
	}
	if m != nil {
		return object(sortedEntries(m, func(k string) string { return r.value(m[k], envs, path+"/"+k, indent+"  ") }), indent)
	}
	return literal(v, indent)
}

// reach reports whether key's constant is written already and exists in all of envs, so kild finds it returned there.
func (r *renderer) reach(key string, envs []string) bool {
	if r.consts[key] == "" {
		return false
	}
	return !slices.ContainsFunc(envs, func(e string) bool { return !slices.Contains(r.where[key], e) })
}
