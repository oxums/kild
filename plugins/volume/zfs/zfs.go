// Package zfs is v/zfs: copy-on-write volumes as ZFS datasets, with
// snapshots (docs/24-p2-storage.md "Volume snapshots"), built on plugins/volume/cow.
//
// A volume is the dataset <parentDataset>/<id> mounted at <root>/<id>/data,
// limited with refquota (zfsprops(7)). A snapshot is <dataset>@<snapshot id>.
// Clone is `zfs clone` (the snapshot is pinned while the clone lives); Restore
// is clone then `zfs promote`, which makes the new volume independent (the
// snapshot and older ones move to it, zfs-promote(8)). Deleting a snapshot
// that clones depend on defers it (`zfs destroy -d`, zfs-destroy(8)): it
// lives on for them and disappears from ListSnapshots. ZFS snapshots die with
// their dataset, so deleting a volume that has snapshots is refused unless
// deleteSnapshotsWithVolume is on; clones that depend on it are promoted
// first, so they survive. Every listing uses `-H -p` parseable output.
// Docker's zfs storage driver uses the same dataset/clone layout.
package zfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "v/zfs"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	cow.Common
	ParentDataset             string `json:"parentDataset"`
	CreateParent              bool   `json:"createParent"`
	DeleteSnapshotsWithVolume bool   `json:"deleteSnapshotsWithVolume"`
}

var instanceSchema = cow.Schema("ZFS volumes",
	"Where volume datasets are mounted (<root>/<volume>/data). Empty: the component's state directory (under the agent, /var/lib/kild-agent/volumes).",
	`"parentDataset": {"type": "string", "default": "", "pattern": "^([A-Za-z0-9][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*)?$", "title": "Parent dataset",
      "description": "Volumes are created as datasets under this one, e.g. tank/kild. Required.", "x-ui": {"group": "Storage", "order": 0, "placeholder": "tank/kild"}},
    "createParent": {"type": "boolean", "default": false, "title": "Create the parent dataset",
      "description": "Create the parent dataset (zfs create -p) if it does not exist. The pool must exist.", "x-ui": {"group": "Storage", "order": 6}},
    "deleteSnapshotsWithVolume": {"type": "boolean", "default": false, "title": "Delete snapshots with their volume",
      "description": "ZFS snapshots live inside their volume's dataset. Off: deleting a volume that has snapshots is refused until they are deleted. On: they are deleted with it (volumes cloned from them are kept).",
      "x-ui": {"group": "Storage", "order": 7}}`)

// New is v/zfs's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return cow.New(cow.Options{ID: ID, DisplayName: "ZFS volumes", Schema: instanceSchema, Open: open, Requirements: []require.Requirement{hostreq.ZFS},
		Description: "Volumes as ZFS datasets on this node, with instant snapshots, clones and restores, and enforced sizes (refquota). Needs zfsutils and the zfs kernel module."})(env)
}

var datasetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)

func installFix() string { return hostreq.ZFS.Fix() }

func open(ctx context.Context, _ *sdk.Env, c cow.Common, raw json.RawMessage) (cow.Backend, error) {
	cfg, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("v/zfs needs Linux with OpenZFS; this node runs %s. Use v/dir (or v/fake in dev mode) here", runtime.GOOS)
	}
	b := newBackend(cfg, c.Root, cow.Exec(c.CommandTimeout()))
	return b, b.setup(ctx, cfg.CreateParent)
}

type backend struct {
	parent, root string
	deleteSnaps  bool
	run          cow.Runner
	// host probes, replaced in tests
	look      func(string) (string, error)
	readFile  func(string) ([]byte, error)
	fileExist func(string) bool
}

func newBackend(cfg Config, root string, run cow.Runner) *backend {
	return &backend{parent: cfg.ParentDataset, root: root, deleteSnaps: cfg.DeleteSnapshotsWithVolume, run: run,
		look: exec.LookPath, readFile: os.ReadFile, fileExist: func(p string) bool { _, err := os.Stat(p); return err == nil }}
}

func (b *backend) ds(id string) string { return b.parent + "/" + id }

// host checks the kernel module (first: without it the tools are no use), then the tools.
func (b *backend) host() error {
	if err := b.module(); err != nil {
		return err
	}
	for _, tool := range []string{"zfs", "zpool"} {
		if _, err := b.look(tool); err != nil {
			return fmt.Errorf("the %s command is missing. %s; then reconfigure this instance", tool, installFix())
		}
	}
	return nil
}

