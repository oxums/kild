package ts

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac"
)

func fixture() Input {
	return Input{Version: "1.2.3", Project: "prj_1", Kinds: map[string]json.RawMessage{
		"service": json.RawMessage(`{"type":"object","properties":{
			"replicas":{"type":"integer","title":"Replicas","description":"How many run","default":1,"minimum":0,"maximum":50},
			"restartPolicy":{"type":"string","enum":["always","never"]},
			"domains":{"type":"array","items":{"type":"object","required":["kind"],"properties":{"kind":{"type":"string"},"port":{"type":["integer","null"]}}}},
			"labels":{"type":"object","additionalProperties":{"type":"string"}},
			"odd":{"if":{},"description":"Has a keyword nobody knows"}}}`),
		"cron": json.RawMessage(`"service"`), "volume": json.RawMessage(`[1]`), "bucket": json.RawMessage(`"no-such-kind"`)},
		Components: []Component{{ID: "cmp_1", Component: "c/docker", Name: "Docker"}}}
}

func TestGenerate(t *testing.T) {
	file, unknown := Generate(fixture())
	for _, want := range []string{
		`/** Replicas. How many run. Default: 1. From 0 to 50. */`, "\n  replicas?: number;", `restartPolicy?: "always" | "never";`, "kind: string;", "port?: number | null;",
		"labels?: Record<string, string>;", "/** Has a keyword nobody knows. */\n  odd?: unknown;", "export type CronConfig = ServiceConfig;",
		"export type VolumeConfig = Record<string, unknown>;", "export type BucketConfig = Record<string, unknown>;",
		`| "cmp_1" // c/docker, Docker`, "export function fn(", "export function staticSite(", "volumes?: Mount[];",
	} {
		if !bytes.Contains(file, []byte(want)) {
			t.Errorf("no %q", want)
		}
	}
	if !slices.Equal(unknown, []string{"/service/odd: if"}) {
		t.Errorf("unknown: %q", unknown)
	}
	if again, _ := Generate(fixture()); !bytes.Equal(file, again) {
		t.Error("the same input gave another file")
	}
	for _, k := range domain.ResourceKinds {
		if !bytes.Contains(file, []byte("export function "+maker(k)+"(")) {
			t.Errorf("no helper for %s", k)
		}
	}
}

