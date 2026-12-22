package wasm_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/wasm"
	"github.com/lu2000luk/kild/test/conformance"
)

// realBinary is KILD_F_WASM, or what cargo built in tools/f-wasm.
func realBinary() string {
	if p := os.Getenv("KILD_F_WASM"); p != "" {
		return p
	}
	for _, build := range []string{"release", "debug"} {
		p := filepath.Join("..", "..", "..", "tools", "f-wasm", "target", build, "f-wasm")
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// TestConformance runs the function suite on the real runner with the starter
// component, which answers with the variable VERSION.
func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("starts the runner")
	}
	bin := realBinary()
	if bin == "" {
		t.Skip("f-wasm is not built: run cargo build in tools/f-wasm, or name one in KILD_F_WASM")
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	starter, err := os.ReadFile("../../../tools/f-wasm/tests/guests/starter.wasm")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(starter)
	config := map[string]any{"binary": abs}
	if mode := os.Getenv("KILD_F_WASM_GVISOR"); mode != "" { // CI runs the suite a second time with on
		config["gvisor"] = mode
	}
	cfg, _ := json.Marshal(config)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "function", Config: cfg, Definition: component.Definition{ID: wasm.ID, Mode: component.ModeInProc, Factory: wasm.New},
		FunctionArtifact: starter,
		FunctionManifest: func(m *functionv1.Manifest) {
			m.Files, m.Entry, m.Preset, m.Image = nil, "", "", ""
			m.Env["VERSION"] = m.Version
			m.Artifact = &functionv1.Artifact{Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: uint64(len(starter)), MediaType: "application/wasm"}
		}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
