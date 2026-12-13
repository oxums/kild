package cow

import (
	"os"
	"strings"
)

// InstallHint is the command that installs a package on this host's distro
// (from /etc/os-release), or all three when the distro is unknown.
func InstallHint(apt, dnf, pacman string) string {
	data, _ := os.ReadFile("/etc/os-release")
	ids := ""
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "ID="); ok {
			ids += " " + strings.Trim(v, `"`)
		}
		if v, ok := strings.CutPrefix(line, "ID_LIKE="); ok {
			ids += " " + strings.Trim(v, `"`)
		}
	}
	switch {
	case strings.Contains(ids, "debian") || strings.Contains(ids, "ubuntu"):
		return "sudo apt-get install -y " + apt
	case strings.Contains(ids, "fedora") || strings.Contains(ids, "rhel"):
		return "sudo dnf install -y " + dnf
	case strings.Contains(ids, "arch"):
		return "sudo pacman -S " + pacman
	}
	return "sudo apt-get install -y " + apt + " (Debian/Ubuntu), sudo dnf install -y " + dnf + " (Fedora/RHEL) or sudo pacman -S " + pacman + " (Arch)"
}
