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
