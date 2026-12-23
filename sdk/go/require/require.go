// Package require describes the programs a component needs on its host, with
// complete install commands, and finds out whether a host has them (D114).
//
// A component declares each program once, as a Requirement in sdk.Info, and
// uses the same value in its own error messages (Fix), so the add form, a
// degraded instance and the component's error all show the same command:
//
//	var Runsc = require.Requirement{Name: "runsc (gVisor)", Binaries: []string{"runsc"}, Recipes: []require.Recipe{
//		{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian"}, Manager: "apt-get", NeedsRoot: true, Command: "curl … && sudo apt-get install -y runsc"},
//	}}
//	if _, err := exec.LookPath("runsc"); err != nil { return fmt.Errorf("runsc is not installed. %s", Runsc.Fix()) }
//
// Recipes are matched against the host's os-release ID and ID_LIKE (the way
// Ansible's os_family and mise's backends pick an installer), its GOOS and
// GOARCH, and whether the recipe's package manager exists; the first that
// fits wins, so list distribution packages before generic scripts.
package require

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// Recipe is one complete way to install a requirement on one kind of host.
type Recipe struct {
	ID    string   `json:"id" doc:"Unique within the requirement: apt, dnf, apk, brew, script…"`
	Label string   `json:"label" doc:"Who it is for: Debian / Ubuntu."`
	OS    []string `json:"os,omitempty" doc:"os-release ID or ID_LIKE values it fits (debian, fedora, alpine). Empty: any."`
	GOOS  []string `json:"goos,omitempty" doc:"linux, darwin. Empty: any."`
	Arch  []string `json:"arch,omitempty" doc:"GOARCH values (amd64, arm64). Empty: any."`
	// Manager must be on PATH for the command to work: apt-get, dnf, brew, curl, npm.
	Manager string `json:"manager,omitempty" doc:"The program the command runs, which must exist on the host."`
	// Command is the COMPLETE one-line shell command: prerequisites, key, repository, update, install.
	Command   string `json:"command" doc:"The complete one-line shell command: prerequisites, signing key, repository, index update and install."`
	NeedsRoot bool   `json:"needsRoot" doc:"Uses sudo. Kild never runs these; run them on the host as root."`
	DocsURL   string `json:"docsUrl,omitempty"`
}

// Requirement is a program a component needs on its host.
type Requirement struct {
	Name     string   `json:"name" doc:"What to install, as people call it: runsc (gVisor)."`
	Why      string   `json:"why,omitempty" doc:"What the component uses it for; for an optional one, when it is needed."`
	Binaries []string `json:"binaries" doc:"Any one of these on PATH meets it. Empty: it is not a program but something the system offers, such as a device (paths)."`
	// Paths are also checked off PATH: places the component itself looks (absolute, or ~/… in its user's home).
	Paths       []string `json:"paths,omitempty" doc:"Also found here off PATH (the component looks there too)."`
	VersionArgs []string `json:"versionArgs,omitempty" doc:"<binary> <versionArgs…> prints its version."`
	MinVersion  string   `json:"minVersion,omitempty" doc:"Lowest acceptable major.minor[.patch]."`
	Optional    bool     `json:"optional,omitempty" doc:"Only some configurations need it; why says which."`
	DocsURL     string   `json:"docsUrl,omitempty" doc:"The official install page."`
	Recipes     []Recipe `json:"recipes,omitempty"`
}

// HostFacts are what decides which recipe fits a host.
type HostFacts struct {
	GOOS      string   `json:"goos"`
	Arch      string   `json:"arch"`
	OSID      string   `json:"osId,omitempty" doc:"os-release ID: debian, ubuntu, fedora, alpine."`
	OSLike    []string `json:"osLike,omitempty" doc:"os-release ID_LIKE."`
	OSName    string   `json:"osName,omitempty" doc:"os-release PRETTY_NAME."`
	OSVersion string   `json:"osVersion,omitempty" doc:"os-release VERSION_ID."`
	Root      bool     `json:"root" doc:"The checking process runs as root."`
	Managers  []string `json:"managers" doc:"Package managers and installers found on PATH."`
}

// Found is whether one requirement is on a host.
type Found struct {
	Met     bool
	Path    string
	Version string
	Problem string // when not met: what is wrong
}

