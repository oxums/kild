package deno

import (
	"slices"
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
)

func TestFlags(t *testing.T) {
	cfg := &isolate.Config{EgressDefault: []string{"*"}, DenyNet: []string{"localhost", "169.254.169.254"}}
	m := &functionv1.Manifest{Permissions: &functionv1.Permissions{Env: []string{"HOME"}, Read: []string{"/tmp"}}, Limits: &functionv1.Limits{MemoryBytes: 256 << 20}}
	got := Flags(cfg, m, []string{"API_KEY", "API_KEY"}, 4100)
	want := []string{"--allow-env=API_KEY,KILD_TRIGGER_TOKEN,HOME", "--allow-net", "--deny-net=localhost,169.254.169.254,168.63.129.16", "--allow-read=/tmp", "--v8-flags=--max-old-space-size=256"}
	if !slices.Equal(got, want) {
		t.Fatalf("flags %v, want %v", got, want)
	}
	m.Permissions.Net = []string{"api.example.com"}
	got = Flags(cfg, m, nil, 4100)
	if !slices.Contains(got, "--allow-net=api.example.com,127.0.0.1:4100") {
		t.Fatalf("flags %v: a host list must also allow the function's own port, so deno serve can listen", got)
	}
	for _, f := range got {
		if f == "--allow-all" || f == "-A" || strings.HasPrefix(f, "--allow-run") || strings.HasPrefix(f, "--allow-ffi") {
			t.Errorf("flag %s grants more than the function asked for", f)
		}
	}
}

func TestCheckRefusesWorkerOnlyImports(t *testing.T) {
	errs, _ := check(nil, nil, &isolate.Bundle{External: []string{"cloudflare:sockets"}})
	if len(errs) == 0 {
		t.Fatal("a cloudflare: import passed on Deno")
	}
}

func TestOtelEnv(t *testing.T) {
	e := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318", "OTEL_DENO_METRICS": "true"}
	otel(e, isolate.Signals{Traces: true})
	if e["OTEL_DENO"] != "true" || e["OTEL_DENO_CONSOLE"] != "ignore" || e["OTEL_DENO_TRACING"] != "true" || e["OTEL_DENO_METRICS"] != "true" {
		t.Errorf("env %v: Deno's exporter on, console left to the log tags, the function's own choices kept", e)
	}
	e = map[string]string{}
	otel(e, isolate.Signals{Traces: true})
	if len(e) != 0 {
		t.Errorf("no receiver, no exporter: %v", e)
	}
}
