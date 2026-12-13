package iac

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// fakeSecrets seals reversibly, bound to owner and name like the real sealer.
type fakeSecrets struct{ sealed int }

func (f *fakeSecrets) Seal(owner, name, plain string) (string, error) {
	f.sealed++
	return "k1." + owner + "|" + name + "|" + plain, nil
}

func (f *fakeSecrets) Open(owner, name, sealed string) (string, error) {
	p := "k1." + owner + "|" + name + "|"
	if !strings.HasPrefix(sealed, p) {
		return "", errors.New("wrong binding")
	}
	return strings.TrimPrefix(sealed, p), nil
}

func mustParse(t *testing.T, src string) *Parsed {
	t.Helper()
	p, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func body(t *testing.T, p *Parsed, env string) *Body {
	t.Helper()
	b, err := p.Body(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// plan builds env against live and fails on problems.
func plan(t *testing.T, b *Body, live *domain.Document, o Options) EnvPlan {
	t.Helper()
	ep, ps := PlanEnv("production", "env_1", 3, live, b, o)
	if len(ps) > 0 {
		t.Fatalf("problems: %+v", ps)
	}
	return ep
}

const webDB = `
version: 1
resources:
  web:
    kind: service
    name: Web
    variables:
      DATABASE_URL: ${{ db.DATABASE_URL }}
      TOKEN: { secret: true, fromEnv: TOKEN }
    volumes: [{ volume: data, mountPath: /data }]
  db: { kind: database, name: Postgres, spec: { source: { image: "postgres:17" } } }
  data: { kind: volume, name: Data, volumeGroup: disk }
volumeGroups:
  disk: { name: Disk, maxBytes: 1000 }
environments:
  production: {}
`

func TestKeysMapToLiveIDs(t *testing.T) {
	p := mustParse(t, webDB)
	sec := &fakeSecrets{}
	o := Options{Secrets: sec, Env: map[string]string{"TOKEN": "t0"}}
	first := plan(t, body(t, p, "production"), nil, o)
	if first.Add != 3 || first.Change != 0 || first.Destroy != 0 {
		t.Fatalf("first plan %+v", first)
	}
	live := first.Document
	webID := ""
	for id, r := range live.Resources {
		if r.Name == "Web" {
			webID = id
			if r.Volumes[0].Volume == "" || live.Resources[r.Volumes[0].Volume].Kind != domain.KindVolume {
				t.Fatalf("volume key not mapped to an id: %+v", r.Volumes)
			}
			if r.Hostname != "" {
				t.Fatalf("web's hostname derives from its name, so it stays automatic, got %q", r.Hostname)
			}
		}
		if r.Name == "Postgres" && r.Hostname != "db" {
			t.Fatalf("db's key differs from its name, so the hostname is explicit, got %q", r.Hostname)
		}
	}
	// Planning again against the result: same ids, nothing to do.
	again := plan(t, body(t, p, "production"), live, o)
	if again.Changed() {
		t.Fatalf("second plan not empty: %+v", again)
	}
	if again.Document.Resources[webID] == nil {
		t.Fatal("web got a new id on the second plan")
	}
	// A kind change is a replacement: removed and added under the same key.
	p2 := mustParse(t, strings.Replace(webDB, "kind: database", "kind: service", 1))
	rep := plan(t, body(t, p2, "production"), live, o)
	if rep.Add != 1 || rep.Destroy != 1 || !rep.Destructive {
		t.Fatalf("kind change: %+v", rep.Resources)
	}
}

func TestMergePatchOverrides(t *testing.T) {
	p := mustParse(t, `
version: 1
resources:
  web: { kind: service, spec: { config: { replicas: 2, cpuLimit: 1 } }, variables: { A: "1", B: "2" } }
  extra: { kind: service }
environments:
  production: {}
  staging:
    resources:
      web: { spec: { config: { replicas: 1 } }, variables: { B: null, C: "3" } }
      extra: null
`)
	prod, stg := body(t, p, "production"), body(t, p, "staging")
	if len(prod.Resources) != 2 || len(stg.Resources) != 1 {
		t.Fatalf("resources prod %d staging %d", len(prod.Resources), len(stg.Resources))
	}
	w := stg.Resources["web"]
	cfg := w.Spec["config"].(map[string]any)
	if cfg["replicas"] != json.Number("1") || cfg["cpuLimit"] != json.Number("1") {
		t.Fatalf("config not merged: %v", cfg)
	}
	if _, ok := w.Variables["B"]; ok || w.Variables["A"].Value != "1" || w.Variables["C"].Value != "3" {
		t.Fatalf("variables not merged: %v", w.Variables)
	}
	if w.Name != "" { // defaults to the key at build time
		t.Fatalf("name %q", w.Name)
	}
	ep := plan(t, stg, nil, Options{})
	for _, r := range ep.Document.Resources {
		if r.Name != "web" {
			t.Fatalf("name default: %q", r.Name)
		}
	}
}

func TestSecretPlaceholders(t *testing.T) {
	sec := &fakeSecrets{}
	src := func(v string) *Body {
		return body(t, mustParse(t, "version: 1\nresources:\n  web:\n    kind: service\n    variables:\n      K: "+v+"\nenvironments: { production: {} }\n"), "production")
	}
	// Missing: no stored value, no fromEnv.
	if _, ps := PlanEnv("production", "", 0, nil, src("{ secret: true }"), Options{Secrets: sec}); len(ps) != 1 || !strings.Contains(ps[0].Fix, "fromEnv") || ps[0].Path != "/resources/web/variables/K" {
		t.Fatalf("missing secret: %+v", ps)
	}
	// fromEnv not set and nothing stored.
	if _, ps := PlanEnv("production", "", 0, nil, src("{ secret: true, fromEnv: K }"), Options{Secrets: sec}); len(ps) != 1 || !strings.Contains(ps[0].Fix, "export K=") {
		t.Fatalf("missing env: %+v", ps)
	}
	// A plain value on a secret is refused (never in the file).
	if _, ps := PlanEnv("production", "", 0, nil, src(`{ secret: true, value: hunter2 }`), Options{Secrets: sec}); len(ps) != 1 {
		t.Fatalf("plaintext secret: %+v", ps)
	}
	// A generator on a plain variable would change every apply.
	if _, ps := PlanEnv("production", "", 0, nil, src(`"${{ secret(8) }}"`), Options{Secrets: sec}); len(ps) != 1 || !strings.Contains(ps[0].Fix, "secret: true") {
		t.Fatalf("generator on plain: %+v", ps)
	}
	// fromEnv seals a new value.
	ep := plan(t, src("{ secret: true, fromEnv: K }"), nil, Options{Secrets: sec, Env: map[string]string{"K": "v1"}})
	live := ep.Document
	var id string
	for i := range live.Resources {
		id = i
	}
	if v := live.Resources[id].Variables["K"]; !v.Sealed || v.Value != "k1."+id+"|K|v1" {
		t.Fatalf("sealed %+v", v)
	}
	// Keep: the placeholder keeps the stored value; so does the same fromEnv value.
	for _, o := range []Options{{Secrets: sec}, {Secrets: sec, Env: map[string]string{"K": "v1"}}} {
		v := "{ secret: true }"
		if o.Env != nil {
			v = "{ secret: true, fromEnv: K }"
		}
		if ep := plan(t, src(v), live, o); ep.Changed() {
			t.Fatalf("kept secret shows a change: %+v", ep.Resources)
		}
	}
	// fromEnv not set but stored: kept, with a warning.
	if ep := plan(t, src("{ secret: true, fromEnv: K }"), live, Options{Secrets: sec}); ep.Changed() || len(ep.Warnings) != 1 {
		t.Fatalf("unset fromEnv with stored value: %+v %v", ep.Resources, ep.Warnings)
	}
	// A new value is a change, shown without the value.
	ep = plan(t, src("{ secret: true, fromEnv: K }"), live, Options{Secrets: sec, Env: map[string]string{"K": "v2"}})
	if ep.Change != 1 || len(ep.Resources[0].Fields) != 1 {
		t.Fatalf("new secret value: %+v", ep.Resources)
	}
	f := ep.Resources[0].Fields[0]
	if f.Path != "/variables/K" || f.Before != "«secret»" || f.After != "«new value from $K»" {
		t.Fatalf("secret change field %+v", f)
	}
	raw, _ := json.Marshal(ep)
	if bytes.Contains(raw, []byte("v2")) || bytes.Contains(raw, []byte("v1")) {
		t.Fatalf("a plan leaked a secret: %s", raw)
	}
	// Generators: generated once, then kept.
	gen := plan(t, src(`{ secret: true, value: "${{ secret(12) }}" }`), nil, Options{Secrets: sec})
	if gen.Add != 1 {
		t.Fatalf("gen %+v", gen)
	}
	if again := plan(t, src(`{ secret: true, value: "${{ secret(12) }}" }`), gen.Document, Options{Secrets: sec}); again.Changed() {
		t.Fatalf("generator regenerated: %+v", again.Resources)
	}
}

func TestDestructiveDetection(t *testing.T) {
	p := mustParse(t, webDB)
	o := Options{Secrets: &fakeSecrets{}, Env: map[string]string{"TOKEN": "x"}}
	live := plan(t, body(t, p, "production"), nil, o).Document
	p2 := mustParse(t, strings.Replace(webDB, "  production: {}", "  production:\n    resources:\n      db: null", 1))
	ep := plan(t, body(t, p2, "production"), live, o)
	if !ep.Destructive || ep.Destroy != 1 || ep.Resources[0].Key != "db" || ep.Resources[0].Change != domain.ResourceRemoved {
		t.Fatalf("destroy: %+v", ep.Resources)
	}
	plan1 := NewPlan("prj_1", []EnvPlan{ep}, nil)
	if !plan1.Destructive || plan1.Destroy != 1 || !plan1.Changes {
		t.Fatalf("plan totals %+v", plan1)
	}
}

func TestPlanHashTracksHeadAndFile(t *testing.T) {
	p := mustParse(t, webDB)
	o := Options{Secrets: &fakeSecrets{}, Env: map[string]string{"TOKEN": "x"}}
	a, _ := PlanEnv("production", "env_1", 3, nil, body(t, p, "production"), o)
	b, _ := PlanEnv("production", "env_1", 3, nil, body(t, p, "production"), o)
	c, _ := PlanEnv("production", "env_1", 4, nil, body(t, p, "production"), o)
	ha, hb, hc := NewPlan("p", []EnvPlan{a}, nil).Hash, NewPlan("p", []EnvPlan{b}, nil).Hash, NewPlan("p", []EnvPlan{c}, nil).Hash
	if ha != hb {
		t.Fatal("the same plan hashed differently (new ids must not count)")
	}
	if ha == hc {
		t.Fatal("a moved head must change the hash (stale plan)")
	}
	d, _ := PlanEnv("production", "env_1", 3, nil, body(t, mustParse(t, strings.Replace(webDB, "name: Web", "name: Website", 1)), "production"), o)
	if NewPlan("p", []EnvPlan{d}, nil).Hash == ha {
		t.Fatal("a different file must change the hash")
	}
}

func TestValidationErrorsHaveLines(t *testing.T) {
	cases := []struct {
		src, want string
		line      int
	}{
		{"version: 1\nresources:\n  web:\n    kind: service\n    nmae: Web\nenvironments: { production: {} }\n", "Unknown field", 5},
		{"version: 1\nresources:\n  web:\n    kind: spaceship\nenvironments: { production: {} }\n", "spaceship", 4},
		{"version: 2\nenvironments: { production: {} }\n", "version", 1},
		{"version: 1\nresources:\n  web:\n  kind: service\n", "", 0},
		{"version: 1\nresources:\n  Web_App: { kind: service }\nenvironments: { production: {} }\n", "", 3},
		{"version: 1\nresources:\n\tweb: {}\n", "YAML", 3},
	}
	for _, c := range cases {
		_, err := Parse([]byte(c.src))
		var ie *Error
		if !errors.As(err, &ie) {
			t.Fatalf("%q: want problems, got %v", c.src, err)
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v does not mention %q", c.src, err, c.want)
		}
		if c.line > 0 && ie.Problems[0].Line != c.line {
			t.Errorf("%q: line %d, want %d (%v)", c.src, ie.Problems[0].Line, c.line, err)
		}
	}
	// Build problems are located through the environment override first.
	p := mustParse(t, "version: 1\nresources:\n  web: { kind: service }\nenvironments:\n  production:\n    resources:\n      web:\n        volumes: [{ volume: nope, mountPath: /d }]\n")
	_, ps := PlanEnv("production", "", 0, nil, body(t, p, "production"), Options{})
	err := p.Locate("production", ps)
	var ie *Error
	if !errors.As(err, &ie) || ie.Problems[0].Line != 8 || !strings.Contains(ie.Problems[0].Message, "nope") {
		t.Fatalf("located build problem: %v", err)
	}
}

func TestPullDeterministicAndRoundTrips(t *testing.T) {
	p := mustParse(t, webDB+"  staging:\n    resources:\n      web: { variables: { EXTRA: \"1\" } }\n      db: null\n")
	o := Options{Secrets: &fakeSecrets{}, Env: map[string]string{"TOKEN": "x"}}
	live := map[string]*domain.Document{}
	for _, env := range p.Environments() {
		live[env] = plan(t, body(t, p, env), nil, o).Document
	}
	pull := func() []byte {
		bodies := map[string]*Body{}
		for env, doc := range live {
			bodies[env] = Export(doc)
		}
		f, base := PullFile("demo", bodies, "production", nil)
		if base != "production" {
			t.Fatalf("base %q", base)
		}
		return Render(f, "http://kild.test"+SchemaPath, false)
	}
	a, b := pull(), pull()
	if !bytes.Equal(a, b) {
		t.Fatalf("pull is not deterministic:\n%s\n---\n%s", a, b)
	}
	if !bytes.HasPrefix(a, []byte("# yaml-language-server: $schema=http://kild.test/v1/schemas/project-file.json\n")) {
		t.Fatalf("no schema comment:\n%s", a)
	}
	if bytes.Contains(a, []byte("k1.")) || bytes.Contains(a, []byte("res_")) || bytes.Contains(a, []byte("vgr_")) {
		t.Fatalf("pull leaked ciphertext or ids:\n%s", a)
	}
	back := mustParse(t, string(a))
	for env, doc := range live {
		if ep := plan(t, body(t, back, env), doc, Options{Secrets: o.Secrets}); ep.Changed() {
			t.Fatalf("%s: plan after pull is not empty: %+v\n%s", env, ep.Resources, a)
		}
	}
	js := Render(func() *File {
		bodies := map[string]*Body{"production": Export(live["production"])}
		f, _ := PullFile("demo", bodies, "production", nil)
		return f
	}(), "http://kild.test"+SchemaPath, true)
	if _, err := Parse(js); err != nil {
		t.Fatalf("JSON pull does not parse: %v\n%s", err, js)
	}
}

// TestExamplesValid checks every example against the schema and Build.
func TestExamplesValid(t *testing.T) {
	files, _ := filepath.Glob("../../examples/*/.kild/project.yaml")
	if len(files) < 4 {
		t.Fatalf("examples: %v", files)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Parse(src)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		env := map[string]string{}
		for _, n := range p.FromEnvNames() {
			env[n] = "x"
		}
		for _, e := range p.Environments() {
			b := body(t, p, e)
			if _, ps := PlanEnv(e, "", 0, nil, b, Options{Secrets: &fakeSecrets{}, Env: env}); len(ps) > 0 {
				t.Fatalf("%s %s: %v", f, e, p.Locate(e, ps))
			}
		}
		if p.HasPR() {
			if _, _, _, ps := Build(body(t, p, PREnv), nil, Options{Lenient: true}); len(ps) > 0 {
				t.Fatalf("%s pr: %v", f, ps)
			}
		}
	}
}
