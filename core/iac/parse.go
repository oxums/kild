package iac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/domain"
)

// Problem is one thing wrong with the file, located by JSON Pointer and, when
// the file is at hand, by line.
type Problem struct {
	Path        string `json:"path" doc:"JSON Pointer in the file, e.g. /resources/web/volumes/0/volume."`
	Line        int    `json:"line,omitempty"`
	Column      int    `json:"column,omitempty"`
	File        string `json:"file,omitempty" doc:"The file the line is in, when it is not the project file itself (one a TypeScript project file imports)."`
	Environment string `json:"environment,omitempty" doc:"The environment whose merged document has the problem."`
	Message     string `json:"message"`
	Fix         string `json:"fix,omitempty"`
}

// Where is "line 12, resources.web.volumes.0.volume:" for one-line messages.
func (p Problem) Where() string {
	var parts []string
	if p.Line > 0 {
		parts = append(parts, fmt.Sprintf("line %d", p.Line))
	}
	if p.Environment != "" {
		parts = append(parts, "environment "+p.Environment)
	}
	if dotted := Dotted(p.Path); dotted != "" {
		parts = append(parts, dotted)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ") + ":"
}

func (p Problem) String() string {
	s := strings.TrimSpace(p.Where() + " " + p.Message)
	if p.Fix != "" {
		s += " Fix: " + p.Fix
	}
	return s
}

// Error carries every problem found, sorted by line.
type Error struct{ Problems []Problem }

func (e *Error) Error() string {
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		lines[i] = p.String()
	}
	return "the project file is not valid:\n" + strings.Join(lines, "\n")
}

func problemsErr(ps []Problem) error {
	if len(ps) == 0 {
		return nil
	}
	sort.SliceStable(ps, func(i, j int) bool {
		if ps[i].Line != ps[j].Line {
			return ps[i].Line < ps[j].Line
		}
		return ps[i].Path < ps[j].Path
	})
	return &Error{Problems: ps}
}

// Dotted turns a JSON Pointer into resources.web.variables.API_KEY.
func Dotted(ptr string) string {
	ptr = strings.TrimPrefix(ptr, "/")
	if ptr == "" {
		return ""
	}
	parts := strings.Split(ptr, "/")
	un := strings.NewReplacer("~1", "/", "~0", "~")
	for i, p := range parts {
		parts[i] = un.Replace(p)
	}
	return strings.Join(parts, ".")
}

func pointer(path ...string) string {
	if len(path) == 0 {
		return ""
	}
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	var b strings.Builder
	for _, p := range path {
		b.WriteString("/" + esc.Replace(p))
	}
	return b.String()
}

// Parsed is a parsed file: its decoded header, the raw (JSON-shaped) value and
// the YAML tree for line numbers.
type Parsed struct {
	File File // header and base body; Environments and PR as written
	raw  map[string]any
	root *yaml.Node
	at   map[string]Position // an evaluated file's lines (ParseEvaluated); root is nil
}

// Position is a place in a source file.
type Position struct {
	File         string
	Line, Column int
}

// topKeys are the file's own keys; everything else is the base body.
var topKeys = map[string]bool{"$schema": true, "version": true, "project": true, "workspace": true, "environments": true, "pr": true, "automations": true}

// Parse reads a YAML or JSON file (JSON is YAML) and checks it against the
// schema. Problems carry line numbers.
func Parse(content []byte) (*Parsed, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(content))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, problemsErr([]Problem{{Message: "The file is empty.", Fix: "Start from `kild pull`, or write at least `version: 1` and an `environments:` block."}})
		}
		return nil, problemsErr([]Problem{yamlProblem(err)})
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, problemsErr([]Problem{{Line: root.Line, Column: root.Column, Message: "The file must be a mapping (key: value pairs) at the top.", Fix: "Start it with `version: 1`."}})
	}
	v, err := toValue(root)
	if err != nil {
		return nil, problemsErr([]Problem{*err})
	}
	raw := v.(map[string]any)
	p := &Parsed{raw: raw, root: root}
	if ps := validateSchema(raw); len(ps) > 0 {
		for i := range ps {
			ps[i].Line, ps[i].Column = p.locate("", ps[i].Path)
		}
		return nil, problemsErr(ps)
	}
	return p.finish()
}

// finish decodes the header of a file whose shape is checked.
func (p *Parsed) finish() (*Parsed, error) {
	b, _ := json.Marshal(p.raw)
	if err := decodeStrict(b, &p.File); err != nil {
		return nil, problemsErr([]Problem{{Message: err.Error()}})
	}
	if p.File.Version != Version {
		line, col := p.locate("", "/version")
		return nil, problemsErr([]Problem{{Path: "/version", Line: line, Column: col, Message: fmt.Sprintf("Format version %d is not supported by this kild (it reads version %d).", p.File.Version, Version),
			Fix: "Update kild, or write `version: 1`."}})
	}
	return p, nil
}

