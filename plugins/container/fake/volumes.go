package fake

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Volume initialisation (D71, capabilities.volume_init), pretended: the
// first writable mount of a volume gives it to Mount.owner, else to the
// workload's user, as c/container does for a path the image doesn't have.
// The pretend shell then lets only that user (or root) write under the mount.
// The image's own user is the fake/imageUser hint ("1000:1000"; default root).

var ownerPattern = regexp.MustCompile(`^[0-9]{1,10}(:[0-9]{1,10})?$`)

// ids reads "uid" or "uid:gid"; a name is root for "root", else 1000.
func ids(s string) (uint32, uint32) {
	u, g, hasGid := strings.Cut(s, ":")
	num := func(x string) uint32 {
		if x == "" || x == "root" {
			return 0
		}
		n, err := strconv.ParseUint(x, 10, 32)
		if err != nil {
			return 1000
		}
		return uint32(n)
	}
	if !hasGid {
		g = u
	}
	return num(u), num(g)
}

// runAs is the user the pretend process runs as.
func (w *workload) runAs() (uint32, uint32) {
	u := w.spec.GetProcess().GetUser()
	if u == "" {
		u = w.hint("imageUser")
	}
	return ids(u)
}

func (w *workload) user() string {
	u, g := w.runAs()
	return fmt.Sprintf("%d:%d", u, g)
}

// initVolumes records the owner of volumes mounted writable for the first time. Callers hold b.mu.
func (b *backend) initVolumes(w *workload) {
	for _, m := range w.spec.Mounts {
		if m.ReadOnly || b.volumes[m.VolumeId] != "" {
			continue
		}
		owner := w.user()
		if m.Owner != "" {
			u, g := ids(m.Owner)
			owner = fmt.Sprintf("%d:%d", u, g)
		}
		b.volumes[m.VolumeId] = owner
	}
}

// canWrite says whether w's process may create p: outside volumes always
// (a pretend writable rootfs), inside one only as its owner or root.
func (b *backend) canWrite(w *workload, p string) (bool, string) {
	p = path.Clean(p)
	for _, m := range w.spec.Mounts {
		mp := path.Clean(m.Path)
		if p != mp && !strings.HasPrefix(p, mp+"/") {
			continue
		}
		if m.ReadOnly {
			return false, "Read-only file system"
		}
		uid, _ := w.runAs()
		if owner, _ := ids(b.volumes[m.VolumeId]); uid != 0 && uid != owner {
			return false, "Permission denied"
		}
	}
	return true, ""
}

func mountOwnerErr(m *containerv1.Mount) string {
	if m.Owner != "" && !ownerPattern.MatchString(m.Owner) {
		return "volume owner " + strconv.Quote(m.Owner) + " must be numeric: uid or uid:gid, like 1000 or 1000:1000"
	}
	return ""
}
