// Package schema handles component config schemas: JSON Schema 2020-12,
// restricted to the subset Kild's form renderer can display, plus x-ui,
// x-secret, x-options, x-action and x-flow hints (docs/04-component-system.md).
//
// Validation uses a full 2020-12 validator; Lint keeps schemas inside the subset,
// so what validates is always what the form can show.
package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// Schema is a compiled config schema.
type Schema struct {
	Raw      json.RawMessage
	doc      map[string]any
	compiled *jsonschema.Schema
}

var cache sync.Map // string(raw) → *Schema

// Compile parses and compiles raw. Results are cached by content, so callers
// may call it on every request.
func Compile(raw []byte) (*Schema, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte(`{"type":"object"}`)
	}
	if s, ok := cache.Load(string(raw)); ok {
		return s.(*Schema), nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("schema is not JSON: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("kild:config.json", doc); err != nil {
		return nil, err
	}
	compiled, err := c.Compile("kild:config.json")
	if err != nil {
		return nil, fmt.Errorf("schema does not compile: %w", err)
	}
	var plain map[string]any
	if err := json.Unmarshal(raw, &plain); err != nil {
		return nil, fmt.Errorf("schema root must be an object: %w", err)
	}
	s := &Schema{Raw: append(json.RawMessage(nil), raw...), doc: plain, compiled: compiled}
	cache.Store(string(raw), s)
	return s, nil
}

// Doc is the decoded schema, for walking. Do not modify.
func (s *Schema) Doc() map[string]any { return s.doc }

// Validate checks a config document and returns errors by JSON pointer.
func (s *Schema) Validate(config []byte) []*componentv1.FieldError {
	if len(bytes.TrimSpace(config)) == 0 {
		config = []byte("{}")
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(config))
	if err != nil {
		return []*componentv1.FieldError{{Path: "", Message: "config is not valid JSON: " + err.Error(), Code: "json"}}
	}
	err = s.compiled.Validate(inst)
	if err == nil {
		return nil
	}
	ve, ok := err.(*jsonschema.ValidationError)
	if !ok {
		return []*componentv1.FieldError{{Message: err.Error(), Code: "invalid"}}
	}
	var out []*componentv1.FieldError
	seen := map[string]bool{}
	for _, u := range ve.BasicOutput().Errors {
		if u.Error == nil {
			continue
		}
		msg := message(u.Error)
		code := u.KeywordLocation[strings.LastIndex(u.KeywordLocation, "/")+1:]
		// Skip the wrapper errors ("doesn't validate with …") that only point at children.
		if code == "properties" || code == "items" || code == "$ref" || code == "" || strings.HasPrefix(msg, "doesn't validate with") {
			continue
		}
		key := u.InstanceLocation + "\x00" + msg
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, &componentv1.FieldError{Path: u.InstanceLocation, Message: msg, Code: code})
	}
	if len(out) == 0 {
		out = append(out, &componentv1.FieldError{Message: ve.Error(), Code: "invalid"})
	}
	return out
}

