package update

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/initsys"
)

// Install is one kild installed by scripts/install.sh, read from its systemd
// unit or, under another init system, from its install marker.
type Install struct {
	Name    string            `json:"name"` // unit name: kild, or what install.sh --name gave
	Bin     string            `json:"bin"`
	DataDir string            `json:"dataDir"`
	Port    int               `json:"port"`
	User    string            `json:"user"`
	Agent   bool              `json:"agent"` // <name>-agent.service exists
	WorkDir string            `json:"workDir"`
	Env     map[string]string `json:"-"`
	// Node: a machine that joined another Kild (install.sh --node). It has no
	// server and no database; Name is the agent's own unit.
	Node bool `json:"node,omitempty"`
	// Init manages the services ("" = systemd); SvcDir is initsys.Argv's dir.
	Init   initsys.Kind `json:"init,omitempty"`
	SvcDir string       `json:"-"`
}

// systemd reports whether systemctl manages this install.
func (in Install) systemd() bool { return in.Init == "" || in.Init == initsys.Systemd }

// AgentUnit is the agent's unit name.
func (in Install) AgentUnit() string { return in.Name + "-agent" }

// UpdateUnit is the oneshot unit that applies dashboard requests.
func (in Install) UpdateUnit() string { return in.Name + "-update" }

// BinDir holds the binary and its kild.previous copy.
func (in Install) BinDir() string { return filepath.Dir(in.Bin) }

// Previous is the kept copy of the binary before the last update.
func (in Install) Previous() string { return filepath.Join(in.BinDir(), "kild.previous") }

// Discover reads the server unit name: its binary, data directory, port,
// service user and environment.
func Discover(ctx context.Context, sys System, name string) (Install, error) {
	in, err := discover(ctx, sys, name)
	if err != nil {
		return in, err
	}
	in.WorkDir = in.DataDir + "-update"
	if v := in.Env[SetWorkDir.EnvName()]; v != "" {
		in.WorkDir = v
	} else if v := SetWorkDir.Get(trustedConfig(), config.Instance); v != "" {
		in.WorkDir = v
	}
	return in, nil
}

func discover(ctx context.Context, sys System, name string) (Install, error) {
	if m, err := initsys.ReadMarker(name); err == nil && m.Init != initsys.Systemd {
		return fromMarker(m)
	}
	out, err := sys.Systemctl(ctx, "show", name+".service", "--no-pager", "-p", "LoadState", "-p", "ExecStart", "-p", "Environment", "-p", "User")
	if err != nil {
		return Install{}, &Error{Code: CodeNoSystemd, Err: err, What: "cannot ask systemd about " + name + ".service", Why: err.Error(),
			Fix: "updates need a systemd install made by install.sh; reinstall with: curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh"}
	}
	in, err := parseUnit(name, out)
	if err != nil {
		if IsCode(err, CodeNotInstalled) {
			if node, ok := nodeInstall(ctx, sys, name); ok {
				return node, nil
			}
		}
		return in, err
	}
	if a, err := sys.Systemctl(ctx, "show", in.AgentUnit()+".service", "--no-pager", "-p", "LoadState", "--value"); err == nil {
		in.Agent = strings.TrimSpace(a) == "loaded"
	}
	return in, nil
}

// nodeInstall reads the agent's unit on a machine without a server.
func nodeInstall(ctx context.Context, sys System, name string) (Install, bool) {
	unit := name + "-agent"
	out, err := sys.Systemctl(ctx, "show", unit+".service", "--no-pager", "-p", "LoadState", "-p", "ExecStart", "-p", "Environment", "-p", "User")
	if err != nil || !strings.Contains(out, "LoadState=loaded") {
		return Install{}, false
	}
	in, _ := parseUnit(unit, out) // its complaint is the missing --data, which an agent does not have
	in.Node, in.DataDir = true, agentStateDir(in.Env)
	if in.Bin == "" {
		return Install{}, false
	}
	in.adoptEnv()
	return in, true
}

func agentStateDir(env map[string]string) string {
	if d := env["KILD_AGENT_STATE_DIR"]; d != "" {
		return d
	}
	return "/var/lib/kild-agent" // agent.state.dir's default
}

