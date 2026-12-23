package main

import (
	"errors"
	"strings"
	"testing"
)

func TestDevboxParseRepoRef(t *testing.T) {
	for in, want := range map[string][2]string{
		"acme/api":                               {"acme/api", ""},
		"acme/api@main":                          {"acme/api", "main"},
		"acme/api@feature/x":                     {"acme/api", "feature/x"},
		" https://github.com/acme/api.git ":      {"acme/api", ""},
		"https://github.com/acme/api/":           {"acme/api", ""},
		"git@github.com:acme/api.git":            {"acme/api", ""},
		"git@github.com:acme/api.git@release-1":  {"acme/api", "release-1"},
		"https://gitlab.example.com/acme/web@v2": {"acme/web", "v2"},
	} {
		repo, branch, err := parseRepoRef(in)
		if err != nil || repo != want[0] || branch != want[1] {
			t.Errorf("parseRepoRef(%q) = %q, %q, %v; want %q, %q", in, repo, branch, err, want[0], want[1])
		}
	}
	for _, in := range []string{"", "api", "acme/", "/api", "a/b/c", "acme/my api"} {
		if _, _, err := parseRepoRef(in); err == nil {
			t.Errorf("parseRepoRef(%q) took it, want an error", in)
		}
	}
}

func TestDevboxState(t *testing.T) {
	if got := devboxState("setup_failed"); got != "setup failed" {
		t.Errorf("devboxState = %q", got)
	}
	for _, s := range []string{"running", "stopped", "setup_failed", "failed"} {
		if !devboxSettled(s) {
			t.Errorf("%s should end the wait", s)
		}
	}
	for _, s := range []string{"creating", "setting_up", "starting", "stopping"} {
		if devboxSettled(s) {
			t.Errorf("%s should keep the wait going", s)
		}
		if devboxGlyph(s) != gActive {
			t.Errorf("%s should show as active", s)
		}
	}
	if devboxGlyph("setup_failed") != gFail || devboxGlyph("running") != gOK {
		t.Error("wrong glyphs")
	}
}

func TestDevboxTail(t *testing.T) {
	l := []string{"a", "b", "c"}
	if got := strings.Join(tail(l, 2), ""); got != "bc" {
		t.Errorf("tail 2 = %q", got)
	}
	if got := len(tail(l, 0)); got != 3 {
		t.Errorf("tail 0 = %d lines, want all", got)
	}
}

func TestDevboxSSHHostBlock(t *testing.T) {
	got := sshHostBlock("kild-api-main", "kild.example.com", 2222, "sandbox_1", "/home/me/.config/kild/known_hosts")
	for _, want := range []string{"Host kild-api-main\n", "HostName kild.example.com\n", "Port 2222\n", "User sandbox_1\n", "StrictHostKeyChecking yes\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}

// A dev box whose setup failed is looked at in a shell, so shell and ssh let it through.
func TestDevboxReady(t *testing.T) {
	for _, c := range []struct {
		state, sandbox string
		shell          bool
		cmd            string
	}{
		{"running", "sandbox_1", false, ""},
		{"setup_failed", "sandbox_1", true, ""},
		{"setup_failed", "sandbox_1", false, "kild devbox rebuild devbox_1"},
		{"setup_failed", "", true, "kild devbox rebuild devbox_1"},
		{"setting_up", "sandbox_1", true, "kild devbox show devbox_1"},
		{"stopped", "sandbox_1", true, "kild devbox start devbox_1"},
	} {
		got := ""
		if err := devboxReady(apiDevbox{ID: "devbox_1", State: c.state, SandboxID: c.sandbox}, c.shell); err != nil {
			var e *cliError
			if !errors.As(err, &e) {
				t.Fatal(err)
			}
			got = e.Cmd
		}
		if got != c.cmd {
			t.Errorf("%s, shell %v: %q, want %q", c.state, c.shell, got, c.cmd)
		}
	}
}

func TestDevboxNameBeforeVerb(t *testing.T) {
	got := strings.Join(rewriteRefs(root, []string{"devbox", "api-main", "ssh", "--", "-N"}), " ")
	if want := "devbox ssh --devbox=api-main -- -N"; got != want {
		t.Errorf("rewriteRefs = %q, want %q", got, want)
	}
}
