package scripts

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// render runs `sh install.sh ARGS` with no KILD_* variables of the caller. It
// only prints: --print-unit needs no root and touches nothing.
func render(t *testing.T, args ...string) (string, error) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	cmd := exec.Command(sh, append([]string{"install.sh"}, args...)...) //nolint:gosec // fixed script, test arguments
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "KILD_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.CombinedOutput()
	return strings.ReplaceAll(string(out), "\r\n", "\n"), err
}

func mustRender(t *testing.T, args ...string) string {
	t.Helper()
	out, err := render(t, args...)
	if err != nil {
		t.Fatalf("install.sh %v: %v\n%s", args, err, out)
	}
	return out
}

// TestCanonicalServiceFiles: deploy/ holds exactly what the installer renders
// for systemd, OpenRC, runit and SysVinit, and each generated script parses.
func TestCanonicalServiceFiles(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	out, err := exec.Command(sh, "check-units.sh").CombinedOutput() //nolint:gosec // fixed script
	if err != nil {
		t.Fatalf("check-units.sh: %v\n%s", err, out)
	}
}

// TestLauncherEnvIsReadable: the updater learns the server's port and release
// source from the launcher, with initsys.ParseEnv.
func TestLauncherEnvIsReadable(t *testing.T) {
	env := initsys.ParseEnv([]byte(mustRender(t, "--init", "openrc", "--port", "9000", "--base-url", "https://mirror.example/kild", "--print-unit", "server-run")))
	if env["KILD_PORT"] != "9000" || env["KILD_UPDATE_BASE_URL"] != "https://mirror.example/kild" {
		t.Errorf("env = %v", env)
	}
}

// TestNodeUnit: the agent of a node, and the token check in install.sh against
// a token as the server makes it.
func TestNodeUnit(t *testing.T) {
	token := link.Token{RootHash: link.Hash([]byte("root")), ID: "01jz0000000000000000000000", Secret: link.Hash([]byte("secret"))}.String()
	if _, err := link.ParseToken(token); err != nil {
		t.Fatal(err)
	}
	args := []string{"--node", "--server", "10.0.0.1", "--print-unit", "agent", "--token"}
	out := mustRender(t, append(args, token)...)
	if !strings.Contains(out, "Environment=KILD_UPDATE_BASE_URL=") || strings.Contains(out, "KILD_NAME=") || strings.Contains(out, token) {
		t.Errorf("a node's agent unit:\n%s", out)
	}
	if out := mustRender(t, append([]string{"--name", "kild-x"}, append(args, token)...)...); !strings.Contains(out, "Environment=KILD_NAME=kild-x\n") {
		t.Errorf("a second node's agent does not know its name:\n%s", out)
	}
	if out, err := render(t, append(args, token[:len(token)-1])...); err == nil || !strings.Contains(out, "cut short") || strings.Contains(out, token[:len(token)-1]) {
		t.Errorf("a token without its end: err = %v, out:\n%s", err, out)
	}
}

// TestHostCommands: install.sh and the machines of two-nodes.sh install what a
// node needs with the commands Kild shows its users.
func TestHostCommands(t *testing.T) {
	dockerfile, err := os.ReadFile("../test/twonodes/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		r      require.Requirement
		recipe string
		in     string // the file's text; plain package commands install.sh builds itself
		as     string
	}{
		{hostreq.Runsc, "apt", string(InstallSh), "%s\n"},
		{hostreq.Runsc, "binary", string(InstallSh), "%s\n"},
		{hostreq.Containerd, "dnf-rhel", string(InstallSh), "%s && $_cc_on"},
		{hostreq.Runsc, "apt", string(dockerfile), "RUN %s\n"},
		{hostreq.Containerd, "apt", string(dockerfile), "RUN %s\n"},
	} {
		i := slices.IndexFunc(c.r.Recipes, func(r require.Recipe) bool { return r.ID == c.recipe })
		if i < 0 {
			t.Errorf("%s has no recipe %s any more: change install.sh and test/twonodes/Dockerfile too", c.r.Name, c.recipe)
			continue
		}
		// Starting it is the init system's part in install.sh, and there is none while an image is built.
		cmd := strings.TrimSuffix(c.r.Recipes[i].Command, " && sudo systemctl enable --now containerd")
		if want := fmt.Sprintf(c.as, cmd); !strings.Contains(c.in, want) {
			t.Errorf("%s (%s) is installed another way than Kild tells its users: %s", c.r.Name, c.recipe, want)
		}
	}
}
