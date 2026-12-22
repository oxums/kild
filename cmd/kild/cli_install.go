package main

// `kild install` (D177): installs a Kild instance on this Linux machine by
// running the installer embedded in this binary (scripts/install.sh, the same
// version, works offline). The full binary installs itself (--binary); the
// slim CLI lets the installer download the full archive of its own version.
// The installer does its own preflight (OS, arch, memory, disk, cgroups,
// ports), elevates with sudo or doas, and writes the install marker last, so
// the next kild run is in instance mode.

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	upd "github.com/lu2000luk/kild/core/update"
	"github.com/lu2000luk/kild/scripts"
)

func init() {
	cmd := &cobra.Command{
		Use:   "install [installer flags]",
		Short: "Install a Kild instance on this Linux machine",
		Long: `Runs the Kild installer (install.sh, built into this kild) on this machine:
a service user, the data directory, the services, then the setup link. The
services are systemd units, or OpenRC, runit or SysVinit services where one of
those runs the host (detected; --init picks one, --init none installs no
service, for a container). Every installer flag passes through, e.g. --port,
--name, --data-dir, --with, --channel, --dry-run, --yes. kild install --help
shows them all.

Afterwards the CLI is in instance mode (see kild mode). Already installed:
kild install --repair reruns the installer, which finishes a half-done install
or repairs what is missing.`,
		Example: `  kild install
  kild install --port 8080 --dry-run
  kild install --repair`,
		DisableFlagParsing: true, // every flag belongs to install.sh
		RunE:               func(cmd *cobra.Command, args []string) error { return runInstall(args) },
	}
	root.AddCommand(cli(cmd))
}

func runInstall(args []string) error {
	if runtime.GOOS != "linux" {
		return &cliError{What: "Kild instances run on Linux", Why: "This is " + osName(runtime.GOOS) + "; the CLI here manages instances that run elsewhere.",
			Fix: "Run the installer on a Linux server (or in WSL2 on Windows), then link it from here with kild link:",
			Cmd: "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh", Code: "wrong_os"}
	}
	repair := slices.Contains(args, "--repair")
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--repair" })
	help := slices.Contains(args, "--help") || slices.Contains(args, "-h")
	if r, err := detectMode(); err == nil && r.Mode == modeInstance && !repair && !help && !slices.Contains(args, "--uninstall") {
		m, ok := r.Instance()
		if !ok && r.Node != nil {
			return &cliError{What: "This machine is a node of another Kild", Why: "Its agent runs here (" + r.Node.Path + "), and a server beside it would share its containers and ports.",
				Fix: "Stop being a node first, then install:", Cmd: "sudo kild agent leave\nkild install --uninstall --node --yes\ncurl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh", Code: "is_node"}
		}
		return &cliError{What: "Kild is already installed here", Why: "Instance " + m.Name + " (" + r.Why + ").",
			Fix: "Update it with " + upd.SudoKild("update") + ", or rerun the installer to repair it:", Cmd: "kild install --repair", Code: "already_installed"}
	}
	if !hasFlag(args, "--binary") && !hasFlag(args, "--version") {
		if !slimBuild {
			if exe, err := selfExe(); err == nil {
				args = append(args, "--binary", exe) // install this very binary
			}
		} else if _, ok := upd.ParseVersion(currentVersion()); ok {
			args = append(args, "--version", currentVersion()) // the full build of this version
		}
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		return &cliError{What: "No sh on this machine", Why: err.Error(), Fix: "Install a POSIX shell (dash or busybox), then retry.", Code: "missing_dependency"}
	}
	f, err := os.CreateTemp("", "kild-install-*.sh")
	if err != nil {
		return &cliError{What: "Can't write the installer to a temporary file", Why: err.Error(), Fix: "Point TMPDIR at a writable directory with free space:", Cmd: "TMPDIR=/var/tmp kild install", Code: "no_temp"}
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(scripts.InstallSh)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return &cliError{What: "Can't write the installer to " + f.Name(), Why: err.Error(), Fix: "Free space in the temporary directory, or set TMPDIR:", Cmd: "TMPDIR=/var/tmp kild install", Code: "no_temp"}
	}
	c := exec.Command(sh, append([]string{f.Name()}, args...)...) //nolint:gosec // our embedded installer
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return exitCode(ee.ExitCode()) // the installer already explained what failed
		}
		return err
	}
	return nil
}

// hasFlag: args hold --name or --name=value.
func hasFlag(args []string, name string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == name || strings.HasPrefix(a, name+"=") })
}
