// Package nfs is v/nfs (docs/05-runtime-backends.md "Volumes", D92): volumes
// on an NFS export. It mounts the export once at its mount point (or uses a
// mount the admin manages) and keeps one subdirectory per volume there, with
// v/dir's layout and leases, the pattern of Kubernetes'
// nfs-subdir-external-provisioner and of Docker's local driver with type=nfs.
// c/container finds the volumes through its volumeRoots setting.
//
// No snapshots and no size quota: sizes are advisory and usage is measured
// by walking the data. Leases stay single writer (one workload per volume).
//
// A service can move to another machine without its volume being copied
// (capabilities.shared, D356): every machine with the same settings mounts the
// same export, so it sees the same files and the same meta.json, with the
// lease and the fence in it. That holds only when this driver does the
// mounting. In "existing" mode the setting is a local path, and nothing here
// says what is mounted there on another machine. Changes of meta.json then
// also take a lock at the NFS server; mounts whose options keep locks local
// (nolock, local_lock) do not count as shared. Copies (Export, Import) are off:
// to the same storage they would overwrite the source with itself.
package nfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "v/nfs"

func init() { sdk.Register(ID, New) }

// Config is v/nfs's own part of the instance config; v/dir's sizes and
// caches are read from the same object.
type Config struct {
	Mode           string  `json:"mode"` // mount | existing
	Server         string  `json:"server"`
	Export         string  `json:"export"`
	Version        string  `json:"version"`
	Options        string  `json:"options"`
	MountPoint     string  `json:"mountPoint"`
	MountTimeoutS  float64 `json:"mountTimeoutSeconds"`
	HealthTimeoutS float64 `json:"healthTimeoutSeconds"`
}

const nfsProps = `{
  "mode": {"type": "string", "default": "mount", "enum": ["mount", "existing"], "title": "Mount",
    "description": "mount: v/nfs mounts the export at the mount point itself. existing: the mount point is already an NFS mount you manage (/etc/fstab, autofs).", "x-ui": {"group": "NFS", "order": 1, "widget": "radio"}},
  "server": {"type": "string", "default": "", "title": "Server", "description": "Host name or address of the NFS server (mount mode).", "x-ui": {"group": "NFS", "order": 2, "placeholder": "nas.local"}},
  "export": {"type": "string", "default": "/", "pattern": "^/", "title": "Export", "description": "The exported path on the server; volumes are subdirectories of it.", "x-ui": {"group": "NFS", "order": 3, "placeholder": "/srv/kild"}},
  "version": {"type": "string", "default": "4.1", "enum": ["4.2", "4.1", "4.0", "3"], "title": "NFS version", "x-ui": {"group": "NFS", "order": 4}},
  "options": {"type": "string", "default": "hard,timeo=600,retrans=2,noresvport", "pattern": "^[A-Za-z0-9=,._:-]*$", "title": "Mount options",
    "description": "Comma separated, as in fstab; vers comes from NFS version. hard (default) never returns I/O errors to a program mid-write, it waits for the server; soft gives up after timeo×retrans.", "x-ui": {"group": "NFS", "order": 5, "advanced": true}},
  "mountPoint": {"type": "string", "default": "/var/lib/kild-agent/nfs", "title": "Mount point",
    "description": "Where the export is mounted on this node. c/container looks for volumes here (its volumeRoots setting lists it by default).", "x-ui": {"group": "NFS", "order": 6}},
  "mountTimeoutSeconds": {"type": "number", "default": 30, "minimum": 1, "maximum": 600, "title": "Mount timeout", "x-ui": {"group": "NFS", "order": 7, "unit": "s", "advanced": true}},
  "healthTimeoutSeconds": {"type": "number", "default": 5, "minimum": 0.5, "maximum": 300, "title": "Health check timeout", "description": "A hard mount blocks while the server is away; after this long the component reports the server unreachable.", "x-ui": {"group": "NFS", "order": 8, "unit": "s", "advanced": true}}
}`