// The parts of the file format reach the types: a field added to iac.Resource or a body is not forgotten here.
func TestGeneratorKnowsTheFormat(t *testing.T) {
	var schema struct {
		Properties map[string]any `json:"properties"`
		Defs       map[string]struct {
			Properties map[string]any `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(iac.Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	section := func(name string) string {
		file, unknown := Generate(Input{})
		if len(unknown) > 0 {
			t.Fatalf("the file's schema has keywords without a type: %q", unknown)
		}
		_, rest, ok := strings.Cut(string(file), "export interface "+name)
		if !ok {
			t.Fatalf("no %s", name)
		}
		body, _, _ := strings.Cut(rest, "\n}")
		return body
	}
	fields := section("ResourceFields")
	for f := range schema.Defs["Resource"].Properties {
		if f != "kind" && f != "spec" && !strings.Contains(fields, "\n  "+f+"?: ") {
			t.Errorf("ResourceFields lacks %s", f)
		}
	}
	known := section("EnvironmentBody") + section("ProjectOptions<E")
	for f := range schema.Properties {
		if f != "$schema" && f != "version" && !strings.Contains(known, "\n  "+f+"?: ") && !strings.Contains(known, "\n  "+f+": ") {
			t.Errorf("neither EnvironmentBody nor ProjectOptions has %s: add it in helpers.ts and render.go", f)
		}
	}
}

func TestHeader(t *testing.T) {
	in := fixture()
	file, _ := Generate(in)
	h, ok := ReadHeader(file)
	if !ok || h != (Header{Server: "1.2.3", Project: "prj_1", Types: in.Hash()}) {
		t.Fatalf("%+v %v", h, ok)
	}
	if h, ok = ReadHeader(bytes.ReplaceAll(file, []byte("\n"), []byte("\r\n"))); !ok || h.Edited {
		t.Errorf("a checkout with CRLF counts as edited: %+v", h)
	}
	if h, _ = ReadHeader(append(file, ' ')); !h.Edited {
		t.Error("an edit went unnoticed")
	}
	if _, ok = ReadHeader([]byte("export {}\n")); ok {
		t.Error("a header where there is none")
	}
	newer := fixture()
	newer.Version = "9"
	if newer.Hash() != in.Hash() {
		t.Error("the server's version alone makes the types old")
	}
	newer.Components = nil
	if newer.Hash() != in.Hash() {
		t.Error("another component list makes the types old")
	}
	newer.Kinds["bucket"] = json.RawMessage(`{"type":"object"}`)
	if newer.Hash() == in.Hash() {
		t.Error("another setting keeps the hash")
	}
	// A version cannot add a line to the header.
	newer.Version = "1\nexport const x = 1 //"
	file, _ = Generate(newer)
	if h, ok := ReadHeader(file); !ok || h.Edited || bytes.Contains(file, []byte("\nexport const x")) {
		t.Errorf("%+v %.300s", h, file)
	}
}

func parse(t *testing.T, yaml string) *iac.Parsed {
	t.Helper()
	p, err := iac.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// What kild pull writes for the awkward cases; cmd/kild runs the results.
func TestRender(t *testing.T) {
	p := parse(t, `version: 1
project: shop
sharedVariables: { LOG: info }
resources:
  my-api:
    kind: service
    spec: { source: { image: "acme/api:1" }, config: { replicas: 2 } }
    variables: { URL: "${{ db.DATABASE_URL }}", MIXED: "x ${{ db.DATABASE_URL }}", KEY: { secret: true, value: "${{ secret(8) }}" }, OTHER: "${{ elsewhere.X }}" }
  db: { kind: database, volumes: [{ volume: data, mountPath: /data }] }
  data: { kind: volume }
  class: { kind: service }
  a: { kind: service, variables: { X: "${{ b.X }}" } }
  b: { kind: service, variables: { X: "${{ a.X }}" } }
environments:
  production: {}
  staging: { resources: { my-api: { spec: { config: { replicas: 1 } } }, db: null, class: { kind: cron } } }
  test: { resources: { my-api: null } }
`)
	out, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{
		`import { cron, database, defineProject, image, secret, service, volume } from "./kild.gen.ts";`,
		`const myApi = service("my-api", {`, `source: image("acme/api:1")`, `replicas: env.pick({ production: 2, staging: 1 })`, `KEY: secret("${{ secret(8) }}")`,
		`MIXED: "x ${{ db.DATABASE_URL }}"`, `OTHER: "${{ elsewhere.X }}"`, `volume: data`, `env.is("production", "staging") && myApi`, `sharedVariables: { LOG: "info" }`,
		`URL: "${{ db.DATABASE_URL }}"`,    // db is not in staging, so its constant would be missing there
		`X: b.ref("X")`, `X: "${{ a.X }}"`, // a cycle: the first one written refers by text
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %s in\n%s", want, s)
		}
	}
	if strings.Index(s, "const data =") > strings.Index(s, "const db =") {
		t.Error("db uses data before it is made")
	}
	if strings.Contains(s, "const class =") {
		t.Error("a reserved word as a constant")
	}
	if !Untouched(out) || Untouched(append(out, '\n')) || !Untouched(bytes.ReplaceAll(out, []byte("\n"), []byte("\r\n"))) {
		t.Error("Untouched does not know its own file")
	}
	for _, n := range []string{"default", "pr"} {
		if _, err := Render(parse(t, "version: 1\nenvironments: { "+n+": {} }\npr: {}\n")); err == nil || !strings.Contains(err.Error(), "rename the environment") {
			t.Errorf("an environment named %s: %v", n, err)
		}
	}
}

// Names of automations come from the server like every other text.
func TestRenderAutomations(t *testing.T) {
	out, err := Render(&iac.Parsed{File: iac.File{Project: "shop", Automations: map[string]iac.AutomationSpec{"__proto__": {}, "a\u202e\u2028b": {}}}})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); !strings.Contains(s, `["__proto__"]: {`) || !strings.Contains(s, `"a\u{202e}\u{2028}b": {`) {
		t.Errorf("%s", s)
	}
}

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"a":                `"a"`,
		"\"\\\n\r\t":       `"\"\\\n\r\t"`,
		"\u2028\u202e\x00": `"\u{2028}\u{202e}\u{0}"`,
		"é😀":               `"é😀"`,
	} {
		if got := str(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	if got := comment("a */ b\n\u2028c \u202e*/"); strings.Contains(got, "*/") || strings.ContainsAny(got, "\n\u2028\u202e") {
		t.Errorf("%q", got)
	}
	if prop("__proto__") != `["__proto__"]` || prop("a-b") != `"a-b"` || prop("a") != "a" {
		t.Error("property names")
	}
}
