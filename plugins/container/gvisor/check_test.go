package gvisor

import (
	"os/exec"
	"testing"
	"time"
)

func checkSetup() *setup {
	return &setup{runsc: "/opt/g visor/runsc", stateDir: "/var/lib/kild/c-gvisor", logDir: "/var/lib/kild/c-gvisor/runsc-logs", check: "/var/lib/kild/c-gvisor/bin/kild-gvisor-check",
		flags: []string{"--debug-log=/var/lib/kild/c-gvisor/runsc-logs/", "--debug-command=boot", "--platform=kvm", "--overlay2=root:self", "--network=sandbox", "--directfs=false"},
		lines: 30, stepTimeout: 20 * time.Second, memMiB: 512, pids: 4096, mode: "full"}
}

// The script is only parsed here (sh -n), never run: running it needs root and runsc.
func TestCheckScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	s := checkSetup()
	s.flags = append(s.flags, "--it's=quoted")
	p := writeCheck(s, t.TempDir())
	if p == "" {
		t.Fatal("the script was not written")
	}
	if out, err := exec.Command(sh, "-n", p).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}
