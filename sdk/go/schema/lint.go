package schema

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Issue is one lint finding, addressed by JSON pointer into the schema.
type Issue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (i Issue) String() string { return fmt.Sprintf("%s: %s", or(i.Path, "/"), i.Message) }

// Limits are what the form renderer can lay out. The host passes values from
// its settings; components use DefaultLimits.
type Limits struct {
	MaxDepth int // nested objects below the root
}

var DefaultLimits = Limits{MaxDepth: 4}

// Widgets the form renderer knows (x-ui.widget).
var Widgets = []string{"text", "textarea", "password", "number", "slider", "switch", "select", "radio",
	"multiselect", "tags", "stringlist", "code", "duration", "color", "url", "email", "hidden"}

var allowed = map[string]bool{
	"$schema": true, "$id": true, "$comment": true, "$defs": true, "$ref": true,
	"title": true, "description": true, "type": true, "properties": true, "required": true,
	"additionalProperties": true, "enum": true, "const": true, "default": true, "examples": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	"minLength": true, "maxLength": true, "pattern": true, "format": true,
	"items": true, "minItems": true, "maxItems": true, "uniqueItems": true,
	"readOnly": true, "writeOnly": true, "deprecated": true, "oneOf": true,
	"x-ui": true, "x-secret": true, "x-options": true, "x-action": true, "x-flow": true,
}

var why = map[string]string{
	"if":   "if/then/else chains cannot be rendered as a form; use oneOf with a const discriminator",
	"then": "if/then/else chains cannot be rendered as a form", "else": "if/then/else chains cannot be rendered as a form",
	"allOf": "allOf cannot be rendered; merge the schemas", "anyOf": "anyOf cannot be rendered; use oneOf with a const discriminator",
	"not": "not cannot be rendered", "patternProperties": "patternProperties cannot be rendered; use an array of objects",
	"dependentSchemas": "dependentSchemas cannot be rendered", "dependentRequired": "dependentRequired cannot be rendered",
	"unevaluatedProperties": "unevaluated* cannot be rendered", "unevaluatedItems": "unevaluated* cannot be rendered",
	"$dynamicRef": "$dynamicRef cannot be rendered", "prefixItems": "tuples cannot be rendered", "contains": "contains cannot be rendered",
	"propertyNames": "propertyNames cannot be rendered",
}

// Lint rejects constructs the form renderer cannot display. An empty result
// means the schema is renderable.
func Lint(raw []byte, lim Limits) []Issue {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return []Issue{{Message: "schema must be a JSON object: " + err.Error()}}
	}
	if _, err := Compile(raw); err != nil {
		return []Issue{{Message: err.Error()}}
	}
	l := &linter{lim: lim, defs: map[string]any{}}
	if defs, ok := doc["$defs"].(map[string]any); ok {
		l.defs = defs
	}
	if doc["type"] != "object" {
		l.add("", `the root must be {"type":"object"}`)
	}
	l.node(doc, "", 0, false)
	sort.Slice(l.out, func(i, j int) bool { return l.out[i].Path < l.out[j].Path })
	return l.out
}

type linter struct {
	lim  Limits
	defs map[string]any
	out  []Issue
}

func (l *linter) add(path, format string, a ...any) {
	l.out = append(l.out, Issue{Path: path, Message: fmt.Sprintf(format, a...)})
}

func (l *linter) node(n map[string]any, path string, depth int, inOneOf bool) {
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if msg, bad := why[k]; bad {
			l.add(path+"/"+escape(k), "%s", msg)
		} else if !allowed[k] {
			if strings.HasPrefix(k, "x-") {
				l.add(path+"/"+escape(k), "unknown hint %q (known: x-ui, x-secret, x-options, x-action, x-flow)", k)
			} else {
				l.add(path+"/"+escape(k), "keyword %q is outside the renderable subset", k)
			}
		}
	}
	if ref, ok := n["$ref"].(string); ok {
		name, local := strings.CutPrefix(ref, "#/$defs/")
		if !local {
			l.add(path+"/$ref", "only local #/$defs/ references are allowed")
		} else if d, ok := l.defs[name].(map[string]any); !ok {
			l.add(path+"/$ref", "unknown definition %q", name)
		} else if depth <= l.lim.MaxDepth+1 { // stop on recursive definitions
			l.node(d, path, depth, inOneOf)
		}
	}
	if t, ok := n["type"]; ok {
		if _, single := t.(string); !single {
			l.add(path+"/type", "type must be a single string; use a default instead of null")
		}
	}
	typ, _ := n["type"].(string)
	if ap, ok := n["additionalProperties"]; ok {
		if _, isBool := ap.(bool); !isBool {
			l.add(path+"/additionalProperties", "additionalProperties must be true or false; maps cannot be rendered")
		}
	}
	if typ == "object" {
		if depth > l.lim.MaxDepth {
			l.add(path, "objects nest deeper than %d levels; flatten with x-ui.group instead", l.lim.MaxDepth)
		}
		props, _ := n["properties"].(map[string]any)
		for _, name := range sortedKeys(props) {
			p, ok := props[name].(map[string]any)
			if !ok {
				l.add(path+"/properties/"+escape(name), "property schema must be an object")
				continue
			}
			l.node(p, path+"/properties/"+escape(name), depth+1, inOneOf)
		}
		if req, ok := n["required"].([]any); ok {
			for _, r := range req {
				if s, _ := r.(string); props[s] == nil {
					l.add(path+"/required", "required names unknown property %q", r)
				}
			}
		}
		if _, ok := n["x-options"]; ok {
			l.add(path+"/x-options", "x-options belongs on a scalar field")
		}
		l.checkDependsOn(props, path)
	}
	if typ == "array" {
		items, ok := n["items"].(map[string]any)
		if !ok {
			l.add(path, "arrays need an items schema")
		} else {
			if it, _ := items["type"].(string); it == "array" {
				l.add(path+"/items", "arrays of arrays cannot be rendered")
			}
			l.node(items, path+"/items", depth+1, inOneOf)
			if hasSecret(items) {
				l.add(path+"/items", "x-secret inside array items can't be sealed or kept when the list is edited; use one x-secret string field outside the array (for example a JSON or config-file textarea)")
			}
		}
	}
	if branches, ok := n["oneOf"].([]any); ok {
		l.oneOf(branches, path, depth, inOneOf)
	}
	l.hints(n, path, typ)
}

