package gvisor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

func TestSchema(t *testing.T) {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(instanceSchema, &sc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"runsc", "platform", "overlay", "network", "containerdAddress", "filesListLimit", "debugLogs", "debugLogCommands", "debugLogKeep", "startLogLines",
		"bootCheck", "bootCheckTimeoutMs", "bootCheckCacheSeconds", "bootCheckMemoryMiB", "keepNetworkAddresses", "networkRestoreTimeoutMs"} {
		if sc.Properties[k] == nil {
			t.Errorf("schema lacks %s", k)
		}
	}
	for _, k := range dropped {
		if sc.Properties[k] != nil {
			t.Errorf("schema still has c/container's %s", k)
		}
	}
	if sc.Properties["namespace"]["default"] != "kild-gvisor" || sc.Properties["userNamespaces"]["default"] != false {
		t.Errorf("defaults: namespace %v, userNamespaces %v", sc.Properties["namespace"]["default"], sc.Properties["userNamespaces"]["default"])
	}
}

func TestPlatformAndFlags(t *testing.T) {
	if platform("auto") != "systrap" || platform("") != "systrap" || platform("kvm") != "kvm" || platform("ptrace") != "ptrace" {
		t.Error("platform resolution: auto must pick systrap; kvm only when chosen")
	}
	got := flags(Config{Platform: "auto", Overlay: "root:memory", Network: "none", RunscFlags: []string{"--debug", "not-a-flag", "--debug"}})
	want := []string{"--platform=systrap", "--overlay2=root:memory", "--network=none", "--debug"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("flags = %v, want %v", got, want)
	}
	s := wrapperScript("/opt/it's/runsc", want)
	if !strings.HasPrefix(s, "#!/bin/sh\n") || !strings.Contains(s, `exec '/opt/it'\''s/runsc' '--platform=systrap'`) || !strings.HasSuffix(s, ` "$@"`+"\n") {
		t.Errorf("wrapper:\n%s", s)
	}
}

// fakeRunsc builds testdata/fakerunsc, which logs its arguments.
func fakeRunsc(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a binary")
	}
	bin := filepath.Join(t.TempDir(), "runsc")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, "./testdata/fakerunsc").CombinedOutput(); err != nil {
		t.Fatalf("build fake runsc: %v\n%s", err, out)
	}
	return bin
}

func TestRuntimeWithFakeRunsc(t *testing.T) {
	bin := fakeRunsc(t)
	state := t.TempDir()
	log := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("FAKERUNSC_LOG", log)
	g := &gv{}
	raw, _ := json.Marshal(map[string]any{"runsc": bin, "platform": "systrap", "overlay": "root:self", "network": "sandbox", "versionTimeoutMs": 10000})
	wrapper, err := g.runtime(context.Background(), container.Config{}, raw, state)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "'--platform=systrap' '--overlay2=root:self' '--network=sandbox'") {
		t.Errorf("wrapper does not pass the flags:\n%s", data)
	}
	// runsc keeps its logs (D139): the flags come first, were tried on this runsc, and the start hooks know the directory.
	logs := filepath.Join(state, logDirName)
	if set := g.s.Load(); set == nil || set.logDir != logs || set.noLogs != "" || !strings.Contains(string(data), "'--debug-log="+logs+"/' '--debug-command="+defaultLogCommands+"' '--platform=systrap'") {
		t.Errorf("runsc's logs are not kept: %+v\n%s", set, data)
	}
	if st, err := os.Stat(logs); err != nil || !st.IsDir() {
		t.Errorf("log directory: %v", err)
	}
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "--debug-command="+defaultLogCommands+" --platform=systrap --overlay2=root:self --network=sandbox --version") {
		t.Errorf("runsc's flags were not checked with --version: %q", calls)
	}
	// Turned off: no flags, no reason to report.
	raw, _ = json.Marshal(map[string]any{"runsc": bin, "platform": "systrap", "debugLogs": false, "versionTimeoutMs": 10000})
	if wrapper, err = g.runtime(context.Background(), container.Config{}, raw, state); err != nil {
		t.Fatal(err)
	}
	if off, _ := os.ReadFile(wrapper); strings.Contains(string(off), "--debug-log") || g.s.Load().logDir != "" {
		t.Errorf("debugLogs off still passes the flags:\n%s", off)
	}
	raw, _ = json.Marshal(map[string]any{"runsc": bin, "platform": "systrap", "overlay": "root:self", "network": "sandbox", "versionTimeoutMs": 10000})
	if wrapper, err = g.runtime(context.Background(), container.Config{}, raw, state); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "linux" {
		return // the wrapper is a POSIX shell script
	}
	// What containerd's runc shim runs for a pause: the wrapper puts runsc's flags first.
	if out, err := exec.Command(wrapper, "--root", "/run/containerd/runc/kild-gvisor", "checkpoint", "--image-path", "/ckpt/x", "--leave-running", "k-sb1").CombinedOutput(); err != nil {
		t.Fatalf("wrapper: %v\n%s", err, out)
	}
	calls, _ = os.ReadFile(log)
	want := "--platform=systrap --overlay2=root:self --network=sandbox --root /run/containerd/runc/kild-gvisor checkpoint --image-path /ckpt/x --leave-running k-sb1"
	if !strings.Contains(string(calls), want) {
		t.Errorf("runsc got:\n%s\nwant a line:\n%s", calls, want)
	}
}

func TestRuntimeExplainsMissingRunsc(t *testing.T) {
	g := &gv{}
	_, err := g.runtime(context.Background(), container.Config{}, json.RawMessage(`{"runsc":"kild-no-such-runsc"}`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), hostreq.Runsc.Fix()) || !strings.Contains(err.Error(), "gvisor.dev/docs/user_guide/install") {
		t.Errorf("missing runsc: %v", err)
	}
}

func TestValidate(t *testing.T) {
	g := &gv{}
	_, _ = g.cfg.Set(json.RawMessage(`{"network":"sandbox"}`))
	foreign := containerv1.Architecture_ARCHITECTURE_ARM64
	if runtime.GOARCH == "arm64" {
		foreign = containerv1.Architecture_ARCHITECTURE_AMD64
	}
	d := &componentv1.Diagnostics{Errors: []*componentv1.FieldError{{Path: "/architecture", Message: "turn on emulation"}}}
	g.validate(&containerv1.WorkloadSpec{Architecture: foreign, Health: &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Path: "/", Port: 80}}}}, d)
	if len(d.Errors) != 1 || !strings.Contains(d.Errors[0].Message, "without emulation") {
		t.Errorf("errors = %v", d.Errors)
	}
	if len(d.Warnings) != 1 || d.Warnings[0].Path != "/health/http" {
		t.Errorf("warnings = %v", d.Warnings)
	}
	caps := &containerv1.Capabilities{PortForward: true, EmulatedArchitectures: []containerv1.Architecture{foreign}}
	g.capabilities(caps)
	if caps.Isolation != containerv1.Isolation_ISOLATION_SANDBOX || caps.PortForward || len(caps.EmulatedArchitectures) != 0 {
		t.Errorf("caps = %v", caps)
	}
}
