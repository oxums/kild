// Package initsys knows the init systems Kild installs under (D194): which one
// runs this host, the commands each uses to start, stop and restart a service,
// and where each keeps a service's logs. scripts/install.sh writes the service
// files and records its choice in the install marker; the updater, the doctor
// and every "run this" hint read it from here.
//
// Detection follows what the init systems themselves document or what other
// installers settled on: sd_booted(3) for systemd (/run/systemd/system), the
// softlevel file OpenRC writes when it brings the system up, PID 1 for runit
// (Void, Artix) and for SysVinit (Devuan). k3s (get.k3s.io) and
// kardianos/service test only for a binary on disk, which calls a container
// with the openrc package "OpenRC"; asking what actually booted does not.
package initsys

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

// Kind is an init system.
type Kind string

const (
	Systemd Kind = "systemd"
	OpenRC  Kind = "openrc"
	Runit   Kind = "runit"
	SysV    Kind = "sysvinit"
	// None: nothing Kild knows manages services here (a container, s6, dinit).
	None Kind = "none"
)

// SetInit overrides detection, for a host Detect gets wrong (runit as a
// supervisor under another PID 1, a chroot).
var SetInit = config.NewEnum("server.init", "auto", []string{"auto", string(Systemd), string(OpenRC), string(Runit), string(SysV), string(None)},
	config.Desc("Init system", "Which init system manages the kild services on this host. It decides the commands Kild's messages suggest (systemctl, rc-service, sv, service). auto: detected (systemd, OpenRC, runit or SysVinit; none inside a container). Read from the environment only (KILD_SERVER_INIT), which the installer sets when it is run with --init. Updates use what the installer recorded in /etc/kild/instances/<name>.json."),
	config.IsAdvanced(), config.NeedsRestart())

// Detect says which init system runs the host whose root filesystem is fsys
// (os.DirFS("/")). First match wins; the same rules, in the same order, are
// detect_init in scripts/install.sh.
func Detect(fsys fs.FS) Kind {
	exists := func(p string) bool { _, err := fs.Stat(fsys, p); return err == nil }
	b, _ := fs.ReadFile(fsys, "proc/1/comm")
	pid1 := strings.TrimSpace(string(b))
	switch {
	case exists("run/systemd/system"):
		return Systemd
	case exists("run/openrc/softlevel"): // also OpenRC under a sysvinit or busybox PID 1 (Gentoo, Alpine)
		return OpenRC
	case pid1 == "runit" || pid1 == "runsvdir":
		return Runit
	case pid1 == "init" && exists("etc/inittab") && exists("etc/init.d"):
		return SysV
	}
	return None
}

// Host is this machine's init system: server.init when set, else detected.
// Anywhere but Linux, and in tests, it is systemd, so messages do not depend
// on the machine they are built on.
var Host = sync.OnceValue(func() Kind {
	if v := SetInit.Get(config.NewResolver(nil, nil), config.Instance); v != "auto" {
		return Kind(v)
	}
	if runtime.GOOS != "linux" || testing.Testing() {
		return Systemd
	}
	return Detect(os.DirFS("/"))
})

// Label is the name people know it by.
func (k Kind) Label() string {
	switch k {
	case OpenRC:
		return "OpenRC"
	case Runit:
		return "runit"
	case SysV:
		return "SysVinit"
	case None:
		return "none"
	}
	return "systemd"
}

// hints are the commands a person runs, per verb. None has no service
// manager to name, so it shows systemd's: the most likely one to be searched for.
var hints = map[Kind]map[string]string{
	Systemd: {
		"start": "sudo systemctl start %s", "stop": "sudo systemctl stop %s", "restart": "sudo systemctl restart %s",
		"status": "systemctl status %s --no-pager", "enable": "sudo systemctl enable --now %s", "disable": "sudo systemctl disable --now %s",
	},
	OpenRC: {
		"start": "sudo rc-service %s start", "stop": "sudo rc-service %s stop", "restart": "sudo rc-service %s restart",
		"status": "rc-service %s status", "enable": "sudo rc-update add %[1]s default && sudo rc-service %[1]s start",
		"disable": "sudo rc-service %[1]s stop; sudo rc-update del %[1]s default",
	},
	Runit: {
		"start": "sudo sv up %s", "stop": "sudo sv down %s", "restart": "sudo sv restart %s",
		"status": "sudo sv status %s", "enable": "sudo ln -s /etc/sv/%s /var/service/", "disable": "sudo rm /var/service/%s",
	},
	SysV: {
		"start": "sudo service %s start", "stop": "sudo service %s stop", "restart": "sudo service %s restart",
		"status": "service %s status", "enable": "sudo update-rc.d %[1]s defaults && sudo service %[1]s start",
		"disable": "sudo service %[1]s stop; sudo update-rc.d %[1]s remove",
	},
}

// Hint is the command a person runs to verb (start, stop, restart, status,
// enable, disable) the service svc.
func (k Kind) Hint(verb, svc string) string {
	m, ok := hints[k]
	if !ok {
		m = hints[Systemd]
	}
	return fmt.Sprintf(m[verb], svc)
}

// Restart is Hint("restart", svc), the one most messages need.
func (k Kind) Restart(svc string) string { return k.Hint("restart", svc) }

