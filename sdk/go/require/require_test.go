package require

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseOSRelease(t *testing.T) {
	id, like, name, ver := ParseOSRelease([]byte("NAME=\"Rocky Linux\"\nID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.4\"\nPRETTY_NAME=\"Rocky Linux 9.4 (Blue Onyx)\"\n# ID=nope\n"))
	if id != "rocky" || !slices.Equal(like, []string{"rhel", "centos", "fedora"}) || name != "Rocky Linux 9.4 (Blue Onyx)" || ver != "9.4" {
		t.Fatalf("got %q %q %q %q", id, like, name, ver)
	}
	if id, _, _, _ := ParseOSRelease([]byte("ID=debian\n")); id != "debian" {
		t.Fatalf("unquoted: %q", id)
	}
}

func TestChoose(t *testing.T) {
	rs := []Recipe{
		{ID: "dnf-rhel", OS: []string{"rhel"}, Manager: "dnf"},
		{ID: "apt", OS: []string{"debian"}, Manager: "apt-get"},
		{ID: "brew", GOOS: []string{"darwin"}, Manager: "brew"},
		{ID: "script", GOOS: []string{"linux", "darwin"}, Arch: []string{"amd64"}, Manager: "curl"},
	}
	for _, c := range []struct {
		f    HostFacts
		want string
	}{
		{HostFacts{GOOS: "linux", Arch: "amd64", OSID: "ubuntu", OSLike: []string{"debian"}, Managers: []string{"apt-get", "curl"}}, "apt"},
		{HostFacts{GOOS: "linux", Arch: "amd64", OSID: "rocky", OSLike: []string{"rhel"}, Managers: []string{"dnf"}}, "dnf-rhel"},
		// apt fits but is missing; the script fits and curl is there.
		{HostFacts{GOOS: "linux", Arch: "amd64", OSID: "debian", Managers: []string{"curl"}}, "script"},
		// Nothing has its manager: still the first that fits, so the command is shown.
		{HostFacts{GOOS: "linux", Arch: "amd64", OSID: "debian"}, "apt"},
		{HostFacts{GOOS: "linux", Arch: "riscv64", OSID: "alpine", Managers: []string{"apk", "curl"}}, ""},
	} {
		out, got := Choose(rs, c.f)
		if got != c.want || len(out) != len(rs) || (got != "" && out[0].ID != got) {
			t.Errorf("%s/%s: chose %q (first %q), want %q", c.f.OSID, c.f.Arch, got, out[0].ID, c.want)
		}
	}
}

func TestDetect(t *testing.T) {
	look := func(name string) (string, error) {
		if name == "tool" {
			return "/usr/bin/tool", nil
		}
		return "", errors.New("not found")
	}
	ver := func(_ context.Context, path string, _ ...string) ([]byte, error) {
		return []byte("tool version 1.4.2 (build x)"), nil
	}
	r := Requirement{Name: "tool", Binaries: []string{"other", "tool"}, VersionArgs: []string{"--version"}}
	if d := Detect(context.Background(), r, look, ver); !d.Met || d.Path != "/usr/bin/tool" || d.Version != "1.4.2" {
		t.Fatalf("found %+v", d)
	}
	r.MinVersion = "1.10"
	if d := Detect(context.Background(), r, look, ver); d.Met || !strings.Contains(d.Problem, "older than 1.10") {
		t.Fatalf("old %+v", d)
	}
	if d := Detect(context.Background(), Requirement{Name: "x", Binaries: []string{"x"}}, look, ver); d.Met || !strings.Contains(d.Problem, "not on PATH") {
		t.Fatalf("missing %+v", d)
	}
	if Compare("1.10.0", "1.9") != 1 || Compare("2", "2.0.0") != 0 || Compare("0.9", "1") != -1 {
		t.Fatal("compare")
	}
}

// A device is found by its path, and nobody is told to install it on PATH.
func TestDetectDevice(t *testing.T) {
	dev := filepath.Join(t.TempDir(), "kvm")
	r := Requirement{Name: "KVM", Paths: []string{dev}, Recipes: []Recipe{{ID: "a", Command: "true"}}}
	look := func(string) (string, error) { return "", os.ErrNotExist }
	if f := Detect(t.Context(), r, look, nil); f.Met || !strings.Contains(f.Problem, "has no "+dev) || strings.Contains(f.Problem, "PATH") {
		t.Fatalf("%+v", f)
	}
	if err := os.WriteFile(dev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if f := Detect(t.Context(), r, look, nil); !f.Met || f.Path != dev {
		t.Fatalf("%+v", f)
	}
	if bad := Lint([]Requirement{r}); len(bad) != 0 {
		t.Fatal(bad)
	}
}

func TestFixAndLint(t *testing.T) {
	r := Requirement{Name: "tool", Binaries: []string{"tool"}, DocsURL: "https://example.com/install", Recipes: []Recipe{
		{ID: "apt", Label: "Debian", OS: []string{"debian"}, Manager: "apt-get", NeedsRoot: true, Command: "sudo apt-get update && sudo apt-get install -y tool"},
	}}
	if got := r.FixFor(HostFacts{OSID: "debian"}); got != "Install it as root (Debian): sudo apt-get update && sudo apt-get install -y tool (other systems: https://example.com/install)" {
		t.Fatalf("fix %q", got)
	}
	if got := r.FixFor(HostFacts{OSID: "alpine"}); !strings.Contains(got, "https://example.com/install") {
		t.Fatalf("no recipe fits: %q", got)
	}
	bad := []Requirement{{Name: "x", Binaries: []string{"x"}, Recipes: []Recipe{{ID: "a", Command: "sudo x"}, {ID: "a", Command: "y"}, {ID: "b", Command: "y\nz"}}}}
	if n := len(Lint(bad)); n != 3 {
		t.Fatalf("lint found %d problems, want 3: %v", n, Lint(bad))
	}
	if Lint([]Requirement{r}) != nil {
		t.Fatalf("lint: %v", Lint([]Requirement{r}))
	}
}
