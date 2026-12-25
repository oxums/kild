package workerd

import (
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
)

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{`plain`: `"plain"`, `a"b`: `"a\"b"`, `c:\x`: `"c:\\x"`, "l1\nl2": `"l1\nl2"`, "\x01": `"\x01"`} {
		if got := quote(in); got != want {
			t.Errorf("quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestConfig(t *testing.T) {
	cfg := &isolate.Config{EgressDefault: []string{"*"}, CompatibilityFlags: []string{"nodejs_compat"}}
	m := &functionv1.Manifest{FunctionId: "res_1"}
	out := Config(cfg, m, 4200, map[string]string{"B": "two", "A": `"quoted"`})
	for _, want := range []string{`address = "127.0.0.1:4200"`, `esModule = embed "worker.js"`, `compatibilityDate = "2025-09-01"`,
		`compatibilityFlags = ["nodejs_compat"]`, `(name = "A", text = "\"quoted\""), (name = "B", text = "two")`, `allow = ["public"], deny = ["168.63.129.16/32"]`, `globalOutbound = "internet"`} {
		if !strings.Contains(out, want) {
			t.Errorf("config.capnp lacks %s:\n%s", want, out)
		}
	}
	m.Permissions = &functionv1.Permissions{Net: []string{"api.example.com"}}
	if out := Config(cfg, m, 4200, nil); !strings.Contains(out, "allow = []") {
		t.Errorf("a host list must fail closed on workerd (it filters by address):\n%s", out)
	}
}

func TestConfigDeclaresBinaryModules(t *testing.T) {
	m := &functionv1.Manifest{FunctionId: "res_1", Files: []*functionv1.File{
		{Path: "index.ts", Content: []byte("export default {}")},
		{Path: "pkg/add.wasm", Content: []byte{0, 'a', 's', 'm'}},
		{Path: "data.bin", Content: []byte{1, 2}},
	}}
	out := Config(&isolate.Config{}, m, 4200, nil)
	for _, want := range []string{`(name = "pkg/add.wasm", wasm = embed "pkg/add.wasm")`, `(name = "data.bin", data = embed "data.bin")`} {
		if !strings.Contains(out, want) {
			t.Errorf("config.capnp lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"index.ts"`) {
		t.Errorf("code files are bundled, not modules:\n%s", out)
	}
}

func TestConfigTelemetry(t *testing.T) {
	m := &functionv1.Manifest{FunctionId: "res_1"}
	out := Config(&isolate.Config{}, m, 4200, map[string]string{"KILD_TELEMETRY": `{"traces":true}`, "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"})
	for _, want := range []string{`compatibilityFlags = ["nodejs_als"]`, `(name = "kild-otlp", external = (address = "127.0.0.1:4318", http = ()))`, `(name = "KILD_OTLP", service = "kild-otlp")`} {
		if !strings.Contains(out, want) {
			t.Errorf("config.capnp lacks %s:\n%s", want, out)
		}
	}
	if out := Config(&isolate.Config{}, m, 4200, map[string]string{"KILD_TELEMETRY": `{"logs":true}`, "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"}); strings.Contains(out, "KILD_OTLP") {
		t.Errorf("logs only need no exporter:\n%s", out)
	}
}
