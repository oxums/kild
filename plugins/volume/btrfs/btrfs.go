// Package btrfs is v/btrfs: copy-on-write volumes on a btrfs filesystem, with
// snapshots (docs/24-p2-storage.md "Volume snapshots"), built on plugins/volume/cow.
//
// Each volume's data is a subvolume at <root>/<id>/data; a snapshot is a
// read-only snapshot of it at <root>/<snapshotDirName>/<id>; Clone and Restore
// are writable snapshots of a snapshot, which on btrfs are always independent
// (btrfs-subvolume(8)). Sizes are enforced with qgroup limits when
// enableQuotas is on (btrfs-qgroup(8)); otherwise they are advisory and usage
// is measured by walking the volume. Same approach as Docker's btrfs storage
// driver and snapper.
package btrfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "v/btrfs"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	cow.Common
	EnableQuotas    bool   `json:"enableQuotas"`
	SnapshotDirName string `json:"snapshotDirName"`
}

var instanceSchema = cow.Schema("Btrfs volumes",
	"A directory on a mounted btrfs filesystem; volumes are subvolumes under it. Created if missing. Empty: volumes in the component's state directory (under the agent, /var/lib/kild-agent/volumes), which must then be on btrfs.",
	`"enableQuotas": {"type": "boolean", "default": false, "title": "Enforce sizes (quotas)",
      "description": "Turns on btrfs quota groups for the whole filesystem (btrfs quota enable) and limits each volume to its size. Quota accounting slows down snapshot deletion and writes on filesystems with many snapshots; off, sizes are shown and alerted on but not enforced.",
      "x-ui": {"group": "Storage", "order": 6}},
    "snapshotDirName": {"type": "string", "default": ".snapshots", "pattern": "^\\.[A-Za-z0-9._-]{1,63}$", "title": "Snapshot directory",
      "description": "Directory under the volume directory that holds snapshot subvolumes. Starts with a dot so it is never taken for a volume. Existing snapshots stay where they were taken.",
      "x-ui": {"group": "Advanced", "order": 2, "advanced": true}}`)

// New is v/btrfs's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return cow.New(cow.Options{ID: ID, DisplayName: "Btrfs volumes", Schema: instanceSchema, Open: open, Requirements: []require.Requirement{hostreq.Btrfs},
		Description: "Volumes as btrfs subvolumes on this node, with instant snapshots, clones and restores. Sizes are enforced when quotas are on. Needs btrfs-progs and a btrfs filesystem."})(env)
}

var snapDirPattern = regexp.MustCompile(`^\.[A-Za-z0-9._-]{1,63}$`)

func installFix() string { return hostreq.Btrfs.Fix() }

func open(ctx context.Context, env *sdk.Env, c cow.Common, raw json.RawMessage) (cow.Backend, error) {
	cfg, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("v/btrfs needs Linux with a btrfs filesystem; this node runs %s. Use v/dir (or v/fake in dev mode) here", runtime.GOOS)
	}
	if cfg.SnapshotDirName == "" {
		cfg.SnapshotDirName = ".snapshots"
	}
	if !snapDirPattern.MatchString(cfg.SnapshotDirName) {
		return nil, fmt.Errorf("snapshotDirName %q must start with a dot and use only letters, digits, '.', '_' or '-', e.g. .snapshots", cfg.SnapshotDirName)
	}
	b := &backend{root: c.Root, snaps: filepath.Join(c.Root, cfg.SnapshotDirName), quotas: cfg.EnableQuotas, run: cow.Exec(c.CommandTimeout())}
	if err := b.tools(ctx); err != nil {
		return nil, err
	}
	// Check the filesystem before creating anything, so a wrong root leaves no directory behind.
	existing := c.Root
	for {
		if _, err := os.Stat(existing); err == nil || filepath.Dir(existing) == existing {
			break
		}
		existing = filepath.Dir(existing)
	}
	if err := onBtrfs(existing, c.Root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(c.Root, 0o711); err != nil {
		return nil, fmt.Errorf("create the volume directory %s: %w", c.Root, err)
	}
	if err := onBtrfs(c.Root, c.Root); err != nil {
		return nil, err
	}
	if b.quotas {
		if _, err := b.run(ctx, "btrfs", "quota", "enable", c.Root); err != nil {
			return nil, fmt.Errorf("turn on btrfs quotas for %s: %w. Run it by hand to see why (sudo btrfs quota enable %s), or set enableQuotas to false to keep sizes advisory", c.Root, err, c.Root)
		}
	} else {
		env.Logger.Info("btrfs quotas are off: volume sizes are advisory (set enableQuotas to enforce them)")
	}
	return b, nil
}

type backend struct {
	root, snaps string
	quotas      bool
	run         cow.Runner
}

func (b *backend) tools(ctx context.Context) error {
	if _, err := b.run(ctx, "btrfs", "--version"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("the btrfs command is missing. %s; then reconfigure this instance", installFix())
		}
		return fmt.Errorf("btrfs --version failed: %w. Reinstall btrfs-progs. %s", err, installFix())
	}
	return nil
}

