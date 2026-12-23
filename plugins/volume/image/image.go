// Package image is v/image: volumes as ext4 disk images, for workloads with a
// kernel of their own (c/microvm, D357).
//
// Layout under the configured directory, as v/dir's:
//
//	<dir>/<volume id>/meta.json     spec, generation, lease (written atomically)
//	<dir>/<volume id>/volume.ext4   a sparse raw file, the guest's block device
//
// The host never mounts or reads a volume once a guest may have written to it.
// A guest is not trusted, and a crafted ext4 image attacks whoever parses it:
// the host's kernel, or e2fsprogs running as root. So mkfs.ext4 runs once, on
// the new and empty file, and nothing after it: no fsck, resize2fs, debugfs,
// tune2fs or loop mount. Three things follow:
//
//   - c/container cannot use these volumes, although a loop device would make
//     that easy. This is on purpose; v/dir is for containers.
//   - Files are reached through the running service, whose kernel is the
//     guest's own.
//   - Growing is only a longer file. The backend sees the new size and tells
//     the guest, which grows its filesystem while it is mounted. ext4 cannot
//     shrink while mounted, so volumes only grow.
//
// Single writer: the lease and the fence of v/dir (dir.Meta). There is no setting for the
// filesystem, since ext4 is the only one.
package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/cow"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const (
	ID = "v/image"
	// Kind is what GetCapabilities and every Volume say.
	Kind = "block"
	// Provides is the capability backends that attach block devices match on.
	Provides = "volume.block"

	diskName  = "volume.ext4"
	blockSize = 4096
	// align: a disk is whole sectors and an ext4 whole blocks; MiB are both, and readable.
	align = 1 << 20
)

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Dir            string  `json:"dir"`
	DefaultSizeGiB float64 `json:"defaultSizeGiB"`
	MinSizeMiB     float64 `json:"minSizeMiB"`
	MaxSizeGiB     float64 `json:"maxSizeGiB"`
	MinFreeGiB     float64 `json:"minFreeGiB"`
	BytesPerInode  int     `json:"bytesPerInode"`
	MkfsPath       string  `json:"mkfsPath"`
	// CommandTimeoutSeconds has the name cow.Exec's error tells people to raise.
	CommandTimeoutSeconds float64 `json:"commandTimeoutSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Disk image volumes",
  "properties": {
    "dir": {"type": "string", "default": "/var/lib/kild-agent/block-volumes", "minLength": 1, "title": "Volume directory",
      "description": "Where the disk images are stored. Its filesystem must support sparse files (ext4, XFS, btrfs and ZFS do).",
      "x-ui": {"group": "Storage", "order": 1}},
    "defaultSizeGiB": {"type": "number", "default": 10, "minimum": 0.01, "maximum": 1048576, "title": "Default size",
      "description": "Size of a volume created without one. It takes space on the disk only as it is filled, and can grow later.",
      "x-ui": {"group": "Storage", "order": 2, "unit": "GiB"}},
    "maxSizeGiB": {"type": "number", "default": 1024, "minimum": 0.01, "maximum": 1048576, "title": "Largest volume",
      "description": "Creating or growing a volume beyond this is refused. The filesystem has a limit of its own: 16 TiB for a file on ext4.",
      "x-ui": {"group": "Storage", "order": 3, "unit": "GiB"}},
    "minSizeMiB": {"type": "number", "default": 16, "minimum": 8, "maximum": 1048576, "title": "Smallest volume",
      "description": "ext4 needs room for its own tables, and below 8 MiB it has no journal and can lose data in a crash.",
      "x-ui": {"group": "Storage", "order": 4, "unit": "MiB", "advanced": true}},
    "minFreeGiB": {"type": "number", "default": 1, "minimum": 0, "maximum": 1048576, "title": "Free space floor",
      "description": "Create refuses new volumes when the disk has less free space than this.",
      "x-ui": {"group": "Storage", "order": 5, "unit": "GiB", "advanced": true}},
    "bytesPerInode": {"type": "integer", "default": 16384, "minimum": 4096, "maximum": 67108864, "title": "Bytes per file",
      "description": "A new volume has room for one file per this many bytes of its size. Lower it for millions of tiny files. Existing volumes keep theirs.",
      "x-ui": {"group": "Advanced", "order": 1, "unit": "B", "advanced": true}},
    "mkfsPath": {"type": "string", "default": "mkfs.ext4", "minLength": 1, "title": "mkfs.ext4",
      "description": "The program that makes the filesystem of a new volume: a name on PATH or a full path. It is part of e2fsprogs.",
      "x-ui": {"group": "Advanced", "order": 2, "advanced": true}},
    "commandTimeoutSeconds": {"type": "number", "default": 120, "minimum": 1, "maximum": 86400, "title": "Command timeout",
      "description": "Longest mkfs.ext4 may run before it is stopped and reported as stuck.",
      "x-ui": {"group": "Advanced", "order": 3, "unit": "s", "advanced": true}}
  }
}`)