func (b *backend) module() error {
	if b.fileExist("/sys/module/zfs") || b.fileExist("/dev/zfs") {
		return nil
	}
	if fsys, _ := b.readFile("/proc/filesystems"); strings.Contains(string(fsys), "\tzfs\n") {
		return nil
	}
	rel, _ := b.readFile("/proc/sys/kernel/osrelease")
	if r := strings.ToLower(string(rel)); strings.Contains(r, "microsoft") || strings.Contains(r, "wsl") {
		return fmt.Errorf("this kernel has no zfs module (WSL2's default kernel %s does not ship one): build a custom WSL kernel with ZFS or run on a Linux host. Use v/btrfs or v/dir here instead", strings.TrimSpace(string(rel)))
	}
	return errors.New("the zfs kernel module is not loaded: sudo modprobe zfs. If modprobe says the module is not found, install it for this kernel (Ubuntu: sudo apt-get install -y zfsutils-linux; others: zfs-dkms or your distro's zfs kmod package) and reboot if a new kernel came with it")
}

func missing(err error) bool { return strings.Contains(cow.Stderr(err), "does not exist") }

func (b *backend) parentExists(ctx context.Context) (bool, error) {
	_, err := b.run(ctx, "zfs", "list", "-H", "-p", "-o", "name", b.parent)
	if missing(err) {
		return false, nil
	}
	return err == nil, err
}

func (b *backend) setup(ctx context.Context, createParent bool) error {
	if b.parent == "" {
		return errors.New("parentDataset is empty: set it to the dataset volumes go under, e.g. tank/kild (list pools with: sudo zpool list)")
	}
	if !datasetPattern.MatchString(b.parent) {
		return fmt.Errorf("parentDataset %q is not a ZFS dataset name: use pool/path, e.g. tank/kild", b.parent)
	}
	if err := b.host(); err != nil {
		return err
	}
	ok, err := b.parentExists(ctx)
	if err != nil {
		return fmt.Errorf("check the parent dataset %s: %w", b.parent, err)
	}
	if ok {
		return nil
	}
	if !createParent {
		return fmt.Errorf("the parent dataset %s does not exist: create it with sudo zfs create -p %s, or turn on createParent", b.parent, b.parent)
	}
	if _, err := b.run(ctx, "zfs", "create", "-p", b.parent); err != nil {
		pool, _, _ := strings.Cut(b.parent, "/")
		if strings.Contains(cow.Stderr(err), "no such pool") {
			return fmt.Errorf("create %s: the pool %s does not exist: create it first, e.g. sudo zpool create %s /dev/sdX (erases /dev/sdX); list pools with sudo zpool list", b.parent, pool, pool)
		}
		return fmt.Errorf("create the parent dataset: %w", err)
	}
	return nil
}

func (b *backend) Check(ctx context.Context) error {
	if err := b.host(); err != nil {
		return err
	}
	if ok, err := b.parentExists(ctx); err != nil || !ok {
		return fmt.Errorf("the parent dataset %s is gone (pool exported or destroyed?): check sudo zpool status and sudo zfs list %s (%v)", b.parent, b.parent, err)
	}
	return nil
}

func (b *backend) Quota() bool { return true }

// get reads one numeric property of a dataset.
func (b *backend) get(ctx context.Context, prop, dataset string) (uint64, error) {
	out, err := b.run(ctx, "zfs", "list", "-H", "-p", "-o", prop, dataset)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
}

func (b *backend) Free(ctx context.Context) (uint64, bool) {
	n, err := b.get(ctx, "available", b.parent)
	return n, err == nil
}

// Total is what Free is a part of: the pool, whose space all datasets share. A
// quota on Kild's dataset lowers Free, and then it is what that one can hold:
// against the size of the pool it would look full from the start.
func (b *backend) Total(ctx context.Context) uint64 {
	pool, _, _ := strings.Cut(b.parent, "/")
	out, err := b.run(ctx, "zfs", "list", "-H", "-p", "-o", "used,available", pool, b.parent) // in the order of their names
	if err != nil {
		return 0
	}
	var total, least uint64
	for line := range strings.Lines(string(out)) {
		var used, free uint64
		if _, err := fmt.Sscan(line, &used, &free); err != nil {
			return 0
		}
		if total == 0 || free < least {
			total, least = used+free, free
		}
	}
	return total
}