// RequirementStatus is a requirement as a host sees it: met or not, and the install recipes ranked for it.
type RequirementStatus struct {
	Name       string         `json:"name"`
	Why        string         `json:"why,omitempty"`
	Binaries   []string       `json:"binaries"`
	MinVersion string         `json:"minVersion,omitempty"`
	Optional   bool           `json:"optional,omitempty"`
	DocsURL    string         `json:"docsUrl,omitempty"`
	Met        bool           `json:"met"`
	Checked    bool           `json:"checked" doc:"False when the host could not be asked; problem says why."`
	Path       string         `json:"path,omitempty" doc:"Where it was found."`
	Version    string         `json:"version,omitempty"`
	Problem    string         `json:"problem,omitempty" doc:"When not met: what is wrong."`
	Recipe     string         `json:"recipe,omitempty" doc:"The id of the recipe chosen for this host; empty when none fits."`
	Recipes    []RecipeChoice `json:"recipes" doc:"Every recipe, the chosen one first."`
}

// RequirementReport is what one component needs from the host it runs on, checked there.
type RequirementReport struct {
	Component    string              `json:"component"`
	Host         string              `json:"host" enum:"server,agent" doc:"Where the component runs, so where it was checked: the server's host, or the kild agent's (root)."`
	HostFacts    *HostFacts          `json:"facts,omitempty" doc:"The checked host; absent when it could not be asked."`
	Missing      int                 `json:"missing" doc:"Required (not optional) requirements that are not met."`
	Requirements []RequirementStatus `json:"requirements"`
}

// RecipeChoice is a recipe and how it fits a host.
type RecipeChoice struct {
	Recipe
	Applies        bool   `json:"applies" doc:"Fits the host's OS and architecture."`
	ManagerMissing bool   `json:"managerMissing,omitempty" doc:"Its manager is not installed on the host."`
	Runnable       bool   `json:"runnable" doc:"Kild may run it for you (POST /v1/components/requirements/install)."`
	NotRunnable    string `json:"notRunnable,omitempty" doc:"Why Kild won't run it, and what to do instead."`
}

// Applies reports whether the recipe is for this host's OS family, GOOS and architecture.
func (r Recipe) Applies(f HostFacts) bool {
	if len(r.GOOS) > 0 && !slices.Contains(r.GOOS, f.GOOS) {
		return false
	}
	if len(r.Arch) > 0 && !slices.Contains(r.Arch, f.Arch) {
		return false
	}
	if len(r.OS) == 0 {
		return true
	}
	return slices.Contains(r.OS, f.OSID) || slices.ContainsFunc(f.OSLike, func(l string) bool { return slices.Contains(r.OS, l) })
}

// Choose ranks the recipes for a host: the first that fits and whose manager exists, else the first that fits.
// The chosen one is first; the rest keep their declared order. chosen is "" when none fits.
func Choose(recipes []Recipe, f HostFacts) (out []RecipeChoice, chosen string) {
	best := -1
	for i, r := range recipes {
		c := RecipeChoice{Recipe: r, Applies: r.Applies(f), ManagerMissing: r.Manager != "" && !slices.Contains(f.Managers, r.Manager)}
		out = append(out, c)
		if c.Applies && (best < 0 || out[best].ManagerMissing && !c.ManagerMissing) {
			best = i
		}
	}
	if best < 0 {
		return out, ""
	}
	c := out[best]
	out = append([]RecipeChoice{c}, slices.Delete(out, best, best+1)...)
	return out, c.ID
}

// Explain combines a declaration, what was found and the host's facts.
func Explain(r Requirement, f HostFacts, d Found) RequirementStatus {
	s := RequirementStatus{Name: r.Name, Why: r.Why, Binaries: r.Binaries, MinVersion: r.MinVersion, Optional: r.Optional, DocsURL: r.DocsURL,
		Met: d.Met, Checked: true, Path: d.Path, Version: d.Version, Problem: d.Problem}
	s.Recipes, s.Recipe = Choose(r.Recipes, f)
	if s.Recipes == nil {
		s.Recipes = []RecipeChoice{}
	}
	return s
}

// Unchecked is a requirement whose host could not be asked: why says what happened and how to fix it.
func Unchecked(r Requirement, f HostFacts, why string) RequirementStatus {
	s := Explain(r, f, Found{Problem: why})
	s.Checked = false
	return s
}

// ---- detection ----

// LookFunc finds a program on PATH (exec.LookPath).
type LookFunc func(name string) (string, error)

// VersionFunc runs path args… and returns its output.
type VersionFunc func(ctx context.Context, path string, args ...string) ([]byte, error)

