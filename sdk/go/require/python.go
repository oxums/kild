package require

import (
	"fmt"
	"strconv"
	"strings"
)

// newerPythons is how many minor versions above the lowest one are looked for by name (python3.12, python3.13, …).
const newerPythons = 8

// Python is an interpreter of at least lowest ("3.11"), for a component that ships as a Python zip application (D366).
// The named versions come first: on a distribution whose python3 is too old, a newer one is often installed next to it.
func Python(lowest string) Requirement {
	minor, _ := strconv.Atoi(strings.TrimPrefix(lowest, "3."))
	r := Requirement{Name: "Python " + lowest, MinVersion: lowest, VersionArgs: []string{"--version"}, DocsURL: "https://www.python.org/downloads/",
		Why: "The component is a Python program; its libraries are inside the package."}
	for m := minor + newerPythons; m >= minor; m-- {
		r.Binaries = append(r.Binaries, fmt.Sprintf("python3.%d", m))
	}
	r.Binaries = append(r.Binaries, "python3", "python") // python: Windows
	// Where the distribution has this version by name, take it (RHEL 9, Ubuntu 22.04); else its own python3 is newer.
	named := "python" + lowest
	linux := []string{"linux"}
	r.Recipes = []Recipe{
		{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: "sudo apt-get update && { sudo apt-get install -y " + named + " || sudo apt-get install -y python3; }"},
		{ID: "dnf", Label: "Fedora / RHEL", OS: []string{"fedora", "rhel", "centos"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			Command: "sudo dnf install -y " + named + " || sudo dnf install -y python3"},
		{ID: "apk", Label: "Alpine (as root)", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true, Command: "apk add python3"},
		{ID: "pacman", Label: "Arch", OS: []string{"arch"}, GOOS: linux, Manager: "pacman", NeedsRoot: true, Command: "sudo pacman -S --needed --noconfirm python"},
		{ID: "brew", Label: "macOS (Homebrew)", GOOS: []string{"darwin"}, Manager: "brew", Command: "brew install python"},
	}
	return r
}