// ParseEvaluated checks the document a TypeScript project file evaluated to
// (D352): an empty base and a complete body per environment. at maps JSON
// Pointers in it to the lines that made them; a problem gets the line of its
// nearest known parent. Each body is checked as a base is, so an unknown field
// is named instead of failing in the merge.
func ParseEvaluated(doc []byte, at map[string]Position) (*Parsed, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, problemsErr([]Problem{{Message: "The evaluated file is not valid JSON: " + err.Error()}})
	}
	p := &Parsed{raw: raw, at: at}
	ps := validateSchema(raw)
	check := func(ptr string, body any) {
		m, ok := body.(map[string]any)
		if !ok {
			return // reported above
		}
		whole := map[string]any{"version": json.Number(strconv.Itoa(Version))}
		for k, v := range m {
			whole[k] = v
		}
		for _, x := range validateSchema(whole) {
			x.Path = ptr + x.Path
			ps = append(ps, x)
		}
	}
	envs, _ := raw["environments"].(map[string]any)
	for _, n := range p.Environments() {
		check(pointer("environments", n), envs[n])
	}
	check("/pr", raw["pr"])
	if len(ps) > 0 {
		seen := map[Problem]bool{}
		var out []Problem
		for _, x := range ps { // the same line usually makes the same mistake in every environment
			x.File, x.Line, x.Column = p.source("", x.Path)
			key := Problem{File: x.File, Line: x.Line, Column: x.Column, Message: x.Message}
			if x.Line == 0 || !seen[key] {
				out = append(out, x)
			}
			seen[key] = true
		}
		return nil, problemsErr(out)
	}
	return p.finish()
}

// source is where ptr, or its nearest known parent, was made.
func (p *Parsed) source(env, ptr string) (string, int, int) {
	if p.at == nil {
		line, col := p.locate(env, ptr)
		return "", line, col
	}
	switch env {
	case "":
	case PREnv:
		ptr = "/pr" + ptr
	default:
		ptr = pointer("environments", env) + ptr
	}
	pos := Nearest(p.at, ptr)
	return pos.File, pos.Line, pos.Column
}

// Nearest is the position of ptr, or of its nearest parent that has one.
func Nearest(at map[string]Position, ptr string) Position {
	for {
		if pos, ok := at[ptr]; ok {
			return pos
		}
		i := strings.LastIndex(ptr, "/")
		if i < 0 {
			return Position{}
		}
		ptr = ptr[:i]
	}
}

func yamlProblem(err error) Problem {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	p := Problem{Message: "Not valid YAML: " + msg, Fix: "Check indentation (spaces only, no tabs) and quote values that contain ': ' or start with special characters."}
	if _, rest, ok := strings.Cut(msg, "line "); ok {
		if f := strings.FieldsFunc(rest, func(r rune) bool { return r < '0' || r > '9' }); len(f) > 0 {
			p.Line, _ = strconv.Atoi(f[0])
		}
	}
	return p
}

// toValue converts a YAML node into JSON-shaped values: maps with string keys,
// slices, strings, bools, nil and json.Number (exact integers).
func toValue(n *yaml.Node) (any, *Problem) {
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return toValue(n.Content[0])
	case yaml.AliasNode:
		return toValue(n.Alias)
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode {
				return nil, &Problem{Line: k.Line, Column: k.Column, Message: "Keys must be plain text."}
			}
			if k.Value == "<<" {
				return nil, &Problem{Line: k.Line, Column: k.Column, Message: "YAML merge keys (<<) are not supported.", Fix: "Write the keys out, or use environments.<name> overrides."}
			}
			if _, dup := m[k.Value]; dup {
				return nil, &Problem{Line: k.Line, Column: k.Column, Message: fmt.Sprintf("%q is written twice in the same mapping.", k.Value), Fix: "Keep one of them."}
			}
			val, err := toValue(v)
			if err != nil {
				return nil, err
			}
			m[k.Value] = val
		}
		return m, nil
	case yaml.SequenceNode:
		s := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			val, err := toValue(c)
			if err != nil {
				return nil, err
			}
			s = append(s, val)
		}
		return s, nil
	}
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			return nil, &Problem{Line: n.Line, Column: n.Column, Message: err.Error()}
		}
		return b, nil
	case "!!int":
		var i int64
		if err := n.Decode(&i); err != nil {
			return nil, &Problem{Line: n.Line, Column: n.Column, Message: fmt.Sprintf("%s is not a whole number that fits in 64 bits.", n.Value)}
		}
		return json.Number(strconv.FormatInt(i, 10)), nil
	case "!!float":
		var f float64
		if err := n.Decode(&f); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, &Problem{Line: n.Line, Column: n.Column, Message: fmt.Sprintf("%s is not a finite number.", n.Value)}
		}
		return json.Number(strconv.FormatFloat(f, 'f', -1, 64)), nil
	}
	return n.Value, nil // strings, timestamps and anything else stay text
}

