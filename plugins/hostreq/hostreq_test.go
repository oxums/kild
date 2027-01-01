package hostreq

import (
	"testing"

	"github.com/lu2000luk/kild/sdk/go/require"
)

var all = []require.Requirement{Containerd, OCIRuntime, Runsc, Qemu, Nixpacks, Git, GitLFS, SSH, UIDMap, IPRoute, NFTables, WireGuard, NFS, ZFS, Btrfs, Cloudflared, Nginx, Traefik, Envoy, Deno, Workerd, Incus, NVIDIADriver, NVIDIAToolkit, AMDDriver, AMDNewer, IntelDriver}

func TestDeclarationsLint(t *testing.T) {
	for _, p := range require.Lint(all) {
		t.Error(p)
	}
}