// message is the validator's, with limits as they are written: it prints 65535 as 65,535 and 2000000 as 2e+06.
func message(e *jsonschema.OutputError) string {
	limit := func(name string, got, want *big.Rat) string {
		n := func(r *big.Rat) string {
			f, _ := r.Float64()
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return fmt.Sprintf("%s: got %s, want %s", name, n(got), n(want))
	}
	length := func(name string, got, want int) string { return fmt.Sprintf("%s: got %d, want %d", name, got, want) }
	switch k := e.Kind.(type) {
	case *kind.Minimum:
		return limit("minimum", k.Got, k.Want)
	case *kind.Maximum:
		return limit("maximum", k.Got, k.Want)
	case *kind.ExclusiveMinimum:
		return limit("exclusiveMinimum", k.Got, k.Want)
	case *kind.ExclusiveMaximum:
		return limit("exclusiveMaximum", k.Got, k.Want)
	case *kind.MultipleOf:
		return limit("multipleOf", k.Got, k.Want)
	case *kind.MinLength:
		return length("minLength", k.Got, k.Want)
	case *kind.MaxLength:
		return length("maxLength", k.Got, k.Want)
	case *kind.MinItems:
		return length("minItems", k.Got, k.Want)
	case *kind.MaxItems:
		return length("maxItems", k.Got, k.Want)
	}
	return e.String()
}

// Defaults builds the config an empty form starts with: every `default`,
// recursing into objects. Secrets never get defaults.
func (s *Schema) Defaults() map[string]any {
	out, _ := defaults(s.doc).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func defaults(node map[string]any) any {
	if d, ok := node["default"]; ok {
		return d
	}
	if node["type"] != "object" {
		return nil
	}
	props, _ := node["properties"].(map[string]any)
	obj := map[string]any{}
	for name, p := range props {
		pm, ok := p.(map[string]any)
		if !ok || pm["x-secret"] == true {
			continue
		}
		if v := defaults(pm); v != nil {
			obj[name] = v
		}
	}
	return obj
}

// SecretPaths lists the JSON pointers of every x-secret field.
func (s *Schema) SecretPaths() []string {
	var out []string
	var walk func(node map[string]any, ptr string)
	walk = func(node map[string]any, ptr string) {
		if node["x-secret"] == true {
			out = append(out, ptr)
			return
		}
		props, _ := node["properties"].(map[string]any)
		for name, p := range props {
			if pm, ok := p.(map[string]any); ok {
				walk(pm, ptr+"/"+escape(name))
			}
		}
		branches, _ := node["oneOf"].([]any)
		for _, b := range branches {
			if bm, ok := b.(map[string]any); ok {
				walk(bm, ptr)
			}
		}
	}
	walk(s.doc, "")
	return out
}

// Redact removes secret values so a config can be sent to a browser. It returns
// the pointers of secrets that were set, so the form can show "set".
func (s *Schema) Redact(config []byte) (json.RawMessage, []string, error) {
	var doc map[string]any
	if err := json.Unmarshal(config, &doc); err != nil {
		return nil, nil, err
	}
	var set []string
	for _, p := range s.SecretPaths() {
		if v, ok := get(doc, p); ok && v != "" && v != nil {
			set = append(set, p)
		}
		del(doc, p)
	}
	out, err := json.Marshal(doc)
	return out, set, err
}

// MergeSecrets copies secret values from old into next wherever next leaves
// them out, because browsers never get secrets back and so never resend them.
// An explicit null in next clears the secret.
func (s *Schema) MergeSecrets(old, next []byte) (json.RawMessage, error) {
	var o, n map[string]any
	if len(old) > 0 {
		if err := json.Unmarshal(old, &o); err != nil {
			return nil, err
		}
	}
	if err := json.Unmarshal(next, &n); err != nil {
		return nil, err
	}
	if n == nil {
		n = map[string]any{}
	}
	for _, p := range s.SecretPaths() {
		v, present := get(n, p)
		switch {
		case present && v == nil:
			del(n, p)
		case !present:
			if ov, ok := get(o, p); ok {
				set(n, p, ov)
			}
		}
	}
	return json.Marshal(n)
}

func escape(s string) string { return strings.NewReplacer("~", "~0", "/", "~1").Replace(s) }

func split(ptr string) []string {
	if ptr == "" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(ptr, "/"), "/")
	r := strings.NewReplacer("~1", "/", "~0", "~")
	for i := range parts {
		parts[i] = r.Replace(parts[i])
	}
	return parts
}

func get(doc map[string]any, ptr string) (any, bool) {
	var cur any = doc
	for _, k := range split(ptr) {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func set(doc map[string]any, ptr string, v any) {
	parts := split(ptr)
	cur := doc
	for _, k := range parts[:len(parts)-1] {
		next, ok := cur[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[k] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = v
}

func del(doc map[string]any, ptr string) {
	parts := split(ptr)
	cur := doc
	for _, k := range parts[:len(parts)-1] {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, parts[len(parts)-1])
}