var instanceSchema = func() []byte {
	var sc map[string]any
	if err := json.Unmarshal(dir.InstanceSchema(), &sc); err != nil {
		panic(err)
	}
	sc["title"] = "NFS volumes"
	props := sc["properties"].(map[string]any)
	delete(props, "root")
	delete(props, "projectIdBase") // project quotas do not apply over NFS
	for _, k := range []string{"transferChunkKiB", "importMaxFiles"} {
		delete(props, k) // nothing is copied
	}
	wait := props["transferWaitSeconds"].(map[string]any)
	wait["title"], wait["description"] = "Wait for another machine", "How long a change of a volume waits while another machine changes the same volume on the NFS server."
	var extra map[string]any
	if err := json.Unmarshal([]byte(nfsProps), &extra); err != nil {
		panic(err)
	}
	for k, v := range extra {
		props[k] = v
	}
	out, _ := json.Marshal(sc)
	return out
}()

// New is the Factory.
var New = dir.NewWith(dir.Options{ID: ID, DisplayName: "NFS volumes", Icon: "server",
	Description: "Volumes on an NFS export (a NAS or file server), one directory per volume. Data lives off this node; no snapshots or quotas.",
	Schema:      instanceSchema, Root: root, Health: health, Requirements: []require.Requirement{hostreq.NFS},
	Capabilities: func(c *volumev1.Capabilities) { c.SharedQuota, c.Transfer = false, false }, Shared: shared})

// shared says whether another machine with this config has the same volumes.
func shared(raw json.RawMessage) bool {
	c, err := decode(raw)
	if err != nil || c.Mode != "mount" {
		return false
	}
	for o := range strings.SplitSeq(c.Options, ",") {
		o = strings.TrimSpace(o)
		if o == "nolock" || strings.HasPrefix(o, "local_lock=") && o != "local_lock=none" {
			return false
		}
	}
	return true
}

func decode(raw json.RawMessage) (Config, error) {
	c, err := sdk.Decode[Config](raw)
	if c.Mode == "" {
		c.Mode = "mount"
	}
	if c.MountPoint == "" {
		c.MountPoint = "/var/lib/kild-agent/nfs"
	}
	return c, err
}

// root mounts the export (or checks the existing mount) and returns the mount point.
func root(ctx context.Context, raw json.RawMessage, _ string) (string, error) {
	c, err := decode(raw)
	if err != nil {
		return "", err
	}
	mp := filepath.Clean(c.MountPoint)
	if !filepath.IsAbs(mp) && !strings.HasPrefix(c.MountPoint, "/") {
		return "", fmt.Errorf("mount point %q must be an absolute path", c.MountPoint)
	}
	healthTimeouts.Store(mp, time.Duration(max(0.5, c.HealthTimeoutS)*float64(time.Second)))
	src := c.Server + ":" + c.Export
	fstype, source, mounted := mountAt(mp)
	switch {
	case c.Mode == "existing":
		if !mounted && checkMounts {
			return "", fmt.Errorf("%s is not a mount point. Mount the export there first (an /etc/fstab line: <server>:/<export> %s nfs4 hard,noresvport 0 0, then mount %s), or set the mount mode to mount and fill in the server", mp, mp, mp)
		}
		if mounted && !strings.HasPrefix(fstype, "nfs") {
			return "", fmt.Errorf("%s is a %s mount, not NFS; point mountPoint at the NFS mount", mp, fstype)
		}
	case strings.TrimSpace(c.Server) == "":
		return "", errors.New("no NFS server set: fill in server and export (or set the mount mode to existing for a mount you manage)")
	case mounted && source == src:
		// already ours: a restarted agent finds its mount
	case mounted:
		return "", fmt.Errorf("%s already has %s (%s) mounted, not %s. Unmount it (umount %s) or pick another mount point", mp, source, fstype, src, mp)
	default:
		tctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, c.MountTimeoutS)*float64(time.Second)))
		defer cancel()
		if err := mountNFS(tctx, c, mp); err != nil {
			return "", err
		}
	}
	return mp, nil
}