func (l *linter) oneOf(branches []any, path string, depth int, inOneOf bool) {
	if inOneOf {
		l.add(path+"/oneOf", "oneOf inside oneOf cannot be rendered; keep unions one level deep")
		return
	}
	if len(branches) < 2 {
		l.add(path+"/oneOf", "oneOf needs at least two branches")
	}
	disc := ""
	for i, b := range branches {
		bp := fmt.Sprintf("%s/oneOf/%d", path, i)
		bm, ok := b.(map[string]any)
		if !ok {
			l.add(bp, "branch must be an object schema")
			continue
		}
		props, _ := bm["properties"].(map[string]any)
		found := ""
		for _, name := range sortedKeys(props) {
			if pm, ok := props[name].(map[string]any); ok {
				if _, c := pm["const"]; c {
					found = name
					break
				}
			}
		}
		switch {
		case bm["type"] != "object":
			l.add(bp, `oneOf branches must be {"type":"object"}`)
		case found == "":
			l.add(bp, "oneOf branch needs a property with const (the discriminator the form switches on)")
		case disc != "" && found != disc:
			l.add(bp, "every branch must use the same discriminator %q, not %q", disc, found)
		}
		if disc == "" {
			disc = found
		}
		l.node(bm, bp, depth, true)
	}
}

func (l *linter) hints(n map[string]any, path, typ string) {
	if v, ok := n["x-secret"]; ok {
		if v != true {
			l.add(path+"/x-secret", "x-secret must be true")
		} else if typ != "string" {
			l.add(path+"/x-secret", "x-secret fields must be strings")
		} else if n["writeOnly"] != true {
			l.add(path+"/x-secret", "x-secret fields must also be writeOnly: true")
		}
		if _, d := n["default"]; d {
			l.add(path+"/default", "secrets cannot have defaults")
		}
	}
	if ui, ok := n["x-ui"]; ok {
		m, isObj := ui.(map[string]any)
		if !isObj {
			l.add(path+"/x-ui", "x-ui must be an object")
		}
		for k, v := range m {
			p := path + "/x-ui/" + escape(k)
			switch k {
			case "widget":
				if s, _ := v.(string); !slices.Contains(Widgets, s) {
					l.add(p, "unknown widget %v (known: %s)", v, strings.Join(Widgets, ", "))
				}
			case "group", "placeholder", "help", "unit":
				if _, ok := v.(string); !ok {
					l.add(p, "must be a string")
				}
			case "order":
				if _, ok := v.(float64); !ok {
					l.add(p, "must be a number")
				}
			case "advanced":
				if _, ok := v.(bool); !ok {
					l.add(p, "must be a boolean")
				}
			default:
				l.add(p, "unknown x-ui key %q (known: widget, group, order, advanced, placeholder, help, unit)", k)
			}
		}
	}
	if xo, ok := n["x-options"]; ok && typ != "object" {
		m, isObj := xo.(map[string]any)
		if rpc, _ := m["rpc"].(string); !isObj || rpc == "" {
			l.add(path+"/x-options", `x-options needs {"rpc": "<name>"}`)
		}
	}
	if a, ok := n["x-action"]; ok && a != "test" {
		l.add(path+"/x-action", `x-action must be "test"`)
	}
	if f, ok := n["x-flow"]; ok {
		if _, isObj := f.(map[string]any); !isObj {
			l.add(path+"/x-flow", "x-flow must be an object")
		}
	}
}

// dependsOn must name sibling properties, so the form knows what to refetch.
func (l *linter) checkDependsOn(props map[string]any, path string) {
	for _, name := range sortedKeys(props) {
		pm, _ := props[name].(map[string]any)
		xo, _ := pm["x-options"].(map[string]any)
		deps, _ := xo["dependsOn"].([]any)
		for _, d := range deps {
			if s, _ := d.(string); props[s] == nil || s == name {
				l.add(path+"/properties/"+escape(name)+"/x-options/dependsOn", "dependsOn names %v, which is not a sibling field", d)
			}
		}
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func or(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

func hasSecret(n map[string]any) bool {
	if n["x-secret"] == true {
		return true
	}
	props, _ := n["properties"].(map[string]any)
	for _, p := range props {
		if pm, ok := p.(map[string]any); ok && hasSecret(pm) {
			return true
		}
	}
	return false
}
