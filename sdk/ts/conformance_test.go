// The TypeScript SDK's example component, run by node as a real process
// component, must pass the component and egress conformance suites: the
// handshake, Connect serving, schema checks, health and restarts (D99).
package ts_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestExampleComponentPassesConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("starts node")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: install Node.js 22.18 or newer to test the TypeScript SDK")
	}
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Dir(file)
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "@bufbuild", "protobuf")); err != nil {
		t.Skip("sdk/ts has no dependencies installed: run `bun install` (or npm install) in sdk/ts")
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "gen", "kild", "component", "v1", "component_pb.js")); err != nil {
		t.Skip("sdk/ts/src/gen is missing: run `just gen`")
	}
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "egress",
		Definition: component.Definition{ID: "e/hello-ts", Mode: component.ModeProcess, Binary: node, Args: []string{filepath.Join(dir, "example", "hello.ts")}}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
