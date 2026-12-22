// Package ts writes the TypeScript side of the project file (D352,
// docs/24-iac-file.md "TypeScript"): `kild.gen.ts` (the types of one instance
// and the helpers a `.kild/project.ts` imports) and a live project as a
// `project.ts`. It only writes text. Running a project file is cmd/kild's job,
// on the machine that runs kild, never the server's.
//
// Every text that comes from a server (names, descriptions, ids, defaults)
// goes through str, comment or prop, so it can only ever be a string, a
// comment or a key. The CLI fetches Input as data and generates the file
// itself: code written by a server is never run.
package ts

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
)

// GenFile is the generated file's name, beside the project file.
const GenFile = "kild.gen.ts"

// TypesPath is where the server publishes the types.
const TypesPath = "/v1/schemas/project-file.ts"

// TSConfig and PackageJSON go beside the generated file when missing: the
// options Node recommends for files it runs itself
// (https://nodejs.org/api/typescript.html), and ES modules whatever the
// repository's own package.json says.
const (
	TSConfig = `{
  "compilerOptions": {
    "target": "esnext",
    "module": "preserve",
    "lib": ["esnext", "dom"],
    "strict": true,
    "noEmit": true,
    "skipLibCheck": true,
    "erasableSyntaxOnly": true,
    "verbatimModuleSyntax": true,
    "allowImportingTsExtensions": true
  },
  "include": ["**/*.ts"]
}
`
	PackageJSON = `{
  "private": true,
  "type": "module"
}
`
)

//go:embed helpers.ts
var helpers string

// Input is what an instance says about itself: data only.
type Input struct {
	Version    string                     `json:"version"`           // the server's
	Project    string                     `json:"project,omitempty"` // whose components are listed
	Kinds      map[string]json.RawMessage `json:"kinds"`             // resource kind → its config's JSON Schema, or a string naming the kind it equals
	Components []Component                `json:"components,omitempty"`
	Templates  []Template                 `json:"templates,omitempty"`
}

// Component is a component instance the project may use.
type Component struct {
	ID        string `json:"id"`
	Component string `json:"component"`
	Name      string `json:"name"`
}

// Template is a database template with its values filled in.
type Template struct {
	ID        string             `json:"id"`
	Title     string             `json:"title,omitempty"`
	Image     string             `json:"image"`
	Icon      *domain.Icon       `json:"icon,omitempty"`
	Config    map[string]any     `json:"config,omitempty"`
	Variables map[string]iac.Var `json:"variables,omitempty"`
	Volumes   []TemplateVolume   `json:"volumes,omitempty"`
	Meta      json.RawMessage    `json:"meta"`
}

// TemplateVolume is a volume a template's database keeps its data on.
type TemplateVolume struct {
	Name      string         `json:"name"`
	MountPath string         `json:"mountPath"`
	Config    map[string]any `json:"config,omitempty"`
}

// Hash identifies the server's settings and templates. Its version alone does
// not change it, and neither do the component instances or this kild's own
// helpers: a file without them still compiles, and iac.ts.types_check=error
// must not stop a pipeline over them.
func (in Input) Hash() string {
	b, _ := json.Marshal(Input{Kinds: in.Kinds, Templates: in.Templates})
	b, _ = json.Marshal(decode(b)) // the same before and after a trip over the API
	return checksum(string(b))[:16]
}

// Header is what a generated file says about itself.
type Header struct {
	Server, Project, Types string
	Edited                 bool // its text is not what Kild wrote
}

var (
	headerLine = regexp.MustCompile(`(?m)^// kild-types server=(\S*) project=(\S*) types=(\S+) file=([0-9a-f]{64})\n`)
	writtenBy  = regexp.MustCompile(`(?m)^// Written by kild pull, checksum ([0-9a-f]{64})\. `)
	plainWord  = regexp.MustCompile(`[^A-Za-z0-9._+-]`)
)

func checksum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// unixLines undoes git's autocrlf, so a checkout on Windows keeps its checksum.
func unixLines(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }

// ReadHeader reads a generated file's header; ok is false when it has none.
func ReadHeader(content []byte) (h Header, ok bool) {
	s := unixLines(content)
	m := headerLine.FindStringSubmatchIndex(s)
	if m == nil {
		return h, false
	}
	at := func(i int) string { return s[m[2*i]:m[2*i+1]] }
	return Header{Server: at(1), Project: at(2), Types: at(3), Edited: at(4) != checksum(s[m[1]:])}, true
}

// Untouched reports whether content is a project file exactly as Render wrote it.
func Untouched(content []byte) bool {
	s := unixLines(content)
	m := writtenBy.FindStringSubmatchIndex(s)
	return m != nil && s[m[2]:m[3]] == checksum(s[strings.Index(s[m[0]:], "\n")+m[0]+1:])
}

// makers are the helper names of the kinds whose own name is a reserved word.
var makers = map[domain.ResourceKind]string{domain.KindFunction: "fn", domain.KindStatic: "staticSite"}

func maker(k domain.ResourceKind) string {
	if m := makers[k]; m != "" {
		return m
	}
	return string(k)
}

