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

// TestServiceFilesPerInit: what makes each init system's files work (D194).
func TestServiceFilesPerInit(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want []string
	}{
		{"openrc server", []string{"--init", "openrc", "--print-unit", "server"}, []string{
			"#!/sbin/openrc-run\n", "supervisor=supervise-daemon\n", "command=/usr/local/lib/kild/kild.run\n",
			"output_log=/var/log/kild.log\n", "error_log=/var/log/kild.log\n", "respawn_delay=5\n", "respawn_max=0\n",
			`retry="TERM/30/KILL/5"`, "export KILD_SERVER_INIT=openrc\n", "after network-online kild-agent\n",
		}},
		{"openrc agent", []string{"--init", "openrc", "--print-unit", "agent"}, []string{
			"command=/usr/local/lib/kild/kild-agent.run\n", `rc_cgroup_cleanup="NO"`, "want cgroups\n",
		}},
		{"openrc update", []string{"--init", "openrc", "--print-unit", "update"}, []string{
			"command=/usr/local/lib/kild/kild-update.run\n", "pidfile=/run/kild-update.supervisor.pid\n",
		}},
		// OpenRC <= 0.44 keeps the server in the cgroup /kild, the agent's default workload parent.
		{"openrc agent launcher", []string{"--init", "openrc", "--print-unit", "agent-run"}, []string{
			"export KILD_AGENT_CGROUP_PARENT='/kild-workloads'\n",
		}},
		{"runit server", []string{"--init", "runit", "--print-unit", "server"}, []string{
			"#!/bin/sh\n", "exec 2>&1\n", "export KILD_SERVER_INIT=runit\n", "exec /usr/local/lib/kild/kild.run\n",
		}},
		{"runit log", []string{"--init", "runit", "--print-unit", "agent-log"}, []string{
			"exec svlogd -tt /var/log/kild-agent\n",
		}},
		{"sysvinit server", []string{"--init", "sysv", "--print-unit", "server"}, []string{
			"### BEGIN INIT INFO\n# Provides:          kild\n", "# Should-Start:      kild-agent\n", "# Default-Start:     2 3 4 5\n",
			"export KILD_SERVER_INIT=sysvinit\n", "RUN=/usr/local/lib/kild/kild.run\n", "LOG=/var/log/kild.log\n",
			"RESPAWN=5\n", "STOP_WAIT=30\n", `setsid "$0" run`, "exit 3\n",
		}},
		{"server launcher", []string{"--init", "runit", "--print-unit", "server-run"}, []string{
			"export KILD_PORT='7680'\n", "export XDG_RUNTIME_DIR='/run/kild-server'\n", ". /etc/kild/kild.env\n",
			"echo $$ >/run/kild.pid\n", "export CREDENTIALS_DIRECTORY=/run/kild-server\n",
			"exec /usr/bin/setpriv --reuid kild --regid kild --init-groups --inh-caps +net_bind_service --ambient-caps +net_bind_service /usr/local/bin/kild server --data /var/lib/kild\n",
		}},
		{"agent launcher", []string{"--init", "sysvinit", "--print-unit", "agent-run"}, []string{
			"echo $$ >/run/kild-agent.pid\n", "/proc/self/oom_score_adj", "exec /usr/local/bin/kild agent --config /etc/kild/agent.yaml\n",
		}},
		{"update launcher", []string{"--init", "openrc", "--print-unit", "update-run"}, []string{
			"export HOME='/root'\n", "echo $$ >/run/kild-update.pid\n", "exec /usr/local/bin/kild update apply --request --watch --name kild\n",
		}},
		{"second install", []string{"--init", "sysvinit", "--name", "kild-t", "--port", "9000", "--user", "svc", "--print-unit", "server-run"}, []string{
			"export KILD_AGENT_SOCKET_PATH='/run/kild-t/agent.sock'\n", "echo $$ >/run/kild-t.pid\n", "--reuid svc --regid svc ", ". /etc/kild-t/kild-t.env\n",
		}},
	} {
		out := mustRender(t, c.args...)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: missing %q in:\n%s", c.name, w, out)
			}
		}
	}
	if out := mustRender(t, "--init", "runit", "--print-unit", "agent-run"); strings.Contains(out, "KILD_AGENT_CGROUP_PARENT") {
		t.Errorf("only OpenRC needs another workload cgroup:\n%s", out)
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

// TestSystemdUnitsUnchangedByInit: naming systemd renders what no flag does.
func TestSystemdUnitsUnchangedByInit(t *testing.T) {
	for _, kind := range []string{"server", "agent", "update"} {
		if a, b := mustRender(t, "--print-unit", kind), mustRender(t, "--init", "systemd", "--print-unit", kind); a != b || !strings.Contains(a, "[Service]") {
			t.Errorf("%s differs with --init systemd:\n%s\n---\n%s", kind, a, b)
		}
	}
}

func TestUnknownInit(t *testing.T) {
	out, err := render(t, "--init", "upstart", "--print-unit", "server")
	if err == nil || !strings.Contains(out, "--init takes auto, systemd, openrc, runit, sysvinit or none") {
		t.Errorf("err = %v, out:\n%s", err, out)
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