// E2fsprogs has mkfs.ext4. Nearly every distribution installs it by default.
var E2fsprogs = require.Requirement{
	Name: "e2fsprogs", DocsURL: "https://e2fsprogs.sourceforge.net",
	Why:      "v/image makes the filesystem of a new volume with mkfs.ext4.",
	Binaries: []string{"mkfs.ext4"},
	Paths:    []string{"/sbin/mkfs.ext4", "/usr/sbin/mkfs.ext4"},
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: []string{"linux"}, Manager: "apt-get", NeedsRoot: true,
			Command: "sudo apt-get update && sudo apt-get install -y e2fsprogs"},
		{ID: "dnf", Label: "Fedora / RHEL", OS: []string{"fedora", "rhel", "centos", "rocky", "almalinux"}, GOOS: []string{"linux"}, Manager: "dnf", NeedsRoot: true,
			Command: "sudo dnf install -y e2fsprogs"},
		{ID: "apk", Label: "Alpine (as root)", OS: []string{"alpine"}, GOOS: []string{"linux"}, Manager: "apk", NeedsRoot: true, Command: "apk add e2fsprogs"},
		{ID: "pacman", Label: "Arch", OS: []string{"arch"}, GOOS: []string{"linux"}, Manager: "pacman", NeedsRoot: true,
			Command: "sudo pacman -S --needed --noconfirm e2fsprogs"},
	},
}

// DiskPath is a volume's disk image. id must pass dir.ValidID.
func DiskPath(root, id string) string { return filepath.Join(root, id, diskName) }

// host is what the driver asks of the machine; tests replace it.
type host struct {
	os        string
	run       func(timeout time.Duration) cow.Runner
	free      func(path string) (uint64, bool)
	allocated func(os.FileInfo) (uint64, bool)
	truncate  func(f *os.File, size int64) error
}

// New is v/image's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return newWith(env, host{os: runtime.GOOS, run: cow.Exec, free: cow.StatfsFree, allocated: allocated, truncate: (*os.File).Truncate})
}

func newWith(env *sdk.Env, h host) (*sdk.Plugin, error) {
	d := &driver{env: env, host: h}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "volume", Version: "0.1.0", DisplayName: "Disk image volumes", Icon: "hard-drive",
			DocsURL:     "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/microvms.mdx#volumes",
			Description: "Each volume is an ext4 disk of its own in one file, for microVMs. Sizes are enforced and grow while the service runs. No snapshots yet.",
			Contracts:   map[string][]string{"volume": {"1.0"}}, InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{Provides}, Requirements: []require.Requirement{E2fsprogs},
		},
		Configure: d.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(volumev1connect.NewVolumeServiceHandler(d, opts...))
		},
		Health: d.health,
	}, nil
}

type driver struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	env  *sdk.Env
	host host

	making sync.Mutex // held while a new volume is made, before mu
	mu     sync.Mutex // serialises every other change; the files are the truth
	cfg    *Config    // nil: not configured yet
}

func gib(f float64) uint64 { return uint64(f * (1 << 30)) }

// sizeText is a size for people.
func sizeText(n uint64) string {
	f, unit := float64(n)/(1<<20), "MiB"
	for _, next := range []string{"GiB", "TiB"} {
		if f >= 1024 {
			f, unit = f/1024, next
		}
	}
	return strconv.FormatFloat(math.Round(f*100)/100, 'f', -1, 64) + " " + unit
}

// ---- configuration ----