// locate finds the line of ptr: inside environments.<env> first (when env is
// set), then in the base. It returns the deepest node that exists.
func (p *Parsed) locate(env, ptr string) (int, int) {
	if p == nil || p.root == nil {
		return 0, 0
	}
	path := splitPointer(ptr)
	prefix := []string{"environments", env}
	if env == PREnv {
		prefix = []string{"pr"}
	}
	if env != "" {
		if n, depth := find(p.root, append(prefix, path...)); n != nil && depth > len(prefix) {
			return n.Line, n.Column
		}
	}
	if n, depth := find(p.root, path); n != nil && depth > 0 {
		return n.Line, n.Column
	}
	if env != "" {
		if n, _ := find(p.root, prefix); n != nil {
			return n.Line, n.Column
		}
	}
	return 0, 0
}

func splitPointer(ptr string) []string {
	ptr = strings.TrimPrefix(ptr, "/")
	if ptr == "" {
		return nil
	}
	un := strings.NewReplacer("~1", "/", "~0", "~")
	parts := strings.Split(ptr, "/")
	for i := range parts {
		parts[i] = un.Replace(parts[i])
	}
	return parts
}

// find walks path from n and returns the deepest node reached (the key node
// for mapping entries, so the line points at the key) and how deep it got.
func find(n *yaml.Node, path []string) (*yaml.Node, int) {
	cur, best, depth := n, n, 0
	for _, seg := range path {
		if cur.Kind == yaml.AliasNode {
			cur = cur.Alias
		}
		switch cur.Kind {
		case yaml.MappingNode:
			var next *yaml.Node
			for i := 0; i+1 < len(cur.Content); i += 2 {
				if cur.Content[i].Value == seg {
					best, next = cur.Content[i], cur.Content[i+1]
					break
				}
			}
			if next == nil {
				return best, depth
			}
			cur = next
		case yaml.SequenceNode:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(cur.Content) {
				return best, depth
			}
			cur = cur.Content[i]
			best = cur
		default:
			return best, depth
		}
		depth++
	}
	return best, depth
}

// Environments lists the environment names the file manages, sorted.
func (p *Parsed) Environments() []string {
	envs, _ := p.raw["environments"].(map[string]any)
	out := make([]string, 0, len(envs))
	for k := range envs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// HasPR reports whether the file has a pr block.
func (p *Parsed) HasPR() bool { return p.raw["pr"] != nil }

// RawPR is the pr block as written (JSON-shaped), to carry over on pull.
func (p *Parsed) RawPR() any { return p.raw["pr"] }

// base is the base body as JSON-shaped values.
func (p *Parsed) base() map[string]any {
	out := map[string]any{}
	for k, v := range p.raw {
		if !topKeys[k] {
			out[k] = v
		}
	}
	return out
}

// Body returns the body for environment env: the base with
// environments.<env> merged over it (RFC 7386). env "" is the base alone;
// env "pr" with pr set uses the pr block.
func (p *Parsed) Body(env string) (*Body, error) {
	merged := any(p.base())
	var patch any
	switch {
	case env == PREnv:
		patch = p.raw["pr"]
	case env != "":
		envs, _ := p.raw["environments"].(map[string]any)
		patch = envs[env]
	}
	if patch != nil {
		if _, ok := patch.(map[string]any); !ok {
			line, col := p.locate("", pointer("environments", env))
			return nil, problemsErr([]Problem{{Path: pointer("environments", env), Line: line, Column: col, Message: "An environment's overrides must be a mapping (or {} to inherit the base)."}})
		}
		merged = domain.MergePatch(merged, patch)
	}
	b, _ := json.Marshal(merged)
	var body Body
	if err := decodeStrict(b, &body); err != nil {
		return nil, problemsErr([]Problem{{Environment: displayEnv(env), Message: "After merging this environment's overrides: " + err.Error(),
			Fix: "An override replaces a whole value where the base has a string or a list; write the full value in the override."}})
	}
	return &body, nil
}

// PREnv names the pr block where an environment name is expected.
const PREnv = "\x00pr"

// FromEnvNames lists every fromEnv variable name the file uses, sorted: what
// the CLI reads from its environment and sends with a plan or apply.
func (p *Parsed) FromEnvNames() []string {
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			if s, ok := t["fromEnv"].(string); ok && s != "" {
				seen[s] = true
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(p.raw)
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// decodeStrict decodes JSON refusing unknown fields, keeping numbers exact.
func decodeStrict(b []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	return dec.Decode(out)
}

// Locate adds line numbers to problems found in environment env's merged body
// (PREnv for the pr block) and returns them as an *Error (nil when none).
func (p *Parsed) Locate(env string, ps []Problem) error {
	for i := range ps {
		if ps[i].Line == 0 {
			ps[i].File, ps[i].Line, ps[i].Column = p.source(env, ps[i].Path)
		}
		if env != "" {
			ps[i].Environment = displayEnv(env)
		}
	}
	return problemsErr(ps)
}

func displayEnv(env string) string {
	if env == PREnv {
		return "pr"
	}
	return env
}