func upper(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func configType(k domain.ResourceKind) string { return upper(string(k)) + "Config" }

// Generate writes kild.gen.ts. unknown names the schema keywords it does not
// know: those fields are typed unknown.
func Generate(in Input) (file []byte, unknown []string) {
	g := &gen{}
	b := &strings.Builder{}
	doc := func(indent, text string) {
		if c := comment(text); c != "" {
			fmt.Fprintf(b, "%s/** %s */\n", indent, c)
		}
	}

	b.WriteString("\n// ---- component instances and templates ----\n\n")
	fmt.Fprintf(b, "export type Aspect = %s;\n\n", union(domain.BindingAspects))
	doc("", "A component instance this project may use, by id. Any other id is accepted too.")
	b.WriteString("export type ComponentId =\n")
	for _, c := range in.Components {
		fmt.Fprintf(b, "  | %s // %s\n", str(c.ID), comment(c.Component+", "+c.Name))
	}
	b.WriteString("  | (string & {});\n\n")
	doc("", "A database template: its image, variables and volume.")
	b.WriteString("export type DatabaseTemplateId =\n")
	for _, t := range in.Templates {
		fmt.Fprintf(b, "  | %s // %s\n", str(t.ID), comment(t.Title))
	}
	b.WriteString("  | (string & {});\n\n")

	b.WriteString("// ---- settings of each kind ----\n\n")
	for _, k := range domain.ResourceKinds {
		raw := in.Kinds[string(k)]
		var same string
		if json.Unmarshal(raw, &same) == nil && slices.Contains(domain.ResourceKinds, domain.ResourceKind(same)) && same != string(k) {
			fmt.Fprintf(b, "export type %s = %s;\n\n", configType(k), configType(domain.ResourceKind(same)))
			continue
		}
		var s map[string]any
		_ = json.Unmarshal(raw, &s) // missing or broken: any settings
		if props, _ := s["properties"].(map[string]any); len(props) > 0 {
			fmt.Fprintf(b, "export interface %s %s\n\n", configType(k), g.object(s, "/"+string(k), ""))
		} else {
			fmt.Fprintf(b, "export type %s = Record<string, unknown>;\n\n", configType(k))
		}
	}

	b.WriteString("// ---- the file's own parts ----\n\n")
	var schema struct {
		Defs map[string]map[string]any `json:"$defs"`
	}
	_ = json.Unmarshal(iac.Schema(), &schema)
	for _, d := range [][2]string{{"VarObject", "VariableObject"}, {"Icon", "Icon"}, {"FileMount", "FileMount"}, {"SharedFile", "SharedFile"}, {"VolumeGroup", "VolumeGroup"}} {
		fmt.Fprintf(b, "export interface %s %s\n\n", d[1], g.object(schema.Defs[d[0]], "/"+d[0], ""))
	}
	g.override = map[string]string{"/Resource/variables": "Record<string, Variable | undefined>", "/Resource/volumes": "Mount[]", "/Resource/bindings": "Bindings",
		"/Resource/kind": "", "/Resource/spec": ""}
	fmt.Fprintf(b, "export interface ResourceFields %s\n\n", g.object(schema.Defs["Resource"], "/Resource", ""))
	b.WriteString("export interface Source {\n  /** A container image. */\n  image?: string;\n  /** A Git repository. */\n  repo?: string;\n  /** Its branch. */\n  branch?: string;\n}\n\n")

	b.WriteString(helpers)
	b.WriteString("\n// ---- one function per kind ----\n\n")
	for _, k := range domain.ResourceKinds {
		if k == domain.KindDatabase {
			b.WriteString("export interface DatabaseInput extends ResourceInput<DatabaseConfig> {\n" +
				"  /** Start from a template: its image, settings, variables (a generated password included) and volume. */\n  template?: DatabaseTemplateId;\n}\n\n" +
				"/** A database. Its key is its private hostname. */\n" +
				"export function database(key: string, input: DatabaseInput = {}): Resource {\n  const { template, ...rest } = input;\n" +
				"  return template === undefined ? make(\"database\", key, rest) : fromTemplate(key, template, rest);\n}\n\n")
			continue
		}
		article := "A "
		if k == domain.KindStatic {
			article = "A static site: a "
		}
		fmt.Fprintf(b, "/** %s%s. Its key is its private hostname. */\nexport function %s(key: string, input: ResourceInput<%s> = {}): Resource {\n  return make(%s, key, input);\n}\n\n",
			article, k, maker(k), configType(k), str(string(k)))
	}
	b.WriteString("const databaseTemplates: Record<string, TemplateData> = {")
	for _, t := range in.Templates {
		id := t.ID
		raw, _ := json.Marshal(struct {
			Template
			ID    string `json:"id,omitempty"`
			Title string `json:"title,omitempty"`
		}{Template: t})
		fmt.Fprintf(b, "\n  %s: %s,", prop(id), literal(decode(raw), "  "))
	}
	b.WriteString("\n};\n")

	body := b.String()
	word := func(s string) string { return plainWord.ReplaceAllString(s, "_") }
	head := "// Generated by Kild for " + GenFile + ". Do not edit: `kild types` writes it again. Commit it with your project file.\n" +
		fmt.Sprintf("// kild-types server=%s project=%s types=%s file=%s\n", word(in.Version), word(in.Project), in.Hash(), checksum(body))
	return []byte(head + body), g.unknown
}

func union(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = str(n)
	}
	return strings.Join(out, " | ")
}