func (d *driver) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return err
	}
	if d.host.os != "linux" {
		return fmt.Errorf("v/image needs Linux: its volumes are disks for microVMs, which need KVM, and this node runs %s. Use v/dir here", d.host.os)
	}
	if !filepath.IsAbs(c.Dir) {
		return fmt.Errorf("the volume directory %q must be an absolute path, e.g. /var/lib/kild-agent/block-volumes (setting dir)", c.Dir)
	}
	if def, low, high := gib(c.DefaultSizeGiB), minSize(c), gib(c.MaxSizeGiB); def < low || def > high {
		return fmt.Errorf("the default size of %s is outside the allowed sizes, %s to %s: change defaultSizeGiB, minSizeMiB or maxSizeGiB", sizeText(def), sizeText(low), sizeText(high))
	}
	if err := d.checkMkfs(ctx, c); err != nil {
		return err
	}
	d.making.Lock() // sweep would delete what is being made
	defer d.making.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return fmt.Errorf("the volume directory %s could not be made: %w. v/image runs under the kild agent (root): set dir to a directory on a writable disk", c.Dir, err)
	}
	if err := d.probe(c.Dir); err != nil {
		return err
	}
	d.sweep(c.Dir)
	d.cfg = &c
	d.env.Logger.Info("configured", "dir", c.Dir)
	return nil
}

func minSize(c Config) uint64 { return uint64(c.MinSizeMiB * (1 << 20)) }

func (d *driver) checkMkfs(ctx context.Context, c Config) error {
	_, err := d.host.run(seconds(c.CommandTimeoutSeconds))(ctx, c.MkfsPath, "-V")
	switch {
	case err == nil:
		return nil
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s is missing, so no volume can be made. %s; if it is somewhere unusual, set mkfsPath to its full path", c.MkfsPath, E2fsprogs.Fix())
	}
	return fmt.Errorf("%s does not start: %w. Reinstall e2fsprogs (%s) or correct mkfsPath", c.MkfsPath, err, E2fsprogs.Fix())
}

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// probe proves that files can be made in root and that they are sparse: on a
// filesystem without holes (FAT, exFAT) a new 1 TiB volume would fill the disk.
func (d *driver) probe(root string) error {
	const size = 4 << 20
	f, err := os.CreateTemp(root, ".probe-*")
	if err != nil {
		return fmt.Errorf("the volume directory %s is not writable: %w. v/image runs under the kild agent (root): set dir to a directory on a writable disk", root, err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name()) // best effort: the next configure sweeps it
	}()
	if err := d.host.truncate(f, size); err != nil {
		return fmt.Errorf("a test file in the volume directory %s could not be made larger: %w. Set dir to a directory on ext4, XFS, btrfs or ZFS", root, err)
	}
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("check the volume directory %s: %w", root, err)
	}
	if used, ok := d.host.allocated(fi); ok && used >= size/2 {
		return fmt.Errorf("the filesystem of %s has no sparse files: every volume would take its full size at once. Set dir to a directory on ext4, XFS, btrfs or ZFS (df -T %s shows what it is on now)", root, root)
	}
	return nil
}

// sweep removes what a crash left behind: half-made and half-deleted volumes
// were never, or are no longer, visible. Callers hold d.mu.
func (d *driver) sweep(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return // configure just wrote there; List reports it if it lasts
	}
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, ".creating-") || strings.HasPrefix(n, ".deleting-") || strings.HasPrefix(n, ".probe-") {
			d.remove(filepath.Join(root, n))
		}
	}
}

func (d *driver) remove(path string) {
	if err := os.RemoveAll(path); err != nil { // never follows symlinks
		d.env.Logger.Warn("could not remove what is left of a volume: its space stays in use. Remove it by hand", "path", path, "err", err)
	}
}

func (d *driver) health(ctx context.Context) error {
	d.mu.Lock()
	c := d.cfg
	d.mu.Unlock()
	if c == nil {
		return nil
	}
	if _, err := os.Stat(c.Dir); err != nil {
		return fmt.Errorf("the volume directory %s is gone: %w. If it is on a disk of its own, mount that disk again; the volumes are on it", c.Dir, err)
	}
	return d.checkMkfs(ctx, *c)
}

// ---- volumes on disk ----

// state is the config; callers hold d.mu.
func (d *driver) state() (Config, error) {
	if d.cfg == nil {
		return Config{}, connect.NewError(connect.CodeUnavailable, errors.New("v/image is not configured yet: finish its setup in Settings → Components"))
	}
	return *d.cfg, nil
}

