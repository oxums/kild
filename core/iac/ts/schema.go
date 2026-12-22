package ts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// ---- text that is safe in TypeScript ----

// str writes s as a string literal. Characters that end a line for JavaScript,
// that do not show, or that reorder the text around them are escaped.
func str(s string) string {
	b := &strings.Builder{}
	b.WriteByte('"')
	for _, r := range s {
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
		case hidden(r):
			fmt.Fprintf(b, `\u{%x}`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func hidden(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co, unicode.Cs) || r == unicode.ReplacementChar
}

// comment is s on one line, unable to end the comment it is written in.
func comment(s string) string {
	s = strings.Map(func(r rune) rune {
		if hidden(r) {
			return ' '
		}
		return r
	}, s)
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "*/", `*\/`)
}

var identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// prop writes a property name; __proto__ would set the prototype unless computed.
func prop(name string) string {
	switch {
	case name == "__proto__":
		return `["__proto__"]`
	case identifier.MatchString(name):
		return name
	}
	return str(name)
}

// decode reads JSON keeping numbers exact.
func decode(raw []byte) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	return v
}

// literal writes a JSON value (from decode) as an expression.
func literal(v any, indent string) string {
	switch t := v.(type) {
	case map[string]any:
		return object(sortedEntries(t, func(k string) string { return literal(t[k], indent+"  ") }), indent)
	case []any:
		items := make([]string, len(t))
		for i, x := range t {
			items[i] = literal(x, indent+"  ")
		}
		return brackets("[", items, "]", indent)
	case string:
		return str(t)
	case nil:
		return "null"
	}
	b, _ := json.Marshal(v) // numbers and booleans
	return string(b)
}

func sortedEntries(m map[string]any, value func(string) string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = prop(k) + ": " + value(k)
	}
	return out
}

func object(entries []string, indent string) string {
	if len(entries) == 0 {
		return "{}"
	}
	return brackets("{", entries, "}", indent)
}

// lineWidth is how long a list or object may get before it is broken up.
const lineWidth = 90

func brackets(open string, items []string, end, indent string) string {
	one := strings.Join(items, ", ")
	if len(one)+len(indent) <= lineWidth && !strings.Contains(one, "\n") {
		if open == "{" {
			return "{ " + one + " }"
		}
		return open + one + end
	}
	return open + "\n" + indent + "  " + strings.Join(items, ",\n"+indent+"  ") + ",\n" + indent + end
}

// ---- JSON Schema to types ----

type gen struct {
	override map[string]string // path → type; "" leaves the property out
	unknown  []string
}

// described are keywords that say nothing a type can; some reach the comment.
var described = []string{"title", "description", "default", "examples", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "pattern", "format", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "propertyNames", "deprecated", "$schema", "$id", "$comment"}

// typed are the keywords typ and object read.
var typed = []string{"type", "enum", "const", "properties", "required", "additionalProperties", "items", "oneOf", "anyOf"}

// known records the keywords of s this generator does not know.
func (g *gen) known(s map[string]any, path string) bool {
	ok := true
	for _, k := range sortedKeys(s) {
		if !strings.HasPrefix(k, "x-") && !slices.Contains(described, k) && !slices.Contains(typed, k) {
			g.unknown = append(g.unknown, path+": "+k)
			ok = false
		}
	}
	return ok
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (g *gen) typ(s map[string]any, path, indent string) string {
	if t, ok := g.override[path]; ok {
		return t
	}
	if ref, _ := s["$ref"].(string); ref == "#/$defs/Icon" || ref == "#/$defs/FileMount" { // the shared parts inside another one
		return strings.TrimPrefix(ref, "#/$defs/")
	}
	if !g.known(s, path) {
		return "unknown"
	}
	if c, ok := s["const"]; ok {
		return literal(c, indent)
	}
	if list, ok := s["enum"].([]any); ok && len(list) > 0 {
		return joined(list, func(v any) string { return literal(v, indent) })
	}
	for _, k := range []string{"oneOf", "anyOf"} {
		if list, ok := s[k].([]any); ok && len(list) > 0 {
			return joined(list, func(v any) string {
				m, _ := v.(map[string]any)
				return g.typ(m, path, indent)
			})
		}
	}
	if list, ok := s["type"].([]any); ok {
		return joined(list, func(v any) string {
			name, _ := v.(string)
			return g.named(name, s, path, indent)
		})
	}
	name, _ := s["type"].(string)
	return g.named(name, s, path, indent)
}

// joined is a union without repeats.
func joined(list []any, one func(any) string) string {
	var out []string
	for _, v := range list {
		if t := one(v); !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return strings.Join(out, " | ")
}

func (g *gen) named(name string, s map[string]any, path, indent string) string {
	switch name {
	case "string", "boolean", "null":
		return name
	case "integer", "number":
		return "number"
	case "array":
		items, _ := s["items"].(map[string]any)
		return "(" + g.typ(items, path+"/items", indent) + ")[]"
	case "object":
		if props, _ := s["properties"].(map[string]any); len(props) > 0 {
			return g.object(s, path, indent)
		}
		value := "unknown"
		if ap, ok := s["additionalProperties"].(map[string]any); ok {
			value = g.typ(ap, path+"/*", indent)
		}
		return "Record<string, " + value + ">"
	}
	return "unknown"
}

// object writes an object type's body, each property with what is known about it.
func (g *gen) object(s map[string]any, path, indent string) string {
	g.known(s, path)
	props, _ := s["properties"].(map[string]any)
	required, _ := s["required"].([]any)
	b := &strings.Builder{}
	b.WriteString("{\n")
	for _, name := range sortedKeys(props) {
		p, _ := props[name].(map[string]any)
		t := g.typ(p, path+"/"+name, indent+"  ")
		if t == "" {
			continue
		}
		if c := about(p); c != "" {
			fmt.Fprintf(b, "%s  /** %s */\n", indent, c)
		}
		opt := "?"
		if slices.Contains(required, any(name)) {
			opt = ""
		}
		fmt.Fprintf(b, "%s  %s%s: %s;\n", indent, typeProp(name), opt, t)
	}
	b.WriteString(indent + "}")
	return b.String()
}

// typeProp is prop for a type, where a computed name is not allowed and __proto__ is an ordinary one.
func typeProp(name string) string {
	if identifier.MatchString(name) {
		return name
	}
	return str(name)
}

// about is a setting's comment: title, description, default and range.
func about(s map[string]any) string {
	var out []string
	for _, k := range []string{"title", "description"} {
		if t, _ := s[k].(string); strings.TrimSpace(t) != "" {
			t = strings.TrimSpace(t)
			if !strings.ContainsAny(t[len(t)-1:], ".!?:") {
				t += "."
			}
			out = append(out, t)
		}
	}
	short := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	if d, ok := s["default"]; ok && len(short(d)) <= 80 {
		out = append(out, "Default: "+short(d)+".")
	}
	lo, hasLo := s["minimum"]
	hi, hasHi := s["maximum"]
	switch {
	case hasLo && hasHi:
		out = append(out, "From "+short(lo)+" to "+short(hi)+".")
	case hasLo:
		out = append(out, "At least "+short(lo)+".")
	case hasHi:
		out = append(out, "At most "+short(hi)+".")
	}
	return comment(strings.Join(out, " "))
}
