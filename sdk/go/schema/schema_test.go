package schema

import (
	"encoding/json"
	"strings"
	"testing"
)

const good = `{
  "type": "object",
  "required": ["region"],
  "properties": {
    "region": {"type": "string", "default": "eu", "x-options": {"rpc": "regions", "dependsOn": ["token"]}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "x-action": "test"},
    "port": {"type": "integer", "default": 8080, "minimum": 1, "maximum": 65535, "x-ui": {"group": "Network", "order": 2}},
    "auth": {"type": "object", "properties": {"user": {"type": "string", "default": "admin"}, "pass": {"type": "string", "writeOnly": true, "x-secret": true}}},
    "mode": {"oneOf": [
      {"type": "object", "properties": {"kind": {"const": "a"}, "x": {"type": "string"}}},
      {"type": "object", "properties": {"kind": {"const": "b"}, "y": {"type": "number"}}}
    ]}
  }
}`

func TestLintAcceptsRenderable(t *testing.T) {
	if issues := Lint([]byte(good), DefaultLimits); len(issues) > 0 {
		t.Fatalf("issues: %v", issues)
	}
}

func TestLintRejects(t *testing.T) {
	cases := map[string]string{
		"if/then":        `{"type":"object","properties":{"a":{"type":"string","if":{"const":"x"},"then":{"minLength":2}}}}`,
		"deep oneOf":     `{"type":"object","properties":{"m":{"oneOf":[{"type":"object","properties":{"k":{"const":"a"},"n":{"oneOf":[{"type":"object","properties":{"k":{"const":"x"}}},{"type":"object","properties":{"k":{"const":"y"}}}]}}},{"type":"object","properties":{"k":{"const":"b"}}}]}}}`,
		"no discrim":     `{"type":"object","properties":{"m":{"oneOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"b":{"type":"string"}}}]}}}`,
		"anyOf":          `{"type":"object","properties":{"a":{"anyOf":[{"type":"string"},{"type":"number"}]}}}`,
		"secret no wo":   `{"type":"object","properties":{"a":{"type":"string","x-secret":true}}}`,
		"secret in list": `{"type":"object","properties":{"l":{"type":"array","items":{"type":"object","properties":{"p":{"type":"string","writeOnly":true,"x-secret":true}}}}}}`,
		"bad widget":     `{"type":"object","properties":{"a":{"type":"string","x-ui":{"widget":"carousel"}}}}`,
		"typo hint":      `{"type":"object","properties":{"a":{"type":"string","x-uii":{}}}}`,
		"map":            `{"type":"object","additionalProperties":{"type":"string"}}`,
		"root array":     `{"type":"array","items":{"type":"string"}}`,
		"type list":      `{"type":"object","properties":{"a":{"type":["string","null"]}}}`,
		"bad dependsOn":  `{"type":"object","properties":{"a":{"type":"string","x-options":{"rpc":"r","dependsOn":["nope"]}}}}`,
		"too deep":       `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"object","properties":{"c":{"type":"object","properties":{"d":{"type":"object","properties":{"e":{"type":"object"}}}}}}}}}}}`,
	}
	for name, raw := range cases {
		if issues := Lint([]byte(raw), DefaultLimits); len(issues) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidateByPointer(t *testing.T) {
	s, err := Compile([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	errs := s.Validate([]byte(`{"region":"eu","port":70000,"auth":{"user":5}}`))
	paths := []string{}
	for _, e := range errs {
		paths = append(paths, e.Path)
	}
	got := strings.Join(paths, ",")
	if !strings.Contains(got, "/port") || !strings.Contains(got, "/auth/user") {
		t.Errorf("paths %v (errors %v)", paths, errs)
	}
	if errs := s.Validate([]byte(`{"region":"eu"}`)); len(errs) != 0 {
		t.Errorf("valid config rejected: %v", errs)
	}
	if errs := s.Validate([]byte(`{}`)); len(errs) == 0 || errs[0].Code != "required" {
		t.Errorf("missing required: %v", errs)
	}
}

func TestDefaultsSkipSecrets(t *testing.T) {
	s, _ := Compile([]byte(good))
	d := s.Defaults()
	b, _ := json.Marshal(d)
	if string(b) != `{"auth":{"user":"admin"},"port":8080,"region":"eu"}` {
		t.Errorf("defaults %s", b)
	}
}

func TestRedactAndMergeSecrets(t *testing.T) {
	s, _ := Compile([]byte(good))
	stored := []byte(`{"region":"eu","token":"t0k","auth":{"user":"u","pass":"p4ss"}}`)
	red, set, err := s.Redact(stored)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(red), "t0k") || strings.Contains(string(red), "p4ss") || len(set) != 2 {
		t.Errorf("redacted %s set %v", red, set)
	}
	merged, err := s.MergeSecrets(stored, []byte(`{"region":"us","auth":{"user":"u","pass":null}}`))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(merged, &m)
	if m["token"] != "t0k" || m["region"] != "us" || m["auth"].(map[string]any)["pass"] != nil {
		t.Errorf("merged %s: token kept, pass cleared by null", merged)
	}
}

// Limits read as they are written: the validator itself says 65,535 and 2e+06.
func TestLimitsAreWrittenPlainly(t *testing.T) {
	s, err := Compile([]byte(`{"type":"object","properties":{"n":{"type":"number","maximum":2000000},"s":{"type":"string","maxLength":1500}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for cfg, want := range map[string]string{
		`{"n":2000000.5}`: "maximum: got 2000000.5, want 2000000",
		`{"s":"` + strings.Repeat("x", 1501) + `"}`: "maxLength: got 1501, want 1500",
	} {
		if got := s.Validate([]byte(cfg)); len(got) != 1 || got[0].Message != want {
			t.Errorf("got %v, want %s", got, want)
		}
	}
}
