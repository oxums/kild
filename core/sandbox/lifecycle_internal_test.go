package sandbox

import (
	"errors"
	"strings"
	"testing"
)

// TestNoBackendOnRiscv: nobody is told to install what does not exist for their processor.
func TestNoBackendOnRiscv(t *testing.T) {
	for arch, want := range map[string]string{"amd64": "Install runsc", "arm64": "Install runsc", "riscv64": "sandbox.backend agent:container"} {
		if got := noBackend(arch).Detail; !strings.Contains(got, want) || strings.Contains(got, "runsc") == (arch == "riscv64") {
			t.Errorf("%s: %s", arch, got)
		}
	}
}

// TestRestoreMismatch: runsc's raw restore validation error becomes what, why and the fix.
func TestRestoreMismatch(t *testing.T) {
	raw := `it stopped while starting (exit code 0): restore spec validation failed: "Args" does not match: checkpoint ["/bin/sh" "-c" "sleep"], restore ["zsh"]`
	got := failMessage(errors.New(raw), 0)
	for _, want := range []string{`Args: saved ["/bin/sh" "-c" "sleep"], now ["zsh"]`, "identical sandbox", "sandbox.command"} {
		if !strings.Contains(got, want) {
			t.Fatalf("message %q lacks %q", got, want)
		}
	}
	if _, ok := restoreMismatch("some other failure"); ok {
		t.Fatal("an unrelated error was taken for a mismatch")
	}
}