// RunVersion is the VersionFunc that runs the program.
func RunVersion(ctx context.Context, path string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, path, args...).CombinedOutput() //nolint:gosec // a declared program and its declared version arguments
}

// Detect looks for a requirement on this host: its binaries on PATH, then its
// paths, then (when declared) its version.
func Detect(ctx context.Context, r Requirement, look LookFunc, version VersionFunc) Found {
	path := ""
	for _, b := range r.Binaries {
		if p, err := look(b); err == nil {
			path = p
			break
		}
	}
	if path == "" {
		home, _ := os.UserHomeDir()
		for _, p := range r.Paths {
			if rest, ok := strings.CutPrefix(p, "~/"); ok {
				if home == "" {
					continue
				}
				p = filepath.Join(home, rest)
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				path = p
				break
			}
		}
	}
	if path == "" {
		return Found{Problem: notFound(r)}
	}
	d := Found{Met: true, Path: path}
	if len(r.VersionArgs) == 0 || version == nil {
		return d
	}
	out, err := version(ctx, path, r.VersionArgs...)
	if err != nil {
		return Found{Path: path, Problem: fmt.Sprintf("%s is installed at %s but `%s %s` failed (%v): it may be built for another OS or CPU, or half installed. Reinstall it",
			r.Name, path, filepath.Base(path), strings.Join(r.VersionArgs, " "), err)}
	}
	d.Version = versionRe.FindString(string(out))
	if r.MinVersion != "" && d.Version != "" && Compare(d.Version, r.MinVersion) < 0 {
		d.Met, d.Problem = false, fmt.Sprintf("%s %s at %s is older than %s, the lowest this component supports. Upgrade it with the command below", r.Name, d.Version, path, r.MinVersion)
	}
	return d
}

// Find is where the requirement is on this host (its binaries on PATH, then its
// paths), or an error that ends with the install command: what a component
// calls instead of exec.LookPath for its default program.
func (r Requirement) Find() (string, error) {
	d := Detect(context.Background(), Requirement{Name: r.Name, Binaries: r.Binaries, Paths: r.Paths}, exec.LookPath, nil)
	if !d.Met {
		return "", fmt.Errorf("%s. %s", d.Problem, r.Fix())
	}
	return d.Path, nil
}

func notFound(r Requirement) string {
	if len(r.Binaries) == 0 { // not a program: a device, say
		return fmt.Sprintf("%s is missing: this machine has no %s", r.Name, strings.Join(r.Paths, " or "))
	}
	what := "`" + strings.Join(r.Binaries, "` or `") + "`"
	return fmt.Sprintf("%s is not installed: %s is not on PATH (%s)", r.Name, what, os.Getenv("PATH"))
}

var versionRe = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

// Compare compares dotted versions numerically: -1, 0 or 1. Missing parts count as 0.
func Compare(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Managers are the installers whose presence HostFacts records: every Recipe.Manager should be one of them.
var Managers = []string{"apt-get", "dnf", "yum", "microdnf", "apk", "pacman", "zypper", "brew", "snap", "npm", "bun", "go", "pipx", "curl", "wget", "docker"}

// ReadFacts gathers this host's facts: /etc/os-release (else /usr/lib/os-release) and the installers on PATH.
func ReadFacts(look LookFunc) HostFacts {
	f := HostFacts{GOOS: runtime.GOOS, Arch: runtime.GOARCH, Root: os.Geteuid() == 0, Managers: []string{}}
	for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		if b, err := os.ReadFile(p); err == nil {
			f.OSID, f.OSLike, f.OSName, f.OSVersion = ParseOSRelease(b)
			break
		}
	}
	if f.GOOS == "darwin" && f.OSID == "" {
		f.OSID, f.OSName = "macos", "macOS"
	}
	for _, m := range Managers {
		if _, err := look(m); err == nil {
			f.Managers = append(f.Managers, m)
		}
	}
	return f
}

// ParseOSRelease reads os-release(5): ID, ID_LIKE (space separated), PRETTY_NAME and VERSION_ID.
func ParseOSRelease(b []byte) (id string, like []string, name, version string) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else {
			v = strings.Trim(v, `'"`)
		}
		switch k {
		case "ID":
			id = strings.ToLower(v)
		case "ID_LIKE":
			like = strings.Fields(strings.ToLower(v))
		case "PRETTY_NAME":
			name = v
		case "VERSION_ID":
			version = v
		}
	}
	return id, like, name, version
}

