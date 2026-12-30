package gvisor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gVisor passes a GPU on only for the drivers it lists, and no flag opens a way around Kild's choice.
func TestGPUSupport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the made-up runsc is a shell script")
	}
	dir := t.TempDir()
	for name, script := range map[string]string{
		"new":   `case "$1" in --version) echo "runsc version release-20261229.0"; echo "spec: 1.2.0";; nvproxy) printf '550.90.07\n580.95.05\n580.126.09\n';; esac`,
		"old":   `echo "runsc version release-20261109.0"`,
		"own":   `echo "runsc version VERSION_MISSING"`,
		"plain": `case "$1" in --version) echo "runsc version release-20261229.0";; *) echo "nvproxy is not linked into this binary" >&2; exit 1;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil { //nolint:gosec // a program for this test
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		runsc, driver string
		flags         []string
		want          string
	}{
		{"new", "580.95.05", nil, "Release 20261229.0 knows the driver 580.95.05"},
		{"new", "", nil, "Release 20261229.0"},
		{"new", "580.99.01", nil, "It knows 580.95.05, 580.126.09"},
		{"new", "999.1", nil, "It knows 550.90.07, 580.95.05, 580.126.09"},
		{"old", "580.95.05", nil, "from release 20261116.0 on, and this one is 20261109.0"},
		{"own", "580.95.05", nil, "does not say which release"},
		{"plain", "580.95.05", nil, "built without support for GPUs"},
		{"none", "580.95.05", nil, "not installed"},
		{"new", "580.95.05", []string{"--debug", "--ignore-cgroups=false", "--device-cgroup=enforce"}, "knows the driver"},
		{"new", "580.95.05", []string{"--device-cgroup=best-effort"}, "breaks out of its sandbox"},
		{"new", "580.95.05", []string{"--nvproxy-docker"}, "lets an image ask for every GPU"},
		{"new", "580.95.05", []string{"--ignore-cgroups=true"}, "Take it out of More runsc flags"},
	} {
		raw, _ := json.Marshal(map[string]any{"runsc": filepath.Join(dir, c.runsc), "runscFlags": c.flags})
		got, err := gpuSupport(t.Context(), raw, c.driver)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: it says %q, without %q", fmt.Sprint(c.runsc, " ", c.driver, " ", c.flags), got, c.want)
		}
	}
}
