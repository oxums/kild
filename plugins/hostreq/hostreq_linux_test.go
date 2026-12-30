package hostreq

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/sdk/go/require"
)

// asRoot runs the command Kild shows on Debian and returns what it would have done
// as root: its sudo only writes that down.
func asRoot(t *testing.T, r require.Requirement, kernel string, hasList bool) (did string, err error) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "did")
	update := "0"
	if !hasList {
		update = "100"
	}
	for name, text := range map[string]string{
		"sudo":  `echo "$*" >>` + log + "\ncase \"$1 $2\" in 'apt-get update') exit " + update + ";; tee*) cat >/dev/null;; esac",
		"uname": `[ "$1" = -m ] && echo x86_64 || echo ` + kernel,
		"dpkg":  "echo amd64", "curl": ":",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil { //nolint:gosec // programs for this test
			t.Fatal(err)
		}
	}
	choices, _ := require.Choose(r.Recipes, require.HostFacts{GOOS: "linux", Arch: "amd64", OSID: "debian", Managers: []string{"apt-get"}})
	cmd := exec.Command("sh", "-c", choices[0].Command) //nolint:gosec // Kild's own command, without root
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		t.Logf("%s: %s", r.Name, out)
	}
	data, _ := os.ReadFile(log)
	return string(data), err
}

// A Proxmox host says that it is Debian. What Debian has for a card would take the
// place of its kernel there.
func TestProxmoxGPU(t *testing.T) {
	for _, c := range []struct {
		r           require.Requirement
		pve, debian string
	}{
		{NVIDIADriver, "proxmox-headers-6.8.12-1-pve\n", "linux-headers-6.1.0-42-amd64\n"},
		{AMDDriver, "libdrm-common pci.ids pve-firmware\n", "libdrm-common pci.ids firmware-amd-graphics\n"},
		{IntelDriver, "libdrm-common pci.ids pve-firmware\n", "libdrm-common pci.ids firmware-"},
		{AMDNewer, "install -y proxmox-kernel-6.14\nreboot\n", "-backports linux-image-amd64\nreboot\n"},
	} {
		if did, err := asRoot(t, c.r, "6.8.12-1-pve", true); err != nil || !strings.Contains(did, c.pve) || strings.Contains(did, c.debian) {
			t.Errorf("%s on Proxmox: %v\n%s", c.r.Name, err, did)
		}
		if did, err := asRoot(t, c.r, "6.1.0-42-amd64", true); err != nil || !strings.Contains(did, c.debian) || strings.Contains(did, "proxmox") || strings.Contains(did, "pve") {
			t.Errorf("%s on Debian: %v\n%s", c.r.Name, err, did)
		}
	}
	// Debian 11 has no such list of packages any more. If it stayed, no later apt-get update would work.
	if did, err := asRoot(t, AMDNewer, "5.10.0-36-amd64", false); err == nil || !strings.HasSuffix(did, "rm /etc/apt/sources.list.d/kild-backports.list\n") {
		t.Errorf("without the list: %v\n%s", err, did)
	}
}