var localFacts = sync.OnceValue(func() HostFacts { return ReadFacts(exec.LookPath) })

// LocalFacts are this host's facts, read once per process.
func LocalFacts() HostFacts { return localFacts() }

// Fix is the sentence a component's error ends with: the complete install
// command for the host it runs on, read from this declaration.
func (r Requirement) Fix() string { return r.FixFor(LocalFacts()) }

// FixFor is Fix for the given host.
func (r Requirement) FixFor(f HostFacts) string {
	choices, chosen := Choose(r.Recipes, f)
	docs := ""
	if r.DocsURL != "" {
		docs = " (other systems: " + r.DocsURL + ")"
	}
	if chosen == "" {
		if r.DocsURL == "" {
			return "Install " + r.Name + " with your system's package manager"
		}
		return "Install " + r.Name + " for this system: " + r.DocsURL
	}
	c := choices[0]
	how := "Install it"
	if c.NeedsRoot {
		how += " as root"
	}
	return fmt.Sprintf("%s (%s): %s%s", how, c.Label, c.Command, docs)
}

// ---- the contract ----

// ToProto is the GetInfo form of requirements.
func ToProto(rs []Requirement) []*componentv1.Requirement {
	out := make([]*componentv1.Requirement, 0, len(rs))
	for _, r := range rs {
		p := &componentv1.Requirement{Name: r.Name, Why: r.Why, Binaries: r.Binaries, Paths: r.Paths, VersionArgs: r.VersionArgs,
			MinVersion: r.MinVersion, Optional: r.Optional, DocsUrl: r.DocsURL}
		for _, c := range r.Recipes {
			p.Recipes = append(p.Recipes, &componentv1.InstallRecipe{Id: c.ID, Label: c.Label, Os: c.OS, Goos: c.GOOS, Arch: c.Arch,
				Manager: c.Manager, Command: c.Command, NeedsRoot: c.NeedsRoot, DocsUrl: c.DocsURL})
		}
		out = append(out, p)
	}
	return out
}

// FromProto reads requirements from GetInfo.
func FromProto(ps []*componentv1.Requirement) []Requirement {
	out := make([]Requirement, 0, len(ps))
	for _, p := range ps {
		r := Requirement{Name: p.GetName(), Why: p.GetWhy(), Binaries: p.GetBinaries(), Paths: p.GetPaths(), VersionArgs: p.GetVersionArgs(),
			MinVersion: p.GetMinVersion(), Optional: p.GetOptional(), DocsURL: p.GetDocsUrl()}
		for _, c := range p.GetRecipes() {
			r.Recipes = append(r.Recipes, Recipe{ID: c.GetId(), Label: c.GetLabel(), OS: c.GetOs(), GOOS: c.GetGoos(), Arch: c.GetArch(),
				Manager: c.GetManager(), Command: c.GetCommand(), NeedsRoot: c.GetNeedsRoot(), DocsURL: c.GetDocsUrl()})
		}
		out = append(out, r)
	}
	return out
}

// Lint returns what is wrong with a declaration, for tests: every requirement
// needs a name, binaries or paths, and a recipe; recipe ids are unique; a recipe that
// uses sudo needs root; each command is one line.
func Lint(rs []Requirement) []string {
	var out []string
	for _, r := range rs {
		if r.Name == "" || len(r.Binaries)+len(r.Paths) == 0 || len(r.Recipes) == 0 {
			out = append(out, fmt.Sprintf("%q: needs a name, binaries or paths, and at least one recipe", r.Name))
		}
		seen := map[string]bool{}
		for _, c := range r.Recipes {
			switch {
			case c.ID == "" || seen[c.ID]:
				out = append(out, fmt.Sprintf("%s: recipe id %q is empty or repeated", r.Name, c.ID))
			case strings.ContainsAny(c.Command, "\n\r"):
				out = append(out, fmt.Sprintf("%s/%s: the command must be one line", r.Name, c.ID))
			case !c.NeedsRoot && strings.Contains(c.Command, "sudo "):
				out = append(out, fmt.Sprintf("%s/%s: the command uses sudo, so needsRoot must be true", r.Name, c.ID))
			case c.Manager != "" && !slices.Contains(Managers, c.Manager):
				out = append(out, fmt.Sprintf("%s/%s: manager %q is not one HostFacts records (require.Managers)", r.Name, c.ID, c.Manager))
			}
			seen[c.ID] = true
		}
	}
	return out
}
