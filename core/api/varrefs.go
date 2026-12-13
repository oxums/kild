package api

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Variable references (docs/11-platform-core.md "Variables"): parsing
// ${{ … }} tokens, resolving them to graph nodes, cycle checks, the
// image-based exports and the platform-provided set.

// varRef is one ${{ … }} token of a value.
type varRef struct {
	Start, End int    // byte offsets of the whole token in the value
	Raw        string // inner text, trimmed
	Func       string // function name, for a call like secret(32)
	Args       []string
	NS         string // text before the first dot: "shared", a resource name or hostname
	Key        string // variable name; empty for a function call
}

var funcCall = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\((.*)\)$`)

// parseRefs finds every ${{ … }} in value. An unclosed ${{ is literal text.
func parseRefs(value string) []varRef {
	var out []varRef
	for off := 0; ; {
		i := strings.Index(value[off:], "${{")
		if i < 0 {
			return out
		}
		start := off + i
		j := strings.Index(value[start+3:], "}}")
		if j < 0 {
			return out
		}
		end := start + 3 + j + 2
		ref := varRef{Start: start, End: end, Raw: strings.TrimSpace(value[start+3 : end-2])}
		if m := funcCall.FindStringSubmatch(ref.Raw); m != nil {
			ref.Func = m[1]
			if a := strings.TrimSpace(m[2]); a != "" {
				for _, p := range strings.Split(a, ",") {
					ref.Args = append(ref.Args, strings.TrimSpace(p))
				}
			}
		} else if ns, key, ok := strings.Cut(ref.Raw, "."); ok {
			ref.NS, ref.Key = strings.TrimSpace(ns), strings.TrimSpace(key)
		} else {
			ref.Key = ref.Raw
		}
		out = append(out, ref)
		off = end
	}
}

// ---- resolution ----

// varResolver resolves references within one document. Graph nodes are
// "<resourceId>/<KEY>" and "shared/<KEY>".
type varResolver struct {
	d      *domain.Document
	byName map[string]string // lower(name) → id
	hosts  map[string]string // id → effective hostname, computed on first need
}

func newVarResolver(d *domain.Document) *varResolver {
	v := &varResolver{d: d, byName: make(map[string]string, len(d.Resources))}
	for id, r := range d.Resources {
		if r != nil {
			v.byName[strings.ToLower(r.Name)] = id
		}
	}
	return v
}

// target is the resource a namespace names (a name, case-insensitive, or a hostname).
func (v *varResolver) target(ns string) string {
	if id, ok := v.byName[strings.ToLower(ns)]; ok {
		return id
	}
	if v.hosts == nil {
		v.hosts = domain.EffectiveHostnames(v.d)
	}
	ns = strings.ToLower(ns)
	for id, h := range v.hosts {
		if h == ns {
			return id
		}
	}
	return ""
}

// resolve returns the node ref points at from resource self ("" for shared
// values) and the kind of key it found ("user", "export", "platform",
// "shared"); both empty when unknown. Function calls resolve to nothing.
func (v *varResolver) resolve(self string, ref varRef) (node, kind string) {
	if ref.Func != "" || ref.Key == "" {
		return "", ""
	}
	if strings.EqualFold(ref.NS, "shared") {
		if _, ok := v.d.SharedVariables[ref.Key]; ok {
			return "shared/" + ref.Key, "shared"
		}
		return "", ""
	}
	id := self
	if ref.NS != "" {
		id = v.target(ref.NS)
	}
	r := v.d.Resources[id]
	if r == nil {
		return "", ""
	}
	if _, ok := r.Variables[ref.Key]; ok {
		return id + "/" + ref.Key, "user"
	}
	if _, ok := exportsOf(r)[ref.Key]; ok {
		return id + "/" + ref.Key, "export"
	}
	key := ref.Key
	if rest, ok := strings.CutPrefix(key, "RAILWAY_"); ok {
		key = "KILD_" + rest
	}
	for _, p := range platformDefs {
		if p.Name == key && (key != "KILD_PUBLIC_DOMAIN" || specOf(r).URL != "") {
			return id + "/" + key, "platform"
		}
	}
	return "", ""
}

func sealed(v domain.Variable) bool { return v.Sealed || v.SecretRef != "" }

// edges calls f for every reference that leaves the resource's variable
// values and export templates: from (the referencing key's node) → to.
func (v *varResolver) resourceEdges(id string, f func(from, to string)) {
	r := v.d.Resources[id]
	if r == nil {
		return
	}
	for _, k := range sortedKeys(r.Variables) {
		if vv := r.Variables[k]; !sealed(vv) {
			for _, ref := range parseRefs(vv.Value) {
				if to, _ := v.resolve(id, ref); to != "" {
					f(id+"/"+k, to)
				}
			}
		}
	}
	ex := exportsOf(r)
	for _, k := range sortedKeys(ex) {
		for _, ref := range parseRefs(ex[k].Template) {
			if to, _ := v.resolve(id, ref); to != "" {
				f(id+"/"+k, to)
			}
		}
	}
}

// graph is the dependency graph: node → the nodes its value references, in a
// deterministic order. Platform keys are leaves; sealed values have no edges.
func (v *varResolver) graph() (nodes []string, edges map[string][]string) {
	edges = map[string][]string{}
	add := func(from, to string) {
		if _, ok := edges[from]; !ok {
			nodes = append(nodes, from)
		}
		edges[from] = append(edges[from], to)
	}
	for _, id := range sortedKeys(v.d.Resources) {
		v.resourceEdges(id, add)
	}
	for _, k := range sortedKeys(v.d.SharedVariables) {
		if sv := v.d.SharedVariables[k]; !sealed(sv) {
			for _, ref := range parseRefs(sv.Value) {
				if to, _ := v.resolve("", ref); to != "" {
					add("shared/"+k, to)
				}
			}
		}
	}
	return nodes, edges
}

// label is a node as people write it: "API.DATABASE_URL", "shared.KEY".
func (v *varResolver) label(node string) string {
	id, key, _ := strings.Cut(node, "/")
	if id == "shared" {
		return "shared." + key
	}
	if r := v.d.Resources[id]; r != nil {
		return r.Name + "." + key
	}
	return node
}

// varCycle returns the first reference cycle as a readable path whose last
// element repeats the first, or nil.
func varCycle(d *domain.Document) []string {
	v := newVarResolver(d)
	nodes, edges := v.graph()
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var found []string
	var visit func(n string) bool
	visit = func(n string) bool {
		color[n] = grey
		stack = append(stack, n)
		for _, m := range edges[n] {
			switch color[m] {
			case grey:
				i := slices.Index(stack, m)
				for _, s := range stack[i:] {
					found = append(found, v.label(s))
				}
				found = append(found, v.label(m))
				return true
			case white:
				if visit(m) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return false
	}
	for _, n := range nodes {
		if color[n] == white && visit(n) {
			return found
		}
	}
	return nil
}

// checkVariableCycles rejects variable edits (nil deletes) to resource resID
// of draft that would make references form a cycle.
func checkVariableCycles(draft *domain.Document, resID string, edits map[string]*string) error {
	if len(edits) == 0 {
		return nil
	}
	d := draft.Clone()
	r := d.Resources[resID]
	if r == nil {
		return nil
	}
	if r.Variables == nil {
		r.Variables = map[string]domain.Variable{}
	}
	for k, val := range edits {
		if val == nil {
			delete(r.Variables, k)
			continue
		}
		cur := r.Variables[k]
		cur.Value = *val
		r.Variables[k] = cur
	}
	if path := varCycle(d); path != nil {
		return fmt.Errorf("%w: variable references form a cycle: %s", store.ErrInvalid, strings.Join(path, " → "))
	}
	return nil
}

// references is the ids of other resources that resource id references
// through its variables and exports, sorted.
func (v *varResolver) references(id string) []string {
	seen := map[string]bool{}
	v.resourceEdges(id, func(_, to string) {
		if rid, _, _ := strings.Cut(to, "/"); rid != id && rid != "shared" {
			seen[rid] = true
		}
	})
	return sortedKeys(seen)
}

func variableReferences(d *domain.Document, id string) []string {
	return newVarResolver(d).references(id)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- exports ----

type exportDef struct {
	Template    string
	Description string
}

// imageExports: shortcut: image-name table until templates declare exports (P1).
var imageExports = map[string]map[string]exportDef{
	"postgres": {"DATABASE_URL": {"postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/${{ POSTGRES_DB }}", "Connection URL of this Postgres database on the private network"}},
	"mysql":    {"DATABASE_URL": {"mysql://${{ MYSQL_USER }}:${{ MYSQL_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:3306/${{ MYSQL_DATABASE }}", "Connection URL of this MySQL database on the private network"}},
	"redis":    {"REDIS_URL": {"redis://default:${{ REDIS_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:6379", "Connection URL of this Redis on the private network"}},
	"mongo":    {"MONGO_URL": {"mongodb://${{ MONGO_INITDB_ROOT_USERNAME }}:${{ MONGO_INITDB_ROOT_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:27017", "Connection URL of this MongoDB on the private network"}},
}

func init() {
	imageExports["mariadb"] = imageExports["mysql"]
	imageExports["valkey"] = imageExports["redis"]
}

// imageName is an image reference's repository name without registry, path or tag ("ghcr.io/a/postgres:16" → "postgres").
func imageName(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, "/"); i >= 0 {
		image = image[i+1:]
	}
	image, _, _ = strings.Cut(image, ":")
	return strings.ToLower(image)
}

// exportsOf is what the resource exports by its image; a user variable of the same name wins.
func exportsOf(r *domain.Resource) map[string]exportDef {
	sp := specOf(r)
	if sp.Source == nil || sp.Source.Image == "" {
		return nil
	}
	out := map[string]exportDef{}
	for k, e := range imageExports[imageName(sp.Source.Image)] {
		if _, user := r.Variables[k]; !user {
			out[k] = e
		}
	}
	return out
}

// ---- platform-provided variables (D25) ----

type platformVar struct {
	Name        string
	Alias       string // RAILWAY_ name, or ""
	Description string
	Value       string
}

// platformDefs is the platform set in display order (values filled by platformVars).
var platformDefs = []platformVar{
	{Name: "KILD", Description: "Always 1. Lets code detect that it runs on Kild"},
	{Name: "KILD_PROJECT_NAME", Alias: "RAILWAY_PROJECT_NAME", Description: "Name of the project the service belongs to"},
	{Name: "KILD_PROJECT_ID", Alias: "RAILWAY_PROJECT_ID", Description: "ID of the project the service belongs to"},
	{Name: "KILD_ENVIRONMENT_NAME", Alias: "RAILWAY_ENVIRONMENT_NAME", Description: "Name of the environment of this service instance"},
	{Name: "KILD_ENVIRONMENT_ID", Alias: "RAILWAY_ENVIRONMENT_ID", Description: "ID of the environment of this service instance"},
	{Name: "KILD_SERVICE_NAME", Alias: "RAILWAY_SERVICE_NAME", Description: "Name of the service"},
	{Name: "KILD_SERVICE_ID", Alias: "RAILWAY_SERVICE_ID", Description: "ID of the service"},
	{Name: "KILD_PRIVATE_DOMAIN", Alias: "RAILWAY_PRIVATE_DOMAIN", Description: "The private DNS name, <service>.internal"},
	{Name: "KILD_PUBLIC_DOMAIN", Alias: "RAILWAY_PUBLIC_DOMAIN", Description: "The service's primary public domain, automatic or custom"},
	{Name: "KILD_VERSION", Description: "The Kild version running the instance"},
}

// platformVars is the platform set of resource id with values. KILD_PUBLIC_DOMAIN is left out when the resource has no URL.
func platformVars(pr *domain.Project, e *domain.Environment, id string, r *domain.Resource, host, version string) []platformVar {
	public := ""
	if u := specOf(r).URL; u != "" {
		if !strings.Contains(u, "://") {
			u = "https://" + u
		}
		if pu, err := url.Parse(u); err == nil {
			public = pu.Hostname()
		}
	}
	values := map[string]string{
		"KILD": "1", "KILD_PROJECT_NAME": pr.Name, "KILD_PROJECT_ID": pr.ID,
		"KILD_ENVIRONMENT_NAME": e.Name, "KILD_ENVIRONMENT_ID": e.ID,
		"KILD_SERVICE_NAME": r.Name, "KILD_SERVICE_ID": id,
		"KILD_PRIVATE_DOMAIN": host + ".internal", "KILD_PUBLIC_DOMAIN": public, "KILD_VERSION": version,
	}
	out := make([]platformVar, 0, len(platformDefs))
	for _, p := range platformDefs {
		if p.Name == "KILD_PUBLIC_DOMAIN" && public == "" {
			continue
		}
		p.Value = values[p.Name]
		out = append(out, p)
	}
	return out
}

// ---- template functions ----

type CatalogParam struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Optional    bool   `json:"optional,omitempty"`
	Default     string `json:"default,omitempty"`
}

type CatalogFunction struct {
	Name        string         `json:"name"`
	Signature   string         `json:"signature" doc:"How to write it, e.g. secret(length, alphabet)."`
	Description string         `json:"description"`
	Params      []CatalogParam `json:"params"`
}

var templateFunctions = []CatalogFunction{
	{Name: "secret", Signature: "secret(length, alphabet)", Description: "Random string, generated once when deployed and stored",
		Params: []CatalogParam{
			{Name: "length", Description: "Number of characters", Optional: true, Default: "32"},
			{Name: "alphabet", Description: "Characters to pick from", Optional: true, Default: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"},
		}},
	{Name: "randomInt", Signature: "randomInt(min, max)", Description: "Random integer between min and max inclusive, generated once",
		Params: []CatalogParam{
			{Name: "min", Description: "Smallest value"},
			{Name: "max", Description: "Largest value"},
		}},
}