// regular is what is at path, without following a symlink there: root would
// otherwise be led to any file of the host.
func regular(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a plain file (%s), and v/image follows no links: something else changed the volume directory. Move it away by hand", path, fi.Mode().Type())
	}
	return fi, err
}

// readMeta reads a volume's meta.json; missing volumes are fs.ErrNotExist.
func readMeta(root, id string) (*dir.Meta, error) {
	path := filepath.Join(root, id)
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory (%s), and v/image follows no links: something else changed the volume directory. Move it away by hand", path, fi.Mode().Type())
	}
	if _, err := regular(filepath.Join(path, "meta.json")); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("volume %s has no meta.json, so its state is unknown and it was left alone. Restore the file, or move %s away", id, path)
	} else if err != nil {
		return nil, err
	}
	return dir.ReadMeta(root, id)
}

// load reads a volume; callers hold d.mu. Its size is the file's, not
// meta.json's: after a crash in the middle of growing, the guest may already
// use the larger file, and truncating it to a size in between would cut off data.
func load(root, id string) (*dir.Meta, error) {
	m, err := loadMeta(root, id)
	if err != nil {
		return nil, err
	}
	fi, err := regular(DiskPath(root, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeDataLoss, fmt.Errorf("the disk of volume %s, %s, is gone. Put it back from a backup, or delete the volume", id, DiskPath(root, id)))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	m.SizeBytes = uint64(max(0, fi.Size()))
	return m, nil
}

// loadMeta is load without the disk, for calls that must work when it is gone.
func loadMeta(root, id string) (*dir.Meta, error) {
	if !dir.ValidID(id) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volume id %q is not allowed: %s", id, idRules))
	}
	m, err := readMeta(root, id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no volume %q", id))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return m, nil
}

const idRules = "use 1 to 128 letters, digits, '.', '_' or '-', starting with a letter or digit"

func alignUp(n uint64) uint64 { return (n + align - 1) / align * align }

// checkSize says why a size is not possible, "" when it is.
func checkSize(size uint64, c Config) string {
	switch {
	case size > gib(c.MaxSizeGiB):
		return fmt.Sprintf("%s is more than the largest volume allowed, %s (maxSizeGiB)", sizeText(size), sizeText(gib(c.MaxSizeGiB)))
	case size < minSize(c):
		return fmt.Sprintf("%s is less than the smallest volume allowed, %s (minSizeMiB): ext4 needs room for its own tables", sizeText(size), sizeText(minSize(c)))
	}
	return ""
}

// setSize makes the file at path size bytes long, never shorter.
func (d *driver) setSize(path string, size uint64) (err error) {
	if _, err := regular(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if uint64(max(0, fi.Size())) >= size {
		return nil
	}
	if err := d.host.truncate(f, int64(size)); err != nil { //nolint:gosec // at most maxSizeGiB, 1 PiB
		return err
	}
	return f.Sync()
}

// diskErr explains a failed write to the volume directory.
func (d *driver) diskErr(what, root string, size uint64, err error) error {
	switch {
	case errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || strings.Contains(cow.Stderr(err), "No space left"):
		free := "an unknown amount"
		if n, ok := d.host.free(root); ok {
			free = sizeText(n)
		}
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"%s: the disk holding %s is full, with %s free (the volume's size is %s, but it takes space only as it is filled). Free up space (sudo kild agent images prune --min-age 1s removes the images nothing uses) and try again: %w",
			what, root, free, sizeText(size), err))
	case errors.Is(err, syscall.EFBIG) || errors.Is(err, syscall.EINVAL):
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"%s: %s is more than one file can have on the filesystem of %s (16 TiB on ext4). Choose a smaller size, or set dir to a directory on XFS: %w", what, sizeText(size), root, err))
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", what, err))
}

// mkfsArgs makes an ext4 on the new, empty file at path. See mke2fs(8).
//
//   - discard punches the whole file, which is one hole already. mke2fs then
//     knows that everything reads as zeros and marks the inode tables as done.
//     With nodiscard it reserves 2% of the volume for them, or leaves the
//     zeroing to the guest, which would write that much to the disk.
//   - lazy_journal_init: the same for the journal. Its risk, old data taken for
//     a journal, does not exist in a file of zeros.
//   - -b and -I: below 512 MiB mke2fs may choose 1 KiB blocks and 128 byte
//     inodes, which limit how far a volume can grow, and dates to 2038.
//   - -m 0: the 5% kept for root would only be missing.
func mkfsArgs(path string, c Config) []string {
	return []string{"-q", "-F", "-t", "ext4", "-b", strconv.Itoa(blockSize), "-I", "256", "-i", strconv.Itoa(c.BytesPerInode), "-m", "0",
		"-E", "discard,lazy_journal_init=1,root_owner=0:0", path}
}