// fromMarker is an install under OpenRC, runit or SysVinit: there is no unit
// to ask, so the installer's marker says where everything is, and the files
// it names (the server's launcher, then /etc/<name>/<name>.env; root owns
// both) hold the environment a systemd unit would.
func fromMarker(m initsys.Marker) (Install, error) {
	in := Install{Name: m.Name, Bin: m.Bin, DataDir: m.DataDir, Port: m.Port, User: m.User, Agent: m.Agent, Init: m.Init, SvcDir: m.SvcDir, Env: map[string]string{}}
	if m.Init == initsys.None {
		return in, &Error{Code: CodeNoSystemd, What: "no init system runs this kild, so it cannot update itself",
			Why: "it was installed with --init none (a container, or an init system the installer does not manage): nothing here can stop and start the server",
			Fix: "stop kild server, install the new binary (sh install.sh --init none --force --name " + m.Name + "), then start it again"}
	}
	if in.Bin == "" || in.DataDir == "" {
		return in, &Error{Code: CodeNotInstalled, What: "the install marker of " + m.Name + " is incomplete",
			Why: "it names no binary or data directory (" + filepath.Join(initsys.MarkerDir(), m.Name+".json") + ")",
			Fix: "rerun the installer to rewrite it: sh install.sh --name " + m.Name}
	}
	for _, f := range m.EnvFiles {
		if b, err := os.ReadFile(f); err == nil { //nolint:gosec // root-owned files named by the root-owned marker
			maps.Copy(in.Env, initsys.ParseEnv(b))
		}
	}
	if p, err := strconv.Atoi(in.Env["KILD_PORT"]); err == nil && p > 0 {
		in.Port = p
	}
	if in.Port <= 0 {
		in.Port = 7680
	}
	if m.Node {
		in.Name, in.Node, in.Agent, in.DataDir = m.Name+"-agent", true, false, agentStateDir(in.Env)
	}
	in.adoptEnv()
	return in, nil
}

// parseUnit reads `systemctl show -p LoadState -p ExecStart -p Environment -p User`.
func parseUnit(name, out string) (Install, error) {
	in := Install{Name: name, Port: 7680, Env: map[string]string{}, Init: initsys.Systemd}
	props := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	if props["LoadState"] != "loaded" {
		return in, &Error{Code: CodeNotInstalled, What: "kild is not installed as " + name + ".service",
			Why: "systemd has no unit called " + name + " (LoadState " + props["LoadState"] + ")",
			Fix: "pass the name you installed with (sudo kild update --name <name>), or install: curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh"}
	}
	// ExecStart={ path=/usr/local/bin/kild ; argv[]=/usr/local/bin/kild server --data /var/lib/kild ; ... }
	if _, rest, ok := strings.Cut(props["ExecStart"], "argv[]="); ok {
		argv, _, _ := strings.Cut(rest, " ;")
		f := strings.Fields(argv)
		if len(f) > 0 {
			in.Bin = f[0]
		}
		for i, a := range f {
			switch {
			case a == "--data" && i+1 < len(f):
				in.DataDir = f[i+1]
			case strings.HasPrefix(a, "--data="):
				in.DataDir = strings.TrimPrefix(a, "--data=")
			}
		}
	}
	for kv := range strings.FieldsSeq(props["Environment"]) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			in.Env[k] = v
		}
	}
	if p, err := strconv.Atoi(in.Env["KILD_PORT"]); err == nil && p > 0 {
		in.Port = p
	}
	if in.DataDir == "" {
		in.DataDir = in.Env["KILD_DATA_DIR"]
	}
	in.User = props["User"]
	if in.Bin == "" || in.DataDir == "" {
		return in, &Error{Code: CodeNotInstalled, What: name + ".service does not look like a kild server unit",
			Why: "its ExecStart (" + props["ExecStart"] + ") has no binary or --data directory",
			Fix: "rerun the installer to rewrite the unit: sh install.sh --name " + name}
	}
	in.adoptEnv() // `kild update check` must see the same source as the unit
	return in, nil
}

// adoptEnv copies the unit's update settings, GitHub token and proxy into this
// process's environment unless already set, so `sudo kild update` behaves like
// the dashboard (both trust only root-owned unit files).
func (in Install) adoptEnv() {
	for k, v := range in.Env {
		if strings.HasPrefix(k, "KILD_UPDATE_") || k == "GITHUB_TOKEN" || strings.HasSuffix(strings.ToUpper(k), "_PROXY") {
			if os.Getenv(k) == "" {
				_ = os.Setenv(k, v)
			}
		}
	}
}