func size(n uint64) string { return "refquota=" + strconv.FormatUint(n, 10) }

func (b *backend) CreateData(ctx context.Context, id, path string, n uint64) error {
	_, err := b.run(ctx, "zfs", "create", "-o", "mountpoint="+path, "-o", size(n), b.ds(id))
	if strings.Contains(cow.Stderr(err), "already exists") {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the dataset %s already exists but is not a volume of this instance: rename it (sudo zfs rename %s <new name>) or destroy it if it is junk (sudo zfs destroy -r %s)", b.ds(id), b.ds(id), b.ds(id)))
	}
	return err
}

// Mount: an empty folder in the dataset's place looks like a volume that lost its data.
func (b *backend) Mount(ctx context.Context, id, path string) error {
	ds := b.ds(id)
	out, err := b.run(ctx, "zfs", "list", "-H", "-p", "-o", "mounted", ds)
	if missing(err) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the dataset %s, which holds the data of volume %s, is gone. Nothing starts without it: look for it with sudo zfs list -r %s and sudo zpool history, or restore a backup", ds, id, b.parent))
	}
	if err != nil || strings.TrimSpace(string(out)) == "yes" {
		return err
	}
	if files, err := os.ReadDir(path); err == nil && len(files) > 0 { // mounting would hide them
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the dataset %s, which holds the data of volume %s, is not mounted, and files were written in its place meanwhile. Kild does not choose between them. "+
				"Keep those files aside and mount the data: sudo mv %s %s.beside && sudo zfs mount %s. Then deploy again, and copy over what you need from %s.beside", ds, id, path, path, ds, path))
	}
	if _, err := b.run(ctx, "zfs", "mount", ds); err != nil && !strings.Contains(cow.Stderr(err), "already mounted") {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the data of volume %s is not mounted, and the service would start with an empty folder: %w. If the dataset is encrypted, load its key first: sudo zfs load-key -r %s. Then deploy again", id, err, b.parent))
	}
	return nil
}

type snap struct {
	name, dataset, id string
	used, refer       uint64
	deferred          bool
	clones            []string
}

// snapshots lists snapshots under dataset (-d 1: of that dataset only; else
// every volume's), oldest first.
func (b *backend) snapshots(ctx context.Context, dataset string, depth1 bool) ([]snap, error) {
	args := []string{"list", "-H", "-p", "-t", "snapshot", "-o", "name,used,referenced,defer_destroy,clones", "-s", "createtxg"}
	if depth1 {
		args = append(args, "-d", "1")
	} else {
		args = append(args, "-r")
	}
	out, err := b.run(ctx, "zfs", append(args, dataset)...)
	if err != nil {
		if missing(err) {
			return nil, nil
		}
		return nil, err
	}
	var res []snap
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 5 {
			continue
		}
		ds, id, ok := strings.Cut(f[0], "@")
		if !ok || !dir.ValidID(id) {
			continue
		}
		s := snap{name: f[0], dataset: ds, id: id, deferred: f[3] == "on"}
		s.used, _ = strconv.ParseUint(f[1], 10, 64)
		s.refer, _ = strconv.ParseUint(f[2], 10, 64)
		if f[4] != "" && f[4] != "-" {
			s.clones = strings.Split(f[4], ",")
		}
		res = append(res, s)
	}
	return res, nil
}

// find locates a volume snapshot by id: a promote may have moved it to another volume's dataset.
func (b *backend) find(ctx context.Context, snapID string) (*snap, error) {
	all, err := b.snapshots(ctx, b.parent, false)
	if err != nil {
		return nil, err
	}
	for i, s := range all {
		if s.id == snapID && b.isVolume(s.dataset) {
			return &all[i], nil
		}
	}
	return nil, nil
}

func (b *backend) isVolume(dataset string) bool {
	id, ok := strings.CutPrefix(dataset, b.parent+"/")
	return ok && dir.ValidID(id)
}

