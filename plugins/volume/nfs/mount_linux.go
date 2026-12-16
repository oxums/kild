package nfs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// checkMounts: existing mode insists on a real mount point.
const checkMounts = true

func mountAt(mp string) (fstype, source string, ok bool) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", "", false
	}
	return parseMountinfo(string(data), mp)
}

// mountNFS runs mount(8), whose mount.nfs helper resolves the server and
// negotiates the protocol (nfs-common / nfs-utils).
func mountNFS(ctx context.Context, c Config, mp string) error {
	if _, err := exec.LookPath("mount.nfs"); err != nil {
		if _, err2 := os.Stat("/sbin/mount.nfs"); err2 != nil {
			return fmt.Errorf("the NFS client is not installed (no mount.nfs). Install it: apt-get install -y nfs-common (Debian/Ubuntu) or dnf install -y nfs-utils (Fedora/RHEL), then save these settings again")
		}
	}
	if err := os.MkdirAll(mp, 0o755); err != nil {
		return fmt.Errorf("create the mount point %s: %w", mp, err)
	}
	src := c.Server + ":" + c.Export
	out, err := exec.CommandContext(ctx, "mount", "-t", "nfs", "-o", mountOptions(c), src, mp).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return explainMount(src, mp, string(out), err)
	}
	return nil
}