// ---- service ----

func (d *driver) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Kind: Kind, Resize: true, Quota: true}}), nil
}

func (d *driver) validate(spec *volumev1.VolumeSpec, c Config) *componentv1.Diagnostics {
	out := &componentv1.Diagnostics{}
	fail := func(path, code, message string) {
		out.Errors = append(out.Errors, &componentv1.FieldError{Path: path, Code: code, Message: message})
	}
	if spec == nil {
		fail("", "required", "spec is required")
		return out
	}
	if !dir.ValidID(spec.VolumeId) {
		fail("/volumeId", "pattern", "volume id is not allowed: "+idRules)
	}
	if spec.GroupId != "" {
		fail("/groupId", "unsupported", errGroups)
	}
	if spec.SizeBytes == 0 {
		return out
	}
	if why := checkSize(spec.SizeBytes, c); why != "" {
		fail("/sizeBytes", "range", why)
	} else if free, ok := d.host.free(c.Dir); ok && spec.SizeBytes > free {
		out.Warnings = append(out.Warnings, &componentv1.FieldError{Path: "/sizeBytes", Code: "overcommit",
			Message: fmt.Sprintf("the disk has %s free, less than this volume's %s: writes fail once the disk is full, before the volume is", sizeText(free), sizeText(spec.SizeBytes))})
	}
	return out
}

func (d *driver) Validate(_ context.Context, req *connect.Request[volumev1.ValidateRequest]) (*connect.Response[volumev1.ValidateResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.ValidateResponse{Diagnostics: d.validate(req.Msg.Spec, c)}), nil
}

func (d *driver) Create(ctx context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	d.making.Lock()
	defer d.making.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	spec := req.Msg.Spec
	if diag := d.validate(spec, c); len(diag.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(diag.Errors[0].Path+": "+diag.Errors[0].Message))
	}
	size := alignUp(spec.SizeBytes)
	m, err := load(c.Dir, spec.VolumeId)
	if err == nil { // idempotent; grows only
		if size > m.SizeBytes && m.ClosedErr() == nil {
			if err := d.grow(c, m, size); err != nil {
				return nil, err
			}
		}
		return connect.NewResponse(&volumev1.CreateResponse{Volume: m.Proto(Kind)}), nil
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err // never make a new disk where there was one
	}
	if size == 0 {
		size = alignUp(gib(c.DefaultSizeGiB))
	}
	if free, ok := d.host.free(c.Dir); ok && free < gib(c.MinFreeGiB) {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"only %s free on the disk holding %s, below the floor of %g GiB (minFreeGiB). Free up space (sudo kild agent images prune --min-age 1s removes the images nothing uses) or lower minFreeGiB",
			sizeText(free), c.Dir, c.MinFreeGiB))
	}
	m = &dir.Meta{VolumeID: spec.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels}
	d.mu.Unlock() // mkfs may take long on a slow disk, and other volumes are used meanwhile
	err = d.build(ctx, c, m)
	d.mu.Lock()
	if err != nil {
		return nil, d.diskErr("create volume "+spec.VolumeId, c.Dir, size, err)
	}
	d.env.Logger.Info("created volume", "volume", m.VolumeID, "sizeBytes", size)
	return connect.NewResponse(&volumev1.CreateResponse{Volume: m.Proto(Kind)}), nil
}

// build makes the volume under a temporary name and renames it, so a crash
// never leaves a half-made one; callers hold d.making.
func (d *driver) build(ctx context.Context, c Config, m *dir.Meta) (err error) {
	tmp, err := os.MkdirTemp(c.Dir, ".creating-"+m.VolumeID+"-") // 0700
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			d.remove(tmp)
		}
	}()
	disk := filepath.Join(tmp, diskName)
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		return err
	}
	if err := d.setSize(disk, m.SizeBytes); err != nil {
		return err
	}
	if _, err := d.host.run(seconds(c.CommandTimeoutSeconds))(ctx, c.MkfsPath, mkfsArgs(disk, c)...); err != nil {
		return err
	}
	if err := dir.WriteMeta(tmp, m); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(c.Dir, m.VolumeID)); err != nil {
		return err
	}
	return dir.SyncDir(c.Dir) // the core never makes it again, so it has to be there after a power cut
}

