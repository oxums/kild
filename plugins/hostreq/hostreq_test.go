package hostreq

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/sdk/go/require"
)

var all = []require.Requirement{Containerd, OCIRuntime, Runsc, Qemu, Nixpacks, Git, GitLFS, SSH, UIDMap, IPRoute, NFTables, WireGuard, NFS, ZFS, Btrfs, Cloudflared, Nginx, Traefik, Envoy, Deno, Workerd, Incus, NVIDIADriver, NVIDIAToolkit, AMDDriver, AMDNewer, IntelDriver}

func TestDeclarationsLint(t *testing.T) {
	for _, p := range require.Lint(all) {
		t.Error(p)
	}
}

// The recipe each common host gets: RHEL-family before Fedora, Ubuntu before Debian.
func TestChosenPerHost(t *testing.T) {
	deb := require.HostFacts{GOOS: "linux", Arch: "amd64", OSID: "debian", Managers: []string{"apt-get", "curl"}}
	ubu := require.HostFacts{GOOS: "linux", Arch: "amd64", OSID: "ubuntu", OSLike: []string{"debian"}, Managers: []string{"apt-get", "curl"}}
	rocky := require.HostFacts{GOOS: "linux", Arch: "amd64", OSID: "rocky", OSLike: []string{"rhel", "centos", "fedora"}, Managers: []string{"dnf", "curl"}}
	alpine := require.HostFacts{GOOS: "linux", Arch: "arm64", OSID: "alpine", Managers: []string{"apk", "curl"}}
	mac := require.HostFacts{GOOS: "darwin", Arch: "arm64", OSID: "macos", Managers: []string{"brew", "curl"}}
	for _, c := range []struct {
		r    require.Requirement
		f    require.HostFacts
		want string
	}{
		{Runsc, deb, "apt"}, {Runsc, alpine, "binary"}, {Containerd, rocky, "dnf-rhel"}, {Containerd, ubu, "apt"},
		{ZFS, ubu, "apt-ubuntu"}, {ZFS, deb, "apt"}, {ZFS, rocky, "dnf-rhel"}, {Nixpacks, mac, "brew"}, {Nixpacks, deb, "script-user"},
		{Deno, alpine, "apk"}, {Git, mac, "brew"}, {Btrfs, rocky, "dnf-epel"}, {Incus, ubu, "apt"}, {Incus, rocky, "dnf-rhel"},
		{NVIDIADriver, ubu, "apt-ubuntu"}, {NVIDIADriver, deb, "apt"}, {NVIDIADriver, rocky, "dnf-rhel"}, {NVIDIADriver, alpine, ""}, {NVIDIAToolkit, ubu, "apt"}, {NVIDIAToolkit, rocky, "dnf"},
		{AMDDriver, ubu, "apt-ubuntu"}, {AMDDriver, deb, "apt"}, {AMDNewer, ubu, "apt-ubuntu"}, {AMDNewer, deb, "apt"}, {AMDNewer, rocky, "dnf"}, {IntelDriver, rocky, "dnf-rhel"}, {IntelDriver, alpine, "apk"},
	} {
		if _, got := require.Choose(c.r.Recipes, c.f); got != c.want {
			t.Errorf("%s on %s: chose %q, want %q", c.r.Name, c.f.OSID, got, c.want)
		}
	}
	if fix := Runsc.FixFor(deb); !strings.Contains(fix, "gvisor.dev/archive.key") || !strings.Contains(fix, "apt-get install -y runsc") {
		t.Errorf("runsc fix is not the full repository command: %s", fix)
	}
}
