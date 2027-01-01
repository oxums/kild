package main

import (
	"strings"
	"testing"
)

func TestDevboxSSHHostBlock(t *testing.T) {
	got := sshHostBlock("kild-api-main", "kild.example.com", 2222, "sandbox_1", "/home/me/.config/kild/known_hosts")
	for _, want := range []string{"Host kild-api-main\n", "HostName kild.example.com\n", "Port 2222\n", "User sandbox_1\n", "StrictHostKeyChecking yes\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}