// onBtrfs checks that path's filesystem is btrfs; root names the configured directory in the fix.
func onBtrfs(path, root string) error {
	kind, err := fsType(path)
	if err != nil {
		return fmt.Errorf("check the filesystem of %s: %w", path, err)
	}
	if kind == "btrfs" {
		return nil
	}
	return fmt.Errorf("the volume directory %s is on %s, not btrfs: mount a btrfs filesystem there, e.g. sudo mkfs.btrfs /dev/sdX && sudo mount /dev/sdX %s "+
		"(this erases /dev/sdX). To try it out on a file instead: sudo truncate -s 20G /var/lib/kild-btrfs.img && sudo mkfs.btrfs /var/lib/kild-btrfs.img && "+
		"sudo mkdir -p %s && sudo mount -o loop /var/lib/kild-btrfs.img %s (add it to /etc/fstab to keep it after a reboot). Or use v/dir, which works on any filesystem",
		root, kind, root, root, root)
}

func (b *backend) Check(ctx context.Context) error {
	if err := b.tools(ctx); err != nil {
		return err
	}
	return onBtrfs(b.root, b.root)
}

func (b *backend) Quota() bool { return b.quotas }

func (b *backend) Free(context.Context) (uint64, bool) { return cow.StatfsFree(b.root) }

func (b *backend) Total(context.Context) uint64 { return cow.StatfsTotal(b.root) }

func (b *backend) limit(ctx context.Context, path string, size uint64) error {
	if !b.quotas {
		return nil
	}
	if _, err := b.run(ctx, "btrfs", "qgroup", "limit", strconv.FormatUint(size, 10), path); err != nil {
		return fmt.Errorf("limit %s to %d bytes: %w", path, size, err)
	}
	return nil
}

func (b *backend) CreateData(ctx context.Context, _, path string, size uint64) error {
	if _, err := b.run(ctx, "btrfs", "subvolume", "create", path); err != nil {
		return err
	}
	return b.limit(ctx, path, size)
}

// remove deletes a subvolume, or a plain directory a crashed run left; missing is fine.
func (b *backend) remove(ctx context.Context, path string) error {
	sub, err := isSubvolume(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !sub:
		return os.RemoveAll(path)
	}
	if _, err := b.run(ctx, "btrfs", "subvolume", "delete", path); err != nil {
		if strings.Contains(cow.Stderr(err), "Directory not empty") {
			return fmt.Errorf("%w. %s contains other subvolumes (made inside the volume); delete those first: sudo btrfs subvolume list -o %s", err, path, path)
		}
		return err
	}
	if b.quotas {
		_, _ = b.run(ctx, "btrfs", "qgroup", "clear-stale", b.root) // best effort: a deleted subvolume leaves its qgroup behind
	}
	return nil
}

func (b *backend) DeleteData(ctx context.Context, _, path string, _ bool) error {
	return b.remove(ctx, path) // its snapshots are subvolumes of their own, and stay
}

func (b *backend) SetSize(ctx context.Context, _, path string, size uint64) error {
	return b.limit(ctx, path, size)
}

func (b *backend) Usage(ctx context.Context, _, path string) (uint64, bool, error) {
	if !b.quotas {
		return 0, false, nil
	}
	out, err := b.run(ctx, "btrfs", "qgroup", "show", "-f", "--raw", path)
	if err != nil {
		return 0, false, err
	}
	rfer, ok := parseQgroupRfer(out)
	return rfer, ok, nil // not found (quota rescan still running): walk instead
}

// parseQgroupRfer reads the referenced bytes of the level-0 qgroup from
// `btrfs qgroup show -f --raw` (columns: qgroupid rfer excl [path]).
func parseQgroupRfer(out []byte) (uint64, bool) {
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && strings.HasPrefix(f[0], "0/") {
			if n, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func (b *backend) snapPath(snapID, ref string) string {
	if ref != "" {
		return ref
	}
	return filepath.Join(b.snaps, snapID)
}

func (b *backend) Snapshot(ctx context.Context, _, path, snapID string) (string, error) {
	if err := os.MkdirAll(b.snaps, 0o700); err != nil {
		return "", err
	}
	dst := b.snapPath(snapID, "")
	if _, err := b.run(ctx, "btrfs", "subvolume", "snapshot", "-r", path, dst); err != nil {
		return "", err
	}
	return dst, nil
}

func (b *backend) DeleteSnapshot(ctx context.Context, snapID, ref string) error {
	p := b.snapPath(snapID, ref)
	if !dir.ValidID(filepath.Base(p)) || !strings.HasPrefix(p, b.root+string(filepath.Separator)) {
		return fmt.Errorf("snapshot %s points at %s, outside %s: its record was edited by hand; delete %s yourself if it is really a snapshot", snapID, p, b.root, p)
	}
	return b.remove(ctx, p)
}

func (b *backend) Live(_ context.Context, recs []*cow.Record) (map[string]cow.Sizes, error) {
	out := map[string]cow.Sizes{}
	for _, r := range recs {
		if sub, err := isSubvolume(b.snapPath(r.SnapshotID, r.Ref)); err == nil && sub {
			out[r.SnapshotID] = cow.Sizes{} // shortcut: sizes come from the record; ask qgroups per snapshot if the UI needs exclusive bytes
		}
	}
	return out, nil
}

func (b *backend) Clone(ctx context.Context, rec *cow.Record, _, path string, size uint64, _ bool) error {
	if _, err := b.run(ctx, "btrfs", "subvolume", "snapshot", b.snapPath(rec.SnapshotID, rec.Ref), path); err != nil {
		return err
	}
	return b.limit(ctx, path, size)
}