func (b *backend) DeleteData(ctx context.Context, id, path string, keep bool) error {
	ds := b.ds(id)
	out, err := b.run(ctx, "zfs", "list", "-H", "-p", "-o", "mountpoint", ds)
	if missing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if mp := strings.TrimSpace(string(out)); mp != path {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the dataset %s is mounted at %s, not at %s, so it is not this volume's data; it was left alone. Rename or destroy it yourself if it is junk", ds, mp, path))
	}
	snaps, err := b.snapshots(ctx, ds, true)
	if err != nil {
		return err
	}
	var kept []string
	for _, s := range snaps {
		if !s.deferred {
			kept = append(kept, s.id)
		}
	}
	if len(kept) > 0 && (keep || !b.deleteSnaps) {
		hint := ""
		if !b.deleteSnaps {
			hint = ". To delete snapshots together with their volumes, turn on deleteSnapshotsWithVolume"
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s has snapshots (%s), and ZFS snapshots die with their volume: delete its snapshots first, or restore one into a new volume (which then keeps it)%s", id, strings.Join(kept, ", "), hint))
	}
	// Clones of its snapshots must outlive it: promote the clone of the newest such snapshot,
	// which moves that snapshot and every older one (and their clones' origins) to the clone.
	for i := len(snaps) - 1; i >= 0; i-- {
		if c := snaps[i].clones; len(c) > 0 {
			if _, err := b.run(ctx, "zfs", "promote", c[len(c)-1]); err != nil {
				return fmt.Errorf("move snapshot %s to the volume cloned from it before deleting %s: %w", snaps[i].id, id, err)
			}
			break
		}
	}
	if _, err := b.run(ctx, "zfs", "destroy", "-r", ds); err != nil {
		if strings.Contains(cow.Stderr(err), "busy") {
			return fmt.Errorf("%w. A process still uses %s (a container that did not stop, or a shell inside it): find it with sudo fuser -vm %s, stop it, and delete again", err, path, path)
		}
		return err
	}
	return nil
}

func (b *backend) SetSize(ctx context.Context, id, _ string, n uint64) error {
	_, err := b.run(ctx, "zfs", "set", size(n), b.ds(id))
	return err
}

func (b *backend) Usage(ctx context.Context, id, _ string) (uint64, bool, error) {
	n, err := b.get(ctx, "referenced", b.ds(id))
	return n, err == nil, err
}

func (b *backend) Snapshot(ctx context.Context, id, _, snapID string) (string, error) {
	name := b.ds(id) + "@" + snapID
	_, err := b.run(ctx, "zfs", "snapshot", name)
	return name, err
}

// SnapshotGroup: "Snapshots are created atomically", all in one transaction (zfs-snapshot(8)).
func (b *backend) SnapshotGroup(ctx context.Context, recs []*cow.Record) error {
	args := []string{"snapshot"}
	for _, r := range recs {
		args = append(args, b.ds(r.VolumeID)+"@"+r.SnapshotID)
	}
	if _, err := b.run(ctx, "zfs", args...); err != nil {
		return err
	}
	for i, r := range recs {
		r.Ref = args[i+1]
	}
	return nil
}

func (b *backend) DeleteSnapshot(ctx context.Context, snapID, _ string) error {
	s, err := b.find(ctx, snapID)
	if err != nil || s == nil || s.deferred {
		return err
	}
	_, err = b.run(ctx, "zfs", "destroy", "-d", s.name) // -d: with clones it lives on until they are gone
	return err
}

func (b *backend) Live(ctx context.Context, recs []*cow.Record) (map[string]cow.Sizes, error) {
	all, err := b.snapshots(ctx, b.parent, false)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, r := range recs {
		want[r.SnapshotID] = true
	}
	out := map[string]cow.Sizes{}
	for _, s := range all {
		if want[s.id] && !s.deferred && b.isVolume(s.dataset) {
			out[s.id] = cow.Sizes{Used: s.used, Referenced: s.refer}
		}
	}
	return out, nil
}

func (b *backend) Clone(ctx context.Context, rec *cow.Record, id, path string, n uint64, independent bool) error {
	s, err := b.find(ctx, rec.SnapshotID)
	if err != nil {
		return err
	}
	if s == nil {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("snapshot %s is gone from ZFS (destroyed outside Kild?)", rec.SnapshotID))
	}
	if _, err := b.run(ctx, "zfs", "clone", "-o", "mountpoint="+path, "-o", size(n), s.name, b.ds(id)); err != nil {
		return err
	}
	if !independent {
		return nil
	}
	if _, err := b.run(ctx, "zfs", "promote", b.ds(id)); err != nil {
		if _, derr := b.run(ctx, "zfs", "destroy", b.ds(id)); derr != nil {
			err = errors.Join(err, derr)
		}
		return fmt.Errorf("make the restored volume independent: %w", err)
	}
	return nil
}