// LogFile is where the installer sends svc's output; "" under systemd (the journal).
func (k Kind) LogFile(svc string) string {
	switch k {
	case OpenRC, SysV:
		return "/var/log/" + svc + ".log"
	case Runit:
		return "/var/log/" + svc + "/current" // svlogd
	}
	return ""
}

// Logs is the command that shows svc's last n log lines.
func (k Kind) Logs(svc string, n int) string {
	if f := k.LogFile(svc); f != "" {
		return fmt.Sprintf("sudo tail -n %d %s", n, f)
	}
	return fmt.Sprintf("sudo journalctl -u %s -n %d --no-pager", svc, n)
}

// EnvFile is the file that holds svc's local environment (a proxy, a token)
// where there are no systemd drop-ins: /etc/<name>/<svc>.env, read by the
// service's launcher. "" under systemd.
func (k Kind) EnvFile(svc string) string {
	if _, ok := hints[k]; !ok || k == Systemd {
		return ""
	}
	name := strings.TrimSuffix(strings.TrimSuffix(svc, "-agent"), "-update")
	return "/etc/" + name + "/" + svc + ".env"
}

// SetEnv says how to give svc an environment variable, e.g. HTTPS_PROXY: the
// sentence and the command that opens the right file.
func (k Kind) SetEnv(svc, example string) (fix, command string) {
	if f := k.EnvFile(svc); f != "" {
		return "add the line " + example + " to " + f + ", then restart it: " + k.Restart(svc), "sudoedit " + f
	}
	return "the command opens an override for the " + svc + " unit: add Environment=" + example + " under [Service], then restart it: " + k.Restart(svc),
		"sudo systemctl edit " + svc
}

// Argv is the command root runs to start, stop or restart svc under k. dir is
// where the installer put the service: the active service directory for runit
// (/var/service), the init script directory for SysVinit (/etc/init.d).
func (k Kind) Argv(verb, svc, dir string) []string {
	switch k {
	case OpenRC:
		return []string{"rc-service", svc, verb}
	case Runit:
		// sv gives up after 7 s by default; a server gets systemd's TimeoutStopSec to stop.
		return []string{"sv", "-w", "30", verb, filepath.ToSlash(filepath.Join(dir, svc))}
	case SysV:
		return []string{filepath.ToSlash(filepath.Join(dir, svc)), verb}
	}
	return []string{"systemctl", verb, svc}
}

// PIDFile is where a launcher written by the installer records the pid of
// the kild process it becomes (not under systemd, which tracks it itself).
func PIDFile(svc string) string { return "/run/" + svc + ".pid" }

// Alive reports whether the kild process recorded in pidFile is running, and its pid.
func Alive(pidFile string) (int, bool) {
	b, err := os.ReadFile(pidFile) //nolint:gosec // a fixed path under /run
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	return pid, err == nil && strings.TrimSpace(string(comm)) == "kild" // not a recycled pid
}

// Marker is the install marker scripts/install.sh writes last:
// /etc/kild/instances/<name>.json. Installs older than D194 have only the
// first five fields and are systemd.
type Marker struct {
	Name    string `json:"name"`
	Bin     string `json:"bin"`
	DataDir string `json:"dataDir"`
	Port    int    `json:"port"`
	Version string `json:"version"`
	Init    Kind   `json:"init,omitempty"`
	User    string `json:"user,omitempty"`
	Agent   bool   `json:"agent,omitempty"`
	// SvcDir is Argv's dir.
	SvcDir string `json:"svcDir,omitempty"`
	// EnvFiles hold the server's environment, later files winning: its
	// launcher, then /etc/<name>/<name>.env.
	EnvFiles []string `json:"envFiles,omitempty"`
	Node     bool     `json:"node,omitempty"` // joined another Kild: an agent and no server
}

// MarkerDir holds one marker per instance installed on this host.
func MarkerDir() string {
	if d := os.Getenv("KILD_INSTANCE_MARKER_DIR"); d != "" {
		return d
	}
	return "/etc/kild/instances"
}

// ReadMarker reads the marker of the install called name.
func ReadMarker(name string) (Marker, error) {
	var m Marker
	b, err := os.ReadFile(filepath.Join(MarkerDir(), name+".json")) //nolint:gosec // root-owned marker directory
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	if m.Init == "" {
		m.Init = Systemd
	}
	return m, nil
}

// MarkerFor finds the install whose data directory is dataDir.
func MarkerFor(dataDir string) (Marker, bool) {
	paths, _ := filepath.Glob(filepath.Join(MarkerDir(), "*.json"))
	for _, p := range paths {
		if m, err := ReadMarker(strings.TrimSuffix(filepath.Base(p), ".json")); err == nil && m.DataDir != "" && filepath.Clean(m.DataDir) == filepath.Clean(dataDir) {
			return m, true
		}
	}
	return Marker{}, false
}

// ParseEnv reads the KEY=value lines of a launcher or an env file: an optional
// "export ", one pair of quotes around the value, # comments. Anything else
// (the launcher's commands) is skipped.
func ParseEnv(b []byte) map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" || strings.ContainsAny(k, " \t#$\"'()[") {
			continue
		}
		if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}