// grow lengthens a volume's file, attached or not, then records it; callers hold d.mu.
func (d *driver) grow(c Config, m *dir.Meta, size uint64) error {
	if err := d.setSize(DiskPath(c.Dir, m.VolumeID), size); err != nil {
		return d.diskErr("grow volume "+m.VolumeID, c.Dir, size, err)
	}
	m.SizeBytes = size
	if err := dir.WriteMeta(filepath.Join(c.Dir, m.VolumeID), m); err != nil {
		return d.diskErr("grow volume "+m.VolumeID, c.Dir, size, err)
	}
	d.env.Logger.Info("grew volume", "volume", m.VolumeID, "sizeBytes", size)
	return nil
}

func (d *driver) Resize(_ context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := load(c.Dir, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	if err := m.ClosedErr(); err != nil {
		return nil, err
	}
	size := alignUp(req.Msg.SizeBytes)
	if size < m.SizeBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"volume %s is %s and cannot become %s: volumes only grow, because cutting off the end of a disk destroys the filesystem on it. To shrink, create a smaller volume and copy the data",
			m.VolumeID, sizeText(m.SizeBytes), sizeText(size)))
	}
	if size > m.SizeBytes {
		if why := checkSize(req.Msg.SizeBytes, c); why != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(why))
		}
		if err := d.grow(c, m, size); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&volumev1.ResizeResponse{Volume: m.Proto(Kind)}), nil
}

func (d *driver) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := load(c.Dir, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: m.Proto(Kind)}), nil
}

func (d *driver) List(_ context.Context, req *connect.Request[volumev1.ListRequest]) (*connect.Response[volumev1.ListResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list the volumes in %s: %w", c.Dir, err))
	}
	out := &volumev1.ListResponse{}
	for _, e := range entries {
		if !dir.ValidID(e.Name()) || !e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
			continue // .creating-*, .deleting-*, lost+found and strays
		}
		m, err := load(c.Dir, e.Name())
		if err != nil {
			d.env.Logger.Warn("skipping a volume that cannot be read", "volume", e.Name(), "err", err)
			continue
		}
		match := true
		for k, v := range req.Msg.Labels {
			match = match && m.Labels[k] == v
		}
		if match {
			out.Volumes = append(out.Volumes, m.Proto(Kind))
		}
	}
	sort.SliceStable(out.Volumes, func(i, j int) bool { return out.Volumes[i].CreatedAtMs < out.Volumes[j].CreatedAtMs })
	return connect.NewResponse(out), nil
}

