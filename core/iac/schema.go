package iac

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Schema is the file's JSON Schema (2020-12), generated from the Go types so
// it never drifts from what Parse accepts. Served at SchemaPath.
var Schema = sync.OnceValue(func() []byte {
	reg := huma.NewMapRegistry("#/$defs/", huma.DefaultSchemaNamer)
	root := reg.Schema(reflect.TypeFor[File](), true, "ProjectFile")
	defs := map[string]any{}
	for name, s := range reg.Map() {
		defs[name] = jsonMap(s)
	}
	// Overrides are merge patches: any subset of the body, null removes a key.
	nullable := func(s map[string]any) map[string]any {
		return map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
	}
	patchMap := nullable(map[string]any{"type": "object", "additionalProperties": nullable(map[string]any{})})
	defs["Override"] = map[string]any{
		"type": "object", "additionalProperties": false,
		"description": "An RFC 7386 merge patch over the base: only the keys to change; null removes a key (a whole resource, a variable…). Lists and strings are replaced whole.",
		"properties": map[string]any{
			"resources":       nullable(map[string]any{"type": "object", "additionalProperties": nullable(map[string]any{"type": "object"})}),
			"sharedVariables": patchMap, "bindings": patchMap, "volumeGroups": patchMap, "sharedFiles": patchMap,
		},
	}
	ref := map[string]any{"$ref": "#/$defs/Override"}
	if f, ok := defs[strings.TrimPrefix(root.Ref, "#/$defs/")].(map[string]any); ok {
		props, _ := f["properties"].(map[string]any)
		if env, ok := props["environments"].(map[string]any); ok {
			env["additionalProperties"] = nullable(ref)
			env["propertyNames"] = map[string]any{"pattern": `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`}
			delete(env, "type")
			env["type"] = "object"
		}
		if pr, ok := props["pr"].(map[string]any); ok {
			desc := pr["description"]
			props["pr"] = map[string]any{"description": desc, "anyOf": []any{ref, map[string]any{"type": "null"}}}
		}
		// Resource keys are hostnames.
		if res, ok := props["resources"].(map[string]any); ok {
			res["propertyNames"] = map[string]any{"pattern": `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`}
		}
	}
	doc := map[string]any{
		"$schema":     "https://json-schema.org/draft/2020-12/schema",
		"title":       "Kild project file",
		"description": "`.kild/project.yaml`: a project's environments as code (docs/24-iac-file.md).",
		"$defs":       defs,
	}
	for k, v := range jsonMap(root) {
		doc[k] = v
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return b
})

func jsonMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

var printer = message.NewPrinter(language.English)

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema()))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("kild:project-file.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("kild:project-file.json")
})

// validateSchema checks the raw file against Schema, one problem per place.
func validateSchema(raw map[string]any) []Problem {
	sch, err := compiled()
	if err != nil {
		return []Problem{{Message: "internal: the project file schema does not compile: " + err.Error()}}
	}
	b, _ := json.Marshal(raw)
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		return []Problem{{Message: err.Error()}}
	}
	err = sch.Validate(inst)
	if err == nil {
		return nil
	}
	ve, ok := err.(*jsonschema.ValidationError)
	if !ok {
		return []Problem{{Message: err.Error()}}
	}
	best := map[string]string{}
	var walk func(e *jsonschema.ValidationError, loc string)
	walk = func(e *jsonschema.ValidationError, loc string) {
		if l := pointer(e.InstanceLocation...); len(l) > len(loc) {
			loc = l
		}
		switch k := e.ErrorKind.(type) {
		case *kind.AdditionalProperties:
			for _, name := range k.Properties {
				best[loc+"/"+escape(name)] = fmt.Sprintf("Unknown field %q. Check the spelling (editors complete fields when the schema comment is at the top), or see docs/24-iac-file.md.", name)
			}
			return
		case *kind.Enum:
			want := make([]string, len(k.Want))
			for i, w := range k.Want {
				want[i] = fmt.Sprint(w)
			}
			best[loc] = fmt.Sprintf("%v is not allowed here; use one of: %s.", k.Got, strings.Join(want, ", "))
			return
		}
		if pn, ok := e.ErrorKind.(*kind.PropertyNames); ok {
			parent := "/resources" // the library's instance location is unreliable here; the schema location says which map
			if strings.Contains(e.SchemaURL, "environments") {
				parent = "/environments"
			}
			loc = parent + "/" + escape(pn.Property)
			best[loc] = fmt.Sprintf("%q is not a valid key here: resource keys are hostnames (lowercase letters, digits and '-', up to 63), environment names letters, digits, '.', '_' and '-'.", pn.Property)
			return
		}
		if len(e.Causes) == 0 {
			if _, seen := best[loc]; !seen {
				best[loc] = friendly(e.ErrorKind.LocalizedString(printer))
			}
			return
		}
		if _, ok := e.ErrorKind.(*kind.OneOf); ok && len(e.Causes) > 1 {
			best[loc] = "Write a plain string, or an object with value, scope, secret and fromEnv (e.g. { secret: true, fromEnv: NAME })."
			return
		}
		for _, c := range e.Causes {
			walk(c, loc)
		}
	}
	walk(ve, "")
	locs := make([]string, 0, len(best))
	for l := range best {
		locs = append(locs, l)
	}
	sort.Strings(locs)
	var out []Problem
	for _, l := range locs {
		out = append(out, Problem{Path: l, Message: best[l]})
	}
	if len(out) == 0 {
		out = []Problem{{Message: ve.Error()}}
	}
	return out
}

// friendly rewords the validator's terse messages.
func friendly(msg string) string {
	switch {
	case strings.HasPrefix(msg, "additional properties "), strings.HasPrefix(msg, "additionalProperties "):
		return "Unknown field " + strings.TrimPrefix(strings.TrimPrefix(msg, "additional properties "), "additionalProperties ") +
			". Check the spelling (the editor completes fields when the schema comment is at the top), or see docs/24-iac-file.md."
	case strings.HasPrefix(msg, "missing property "), strings.HasPrefix(msg, "missing properties "):
		return "Required: " + strings.TrimPrefix(strings.TrimPrefix(msg, "missing properties "), "missing property ") + "."
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}