// health stats the mount point with a timeout: a hard mount blocks forever
// while the server is away.
func health(ctx context.Context, mp string) error {
	timeout := 5 * time.Second
	if v, ok := healthTimeouts.Load(mp); ok {
		timeout = v.(time.Duration)
	}
	done := make(chan error, 1)
	go func() {
		_, err := os.Stat(mp)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("NFS mount point %s: %w", mp, err)
		}
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("the NFS server behind %s has not answered for %s; workloads using its volumes are blocked until it comes back. Check the server and the network (port 2049)", mp, timeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// mountOptions are the -o options: vers first, then the admin's.
func mountOptions(c Config) string {
	opts := []string{"vers=" + firstOf(c.Version, "4.1")}
	for o := range strings.SplitSeq(c.Options, ",") {
		if o = strings.TrimSpace(o); o != "" && !strings.HasPrefix(o, "vers=") && !strings.HasPrefix(o, "nfsvers=") {
			opts = append(opts, o)
		}
	}
	return strings.Join(opts, ",")
}

// explainMount turns mount.nfs's error into what happened and the fix.
func explainMount(src, mp string, out string, err error) error {
	msg := strings.TrimSpace(out)
	low := strings.ToLower(msg)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("mounting %s timed out: the server did not answer. Check that it is up and that this node reaches it on port 2049 (nc -vz <server> 2049), or raise mountTimeoutSeconds", src)
	case strings.Contains(low, "access denied"):
		return fmt.Errorf("the NFS server refused %s (%s). Export it to this node: a line in the server's /etc/exports like `%s <this node's address>(rw,sync,no_subtree_check,no_root_squash)`, then exportfs -ra", src, msg, strings.SplitN(src, ":", 2)[1])
	case strings.Contains(low, "protocol not supported") || strings.Contains(low, "requested nfs version"):
		return fmt.Errorf("the server does not speak the NFS version asked for (%s). Pick another version in the v/nfs settings (4.0 or 3)", msg)
	case strings.Contains(low, "no route to host") || strings.Contains(low, "connection refused") || strings.Contains(low, "network is unreachable"):
		return fmt.Errorf("cannot reach the NFS server for %s (%s). Check the server address, that nfs-server runs there, and firewalls (TCP 2049)", src, msg)
	case strings.Contains(low, "bad option") || strings.Contains(low, "wrong fs type"):
		return fmt.Errorf("the kernel could not mount NFS (%s): install the NFS client: apt-get install -y nfs-common (Debian/Ubuntu) or dnf install -y nfs-utils (Fedora/RHEL)", msg)
	case strings.Contains(low, "does not exist") || strings.Contains(low, "no such file"):
		return fmt.Errorf("the server has no export %s (%s). List its exports with showmount -e <server>", src, msg)
	}
	return fmt.Errorf("mount %s on %s failed: %v: %s", src, mp, err, msg)
}

// healthTimeouts is healthTimeoutSeconds per mount point (set by root).
var healthTimeouts sync.Map

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseMountinfo finds the mount at mp in /proc/self/mountinfo text: its
// filesystem type and source. The last entry wins (mounts stack).
func parseMountinfo(text, mp string) (fstype, source string, ok bool) {
	for line := range strings.SplitSeq(text, "\n") {
		pre, post, found := strings.Cut(line, " - ")
		f := strings.Fields(pre)
		if !found || len(f) < 5 {
			continue
		}
		if strings.ReplaceAll(f[4], `\040`, " ") != mp {
			continue
		}
		g := strings.Fields(post)
		if len(g) >= 2 {
			fstype, source, ok = g[0], g[1], true
		}
	}
	return fstype, source, ok
}