func (d *driver) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := loadMeta(c.Dir, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	if m.Lease != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s: stop and detach it first", m.VolumeID, m.Lease.WorkloadID))
	}
	// Rename first, so the volume disappears at once even if removing it is slow or fails; sweep finishes it after a crash.
	trash := filepath.Join(c.Dir, fmt.Sprintf(".deleting-%s-%d", m.VolumeID, time.Now().UnixNano()))
	if err := os.Rename(filepath.Join(c.Dir, m.VolumeID), trash); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("delete volume %s: %w", m.VolumeID, err))
	}
	go d.remove(trash)
	d.env.Logger.Info("deleted volume", "volume", m.VolumeID)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (d *driver) Attach(_ context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := load(c.Dir, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	changed, refused := m.Attach(req.Msg)
	if changed { // also when refused: a newer fence counts
		if err := dir.WriteMeta(filepath.Join(c.Dir, m.VolumeID), m); err != nil {
			return nil, d.diskErr("attach volume "+m.VolumeID, c.Dir, m.SizeBytes, err)
		}
	}
	if refused != nil {
		return nil, refused
	}
	if changed {
		d.env.Logger.Info("attached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId, "generation", m.Generation)
	}
	v := m.Proto(Kind)
	return connect.NewResponse(&volumev1.AttachResponse{Lease: m.Proto(Kind).Lease, Volume: v}), nil
}

func (d *driver) Detach(_ context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := loadMeta(c.Dir, req.Msg.VolumeId) // works when the disk is gone, so that the volume can be deleted
	if err != nil {
		return nil, err
	}
	changed, err := m.Detach(req.Msg)
	if err != nil {
		return nil, err
	}
	if changed {
		if err := dir.WriteMeta(filepath.Join(c.Dir, m.VolumeID), m); err != nil {
			return nil, d.diskErr("detach volume "+m.VolumeID, c.Dir, m.SizeBytes, err)
		}
		d.env.Logger.Info("detached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId)
	}
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

// Usage is what the volume takes on the host's disk. Space the guest freed
// stays counted until it is trimmed, and how many files there are only the
// guest knows.
func (d *driver) Usage(_ context.Context, req *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, err := d.state()
	if err != nil {
		return nil, err
	}
	m, err := load(c.Dir, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	fi, err := regular(DiskPath(c.Dir, m.VolumeID))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	used, ok := d.host.allocated(fi)
	if !ok {
		used = m.SizeBytes
	}
	free, _ := d.host.free(c.Dir)
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: used, SizeBytes: m.SizeBytes, FreeBytes: free, MeasuredAtMs: time.Now().UnixMilli()}), nil
}

// ---- what these volumes cannot do, and what to use instead ----

const (
	errGroups    = "disk image volumes cannot share a size: each is a disk of its own. Give the volume its own size, or use a v/dir volume with a container"
	errSnapshots = "disk image volumes have no snapshots yet. Make a backup instead, with the method archive: Kild reads the files through the running service"
	errFiles     = "the files of a disk image volume cannot be opened from the host: the disk was written by a guest that is not trusted. Start the service and use its own file browser, which goes through the guest"
	errTransfer  = "disk image volumes cannot be copied to another machine yet. Until then, keep the service on this machine, or make a backup (method archive) and restore it on the other"
	errOwner     = "the owner of files on a disk image volume cannot be changed from the host. Run chown in the running service's shell"
)

func unsupported(why string) error {
	return connect.NewError(connect.CodeUnimplemented, errors.New(why))
}

func (d *driver) Snapshot(context.Context, *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	return nil, unsupported(errSnapshots)
}

func (d *driver) Clone(context.Context, *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	return nil, unsupported(errSnapshots)
}

func (d *driver) Restore(context.Context, *connect.Request[volumev1.RestoreRequest]) (*connect.Response[volumev1.RestoreResponse], error) {
	return nil, unsupported(errSnapshots)
}

func (d *driver) ListSnapshots(context.Context, *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	return nil, unsupported(errSnapshots)
}

func (d *driver) DeleteSnapshot(context.Context, *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	return nil, unsupported(errSnapshots)
}

func (d *driver) PutGroup(context.Context, *connect.Request[volumev1.PutGroupRequest]) (*connect.Response[volumev1.PutGroupResponse], error) {
	return nil, unsupported(errGroups)
}

func (d *driver) GetGroup(context.Context, *connect.Request[volumev1.GetGroupRequest]) (*connect.Response[volumev1.GetGroupResponse], error) {
	return nil, unsupported(errGroups)
}

func (d *driver) DeleteGroup(context.Context, *connect.Request[volumev1.DeleteGroupRequest]) (*connect.Response[volumev1.DeleteGroupResponse], error) {
	return nil, unsupported(errGroups)
}

func (d *driver) SetVolumeGroup(context.Context, *connect.Request[volumev1.SetVolumeGroupRequest]) (*connect.Response[volumev1.SetVolumeGroupResponse], error) {
	return nil, unsupported(errGroups)
}

func (d *driver) Files(context.Context, *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error) {
	return nil, unsupported(errFiles)
}

func (d *driver) ReadFile(context.Context, *connect.Request[filesv1.ReadFileRequest], *connect.ServerStream[filesv1.ReadFileResponse]) error {
	return unsupported(errFiles)
}

func (d *driver) WriteFile(context.Context, *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	return nil, unsupported(errFiles)
}

func (d *driver) SetOwner(context.Context, *connect.Request[volumev1.SetOwnerRequest], *connect.ServerStream[volumev1.SetOwnerResponse]) error {
	return unsupported(errOwner)
}

func (d *driver) Export(context.Context, *connect.Request[volumev1.ExportRequest], *connect.ServerStream[volumev1.ExportResponse]) error {
	return unsupported(errTransfer)
}

func (d *driver) Import(context.Context, *connect.ClientStream[volumev1.ImportRequest]) (*connect.Response[volumev1.ImportResponse], error) {
	return nil, unsupported(errTransfer)
}
