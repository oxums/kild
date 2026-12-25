package conformance_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/test/conformance"
)

// TestFakesAsProcesses builds every fake as a real binary and runs it through
// the process-mode handshake, socket and token. c/fake runs its whole suite;
// the others run the component suite and their restart scenario (their full
// suites run in-process next to each fake, in plugins/<kind>/fake).
func TestFakesAsProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds binaries")
	}
	fakes := []struct {
		kind, id, cmd, filter string
		config                json.RawMessage
	}{
		{"container", "c/fake", "plugins/container/fake/cmd/c-fake", "", json.RawMessage(`{"pullSeconds":0.05,"startSeconds":0.05,"stopSeconds":0.05,"healthSeconds":0.05,"tickMillis":20}`)},
		{"network", "net/fake", "plugins/network/fake/cmd/net-fake", "^component/|restart", nil},
		{"ingress", "n/fake", "plugins/ingress/fake/cmd/n-fake", "^component/|restart", nil},
		{"egress", "e/fake", "plugins/egress/fake/cmd/e-fake", "^component/|restart", nil},
		{"telemetry", "o/fake", "plugins/telemetry/fake/cmd/o-fake", "^component/|restart", nil},
		{"builder", "b/fake", "plugins/builder/fake/cmd/b-fake", "^component/|restart", nil},
		{"buildcache", "bc/fake", "plugins/buildcache/fake/cmd/bc-fake", "^component/|restart", nil},
		{"source", "g/fake", "plugins/source/fake/cmd/g-fake", "^component/|restart", nil},
		{"volume", "v/fake", "plugins/volume/fake/cmd/v-fake", "", nil},
		{"storage", "s/fake", "plugins/storage/fake/cmd/s-fake", "", nil},
		{"function", "f/fake", "plugins/function/fake/cmd/f-fake", "", nil},
		{"dns", "dns/fake", "plugins/dns/fake/cmd/dns-fake", "^component/|restart", nil},
		{"chat", "chat/fake", "plugins/chat/fake/cmd/chat-fake", "^component/|restart", nil},
		{"queue", "q/fake", "plugins/queue/fake/cmd/q-fake", "^component/|restart", nil},
		{"kv", "kv/fake", "plugins/kv/fake/cmd/kv-fake", "^component/|restart", nil},
	}
	dir := t.TempDir()
	for _, f := range fakes {
		t.Run(f.kind, func(t *testing.T) {
			t.Parallel()
			bin := filepath.Join(dir, filepath.Base(f.cmd))
			if runtime.GOOS == "windows" {
				bin += ".exe"
			}
			out, err := exec.Command("go", "build", "-o", bin, "github.com/lu2000luk/kild/"+f.cmd).CombinedOutput()
			if err != nil {
				t.Fatalf("build: %v\n%s", err, out)
			}
			results, err := conformance.Run(context.Background(), conformance.Options{Kind: f.kind, Filter: f.filter,
				Definition: component.Definition{ID: f.id, Mode: component.ModeProcess, Binary: bin}, Config: f.config})
			if err != nil {
				t.Fatal(err)
			}
			conformance.Report(t, results)
		})
	}
}

// TestComponent runs the suite of a component that is built already: `kild conformance`, without the time
// it takes to compile kild (scripts/test-kubernetes.sh).
func TestComponent(t *testing.T) {
	bin := os.Getenv("KILD_TEST_COMPONENT")
	if bin == "" {
		t.Skip("needs a component: KILD_TEST_COMPONENT is its program, _KIND its kind, _CONFIG a file with its settings")
	}
	config, err := os.ReadFile(os.Getenv("KILD_TEST_COMPONENT_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	def := component.Definition{Mode: component.ModeProcess, Binary: bin}
	info, err := conformance.Discover(t.Context(), def, nil)
	if err != nil {
		t.Fatal(err)
	}
	def.ID = info.ID
	results, err := conformance.Run(t.Context(), conformance.Options{Kind: os.Getenv("KILD_TEST_COMPONENT_KIND"), Definition: def, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
