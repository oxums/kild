// Package cow is the shared volume driver for copy-on-write filesystems
// (v/btrfs, v/zfs; docs/24-p2-storage.md "Volume snapshots"). A Backend does
// the filesystem work; this package does everything else exactly like v/dir:
//
//	<root>/<volume id>/meta.json   spec, generation, lease, fence (dir.Meta, written atomically)
//	<root>/<volume id>/data/       the backend's subvolume or dataset mount
//	<root>/.snapshots/<id>.json    snapshot records (Record, written atomically)
//
// so c/container mounts these volumes unchanged when its volumeRoot is this
// driver's root. meta.json is written last: a volume directory without one is
// a half-made Create, cleaned up when the id is created again.
//
// Size groups are not supported (capabilities.shared_quota false): they need
// filesystem project quotas, which only v/dir does.
package cow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Backend is the filesystem work for one driver instance. Paths are absolute
// and under the driver's root; ids pass dir.ValidID. Calls are serialised by
// the driver. Every delete is idempotent: a missing subvolume, dataset or
// snapshot is success.
type Backend interface {
	// Check reports whether the tools and filesystem are still usable, with the fix.
	Check(ctx context.Context) error
	// Quota reports whether sizes are enforced (capabilities.quota).
	Quota() bool
	// Free is the space left for new data; false when unknown.
	Free(ctx context.Context) (uint64, bool)
	// Total is the size of the filesystem or pool; 0 when unknown.
	Total(ctx context.Context) uint64
	// CreateData makes an empty volume at path (<root>/<id>/data) limited to size.
	CreateData(ctx context.Context, id, path string, size uint64) error
	// DeleteData deletes a volume's data. keep: not when snapshots would go with
	// it (FailedPrecondition), whatever the backend's options allow.
	DeleteData(ctx context.Context, id, path string, keep bool) error
	// SetSize changes the limit (always a grow). No-op without quotas.
	SetSize(ctx context.Context, id, path string, size uint64) error
	// Usage is the volume's used bytes; ok false makes the driver walk the directory.
	Usage(ctx context.Context, id, path string) (used uint64, ok bool, err error)
	// Snapshot takes a read-only snapshot and returns the backend's reference to it.
	Snapshot(ctx context.Context, id, path, snapID string) (ref string, err error)
	// DeleteSnapshot removes a snapshot; ref "" means "wherever a snapshot with this id would be".
	// A snapshot that volumes still depend on is kept alive and hidden from Live.
	DeleteSnapshot(ctx context.Context, snapID, ref string) error
	// Live reports which recorded snapshots still exist, with their sizes when known.
	Live(ctx context.Context, recs []*Record) (map[string]Sizes, error)
	// Clone makes a writable volume at path from a snapshot. independent: the
	// new volume must not depend on the snapshot or its volume (Restore).
	Clone(ctx context.Context, rec *Record, id, path string, size uint64, independent bool) error
}

// Mounter is a Backend whose volumes are file systems of their own. While one is
// not mounted (its pool came late after a boot, its key is not loaded) its path is
// an empty folder: a service would start without its data, and write beside it.
type Mounter interface {
	// Mount makes sure the volume's data is at path, or says why it is not.
	Mount(ctx context.Context, id, path string) error
}

// Grouper is a Backend that takes snapshots of several volumes in one step, so
// they show the same moment. It sets each record's Ref, or makes none.
type Grouper interface {
	SnapshotGroup(ctx context.Context, recs []*Record) error
}

// mounted makes sure a volume's data is there before something uses it.
func mounted(ctx context.Context, be Backend, root, id string) error {
	if m, ok := be.(Mounter); ok {
		if err := m.Mount(ctx, id, dir.DataPath(root, id)); err != nil {
			return backendErr(err)
		}
	}
	return nil
}

// Sizes of a live snapshot; zero is unknown.
type Sizes struct{ Used, Referenced uint64 }

// Common is the config every cow driver shares; backends add their own fields.
type Common struct {
	Root                  string  `json:"root"`
	DefaultSizeGiB        float64 `json:"defaultSizeGiB"`
	MaxSizeGiB            float64 `json:"maxSizeGiB"`
	MinFreeGiB            float64 `json:"minFreeGiB"`
	UsageCacheSeconds     float64 `json:"usageCacheSeconds"`
	CommandTimeoutSeconds float64 `json:"commandTimeoutSeconds"`
	SetOwnerProgressMs    int     `json:"setOwnerProgressMs"` // how often SetOwner reports progress
	dir.TransferConfig
}

// CommandTimeout is commandTimeoutSeconds as a duration.
func (c Common) CommandTimeout() time.Duration {
	return time.Duration(c.CommandTimeoutSeconds * float64(time.Second))
}

// Options describe a driver built on this package.
type Options struct {
	ID, DisplayName, Description string
	Schema                       []byte
	// Open checks the host for config raw (c is its common part, Root resolved)
	// and returns the backend. Errors name the fix; Configure keeps the old config.
	Open func(ctx context.Context, env *sdk.Env, c Common, raw json.RawMessage) (Backend, error)
	// Requirements are the host programs it needs (D114).
	Requirements []require.Requirement
}

// New builds the Factory for o.
func New(o Options) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		d := NewDriver(o, env)
		return &sdk.Plugin{
			Info: sdk.Info{
				ID: o.ID, Kind: "volume", Version: "0.1.0", DisplayName: o.DisplayName, Icon: "hard-drive",
				Description: o.Description, Contracts: map[string][]string{"volume": {"1.0"}},
				InstanceSchema: o.Schema, ConfigVersion: 1, LiveReload: true, Provides: []string{"dir"}, Requirements: o.Requirements,
			},
			Configure: d.Configure,
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(volumev1connect.NewVolumeServiceHandler(d, opts...))
			},
			Health: d.Health,
		}, nil
	}
}

// Driver is the volume service. Exported so v/fake can serve its snapshot calls.
type Driver struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	env  *sdk.Env
	opts Options

	mu    sync.Mutex // serialises every change; meta files and records are the truth
	cfg   Common
	root  string
	be    Backend
	usage map[string]usageEntry

	transfer *dir.Transfer
}

type usageEntry struct {
	at          time.Time
	used, files uint64
}

// NewDriver returns an unconfigured driver.
func NewDriver(o Options, env *sdk.Env) *Driver {
	d := &Driver{env: env, opts: o, usage: map[string]usageEntry{}}
	d.transfer = d.newTransfer()
	return d
}

// Configure applies an instance config.
func (d *Driver) Configure(ctx context.Context, raw json.RawMessage) error {
	c, err := sdk.Decode[Common](raw)
	if err != nil {
		return err
	}
	if c.Root == "" {
		if d.env.StateDir == "" {
			return errors.New("no volume directory: set root in the instance config")
		}
		c.Root = filepath.Join(d.env.StateDir, "volumes")
	}
	if !filepath.IsAbs(c.Root) {
		return fmt.Errorf("volume directory %q must be an absolute path, e.g. /var/lib/kild-agent/%s", c.Root, d.opts.ID[2:])
	}
	be, err := d.opts.Open(ctx, d.env, c, raw)
	if err != nil {
		return err
	}
	if err := writable(filepath.Join(c.Root, snapDir)); err != nil {
		return fmt.Errorf("the volume directory %s is not writable: %w. %s runs under the kild agent (root); set root to a directory it can write", c.Root, err, d.opts.ID)
	}
	d.mu.Lock()
	d.cfg, d.root, d.be = c, c.Root, be
	d.mu.Unlock()
	d.env.Logger.Info("configured", "root", c.Root, "quota", be.Quota())
	return nil
}

// Health reports a missing tool or filesystem, with the fix.
func (d *Driver) Health(ctx context.Context) error {
	d.mu.Lock()
	be, root := d.be, d.root
	d.mu.Unlock()
	if be == nil {
		return nil
	}
	if _, err := os.Stat(root); err != nil {
		return fmt.Errorf("volume directory %s is gone: %w", root, err)
	}
	return be.Check(ctx)
}

// writable creates dir and proves a file can be written in it.
func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

func (d *Driver) state() (Common, string, Backend, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.be == nil {
		return Common{}, "", nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s is not configured yet", d.opts.ID))
	}
	return d.cfg, d.root, d.be, nil
}

func gib(f float64) uint64 { return uint64(f * (1 << 30)) }

func volumeProto(m *dir.Meta) *volumev1.Volume { return m.Proto("dir") }

func writeJSON(path string, v any) error {
	data, _ := json.MarshalIndent(v, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeMeta(root string, m *dir.Meta) error {
	return dir.WriteMeta(filepath.Join(root, m.VolumeID), m)
}

const idRules = "use 1–128 letters, digits, '.', '_' or '-', starting with a letter or digit"

func badID(what, id string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s id %q is not allowed: %s", what, id, idRules))
}

// load reads a volume; callers hold d.mu.
func load(root, id string) (*dir.Meta, error) {
	if !dir.ValidID(id) {
		return nil, badID("volume", id)
	}
	m, err := dir.ReadMeta(root, id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no volume %q", id))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return m, nil
}

func backendErr(err error) error {
	if connect.CodeOf(err) != connect.CodeUnknown {
		return err // the backend chose the code
	}
	return connect.NewError(connect.CodeInternal, err)
}

func validate(spec *volumev1.VolumeSpec, c Common, quota bool) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if spec == nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "", Code: "required", Message: "spec is required"})
		return d
	}
	if !dir.ValidID(spec.VolumeId) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/volumeId", Code: "pattern", Message: "volume id must be " + idRules[4:]})
	}
	if c.MaxSizeGiB > 0 && spec.SizeBytes > gib(c.MaxSizeGiB) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/sizeBytes", Code: "range",
			Message: fmt.Sprintf("larger than this driver's limit of %g GiB (maxSizeGiB)", c.MaxSizeGiB)})
	}
	if spec.GroupId != "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/groupId", Code: "unsupported",
			Message: "size groups need v/dir (filesystem project quotas): create this volume without a group, or on a v/dir instance"})
	}
	if spec.SizeBytes > 0 && !quota {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/sizeBytes", Code: "advisory",
			Message: "quotas are off on this driver: the size is shown and alerted on, not enforced (v/btrfs: set enableQuotas)"})
	}
	return d
}

func diagErr(diag *componentv1.Diagnostics) error {
	if len(diag.Errors) == 0 {
		return nil
	}
	return connect.NewError(connect.CodeInvalidArgument, errors.New(diag.Errors[0].Path+": "+diag.Errors[0].Message))
}

// ---- volumes ----

func (d *Driver) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	d.mu.Lock()
	quota := d.be != nil && d.be.Quota()
	_, atomic := d.be.(Grouper)
	d.mu.Unlock()
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Kind: "dir", Snapshots: true, SnapshotGroup: true, SnapshotAtomic: atomic, Quota: quota, Resize: true, SetOwner: true, Transfer: true}}), nil
}

func (d *Driver) Validate(_ context.Context, req *connect.Request[volumev1.ValidateRequest]) (*connect.Response[volumev1.ValidateResponse], error) {
	d.mu.Lock()
	c, quota := d.cfg, d.be != nil && d.be.Quota()
	d.mu.Unlock()
	return connect.NewResponse(&volumev1.ValidateResponse{Diagnostics: validate(req.Msg.Spec, c, quota)}), nil
}

// clearHalfMade removes a volume directory left without meta.json by a crashed
// Create or Delete; callers hold d.mu.
func clearHalfMade(ctx context.Context, be Backend, root, id string) error {
	if _, err := os.Lstat(filepath.Join(root, id)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(root, id, "meta.json")); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("volume %s exists but its meta.json can't be read: it was left alone. Repair or move %s by hand", id, filepath.Join(root, id))
	}
	if err := be.DeleteData(ctx, id, dir.DataPath(root, id), false); err != nil {
		return fmt.Errorf("clean up the half-made volume %s left by an earlier failed run: %w", id, err)
	}
	return os.RemoveAll(filepath.Join(root, id))
}

// newVolume makes <root>/<id>, lets fill put the data there, then writes
// meta.json; any failure removes what was made. Callers hold d.mu.
func (d *Driver) newVolume(ctx context.Context, be Backend, root string, m *dir.Meta, fill func(path string) error) error {
	if err := clearHalfMade(ctx, be, root, m.VolumeID); err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if err := os.Mkdir(filepath.Join(root, m.VolumeID), 0o711); err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("create volume directory in %s: %w", root, err))
	}
	path := dir.DataPath(root, m.VolumeID)
	err := fill(path)
	if err == nil {
		err = writeMeta(root, m)
	}
	if err != nil {
		// Best effort: nothing references the half-made volume; a leftover is cleared by the next Create of this id.
		if derr := be.DeleteData(ctx, m.VolumeID, path, false); derr != nil {
			d.env.Logger.Warn("half-made volume left behind", "volume", m.VolumeID, "err", derr)
		}
		_ = os.RemoveAll(filepath.Join(root, m.VolumeID))
		return backendErr(fmt.Errorf("create volume %s: %w", m.VolumeID, err))
	}
	if err := dir.SyncDir(root); err != nil { // the core never makes it again, so it has to be there after a power cut
		return connect.NewError(connect.CodeInternal, fmt.Errorf("create volume %s: %w", m.VolumeID, err))
	}
	return nil
}

func (d *Driver) checkFree(ctx context.Context, be Backend, root string, c Common) error {
	if free, ok := be.Free(ctx); ok && free < gib(c.MinFreeGiB) {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"only %.1f GiB free for %s, below the %g GiB floor (minFreeGiB). Free up space (delete unused volumes and snapshots) or lower minFreeGiB",
			float64(free)/(1<<30), root, c.MinFreeGiB))
	}
	return nil
}

func (d *Driver) Create(ctx context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	c, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	spec := req.Msg.Spec
	if err := diagErr(validate(spec, c, be.Quota())); err != nil {
		return nil, err
	}
	size := spec.SizeBytes
	if size == 0 {
		size = gib(c.DefaultSizeGiB)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, err := dir.ReadMeta(root, spec.VolumeId); err == nil { // idempotent; grows only; a closed one stays as it is, and closed
		if size > m.SizeBytes && !m.Closed {
			if err := be.SetSize(ctx, m.VolumeID, dir.DataPath(root, m.VolumeID), size); err != nil {
				return nil, backendErr(err)
			}
			m.SizeBytes = size
			if err := writeMeta(root, m); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
		}
		return connect.NewResponse(&volumev1.CreateResponse{Volume: volumeProto(m)}), nil
	}
	m := &dir.Meta{VolumeID: spec.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels}
	if err := d.emptyVolume(ctx, be, root, m, c); err != nil {
		return nil, err
	}
	d.env.Logger.Info("created volume", "volume", m.VolumeID, "sizeBytes", size)
	return connect.NewResponse(&volumev1.CreateResponse{Volume: volumeProto(m)}), nil
}

// emptyVolume makes a volume without data; callers hold d.mu.
func (d *Driver) emptyVolume(ctx context.Context, be Backend, root string, m *dir.Meta, c Common) error {
	if err := d.checkFree(ctx, be, root, c); err != nil {
		return err
	}
	return d.newVolume(ctx, be, root, m, func(path string) error { return be.CreateData(ctx, m.VolumeID, path, m.SizeBytes) })
}

func (d *Driver) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	_, root, _, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: volumeProto(m)}), nil
}

func (d *Driver) List(_ context.Context, req *connect.Request[volumev1.ListRequest]) (*connect.Response[volumev1.ListResponse], error) {
	_, root, _, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := &volumev1.ListResponse{}
	for _, e := range entries {
		if !e.IsDir() || !dir.ValidID(e.Name()) {
			continue // .snapshots and strays
		}
		m, err := dir.ReadMeta(root, e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue // half-made
		}
		if err != nil {
			d.env.Logger.Warn("skipping unreadable volume", "volume", e.Name(), "err", err)
			continue
		}
		if labelsMatch(m.Labels, req.Msg.Labels) {
			out.Volumes = append(out.Volumes, volumeProto(m))
		}
	}
	sort.Slice(out.Volumes, func(i, j int) bool { return out.Volumes[i].CreatedAtMs < out.Volumes[j].CreatedAtMs })
	return connect.NewResponse(out), nil
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (d *Driver) Resize(ctx context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	c, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	switch {
	case req.Msg.SizeBytes < m.SizeBytes:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volumes only grow: %d bytes is smaller than the current %d. To shrink, create a smaller volume and copy the data", req.Msg.SizeBytes, m.SizeBytes))
	case c.MaxSizeGiB > 0 && req.Msg.SizeBytes > gib(c.MaxSizeGiB):
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("larger than this driver's limit of %g GiB (maxSizeGiB)", c.MaxSizeGiB))
	}
	if err := be.SetSize(ctx, m.VolumeID, dir.DataPath(root, m.VolumeID), req.Msg.SizeBytes); err != nil {
		return nil, backendErr(err)
	}
	m.SizeBytes = req.Msg.SizeBytes
	if err := writeMeta(root, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&volumev1.ResizeResponse{Volume: volumeProto(m)}), nil
}

func (d *Driver) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	_, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	unlock, err := d.transfer.Lock(ctx, req.Msg.VolumeId, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	if m.Lease != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s: stop and detach it first", m.VolumeID, m.Lease.WorkloadID))
	}
	// Data first: a crash after this leaves meta.json pointing at nothing, and a retried Delete finishes the job.
	if err := be.DeleteData(ctx, m.VolumeID, dir.DataPath(root, m.VolumeID), req.Msg.KeepSnapshots); err != nil {
		return nil, backendErr(err)
	}
	if err := os.RemoveAll(filepath.Join(root, m.VolumeID)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	delete(d.usage, m.VolumeID)
	d.env.Logger.Info("deleted volume", "volume", m.VolumeID)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (d *Driver) Attach(ctx context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	_, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	if err := mounted(ctx, be, root, m.VolumeID); err != nil {
		return nil, err
	}
	changed, err := m.Attach(req.Msg)
	if changed {
		if err := writeMeta(root, m); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	if err != nil {
		return nil, err
	}
	if changed {
		d.env.Logger.Info("attached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId, "generation", m.Generation, "fence", m.Fence)
	}
	v := volumeProto(m)
	return connect.NewResponse(&volumev1.AttachResponse{Lease: proto.Clone(v.Lease).(*volumev1.Lease), Volume: v}), nil
}

func (d *Driver) Detach(_ context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	_, root, _, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	changed, err := m.Detach(req.Msg)
	if err != nil {
		return nil, err
	}
	if !changed {
		return connect.NewResponse(&volumev1.DetachResponse{}), nil // stale: someone else holds it now; or done before
	}
	if err := writeMeta(root, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d.env.Logger.Info("detached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId, "closed", m.Closed, "fence", m.Fence)
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}

func (d *Driver) Usage(ctx context.Context, req *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	c, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	m, err := load(root, req.Msg.VolumeId)
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	u, err := d.measure(ctx, be, root, m.VolumeID, c)
	d.mu.Unlock()
	if err != nil {
		return nil, backendErr(err)
	}
	free, _ := be.Free(ctx)
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: u.used, SizeBytes: m.SizeBytes, FreeBytes: free, TotalBytes: be.Total(ctx), Files: u.files, MeasuredAtMs: u.at.UnixMilli()}), nil
}

// measure asks the backend, else walks the data (cached for usageCacheSeconds); callers hold d.mu.
// shortcut: the walk holds d.mu like v/dir's; measure outside the lock if volumes get huge.
func (d *Driver) measure(ctx context.Context, be Backend, root, id string, c Common) (usageEntry, error) {
	if used, ok, err := be.Usage(ctx, id, dir.DataPath(root, id)); err != nil || ok {
		return usageEntry{at: time.Now(), used: used}, err
	}
	cached, ok := d.usage[id]
	if ok && time.Since(cached.at) <= time.Duration(c.UsageCacheSeconds*float64(time.Second)) {
		return cached, nil
	}
	cached = usageEntry{at: time.Now()}
	cached.used, cached.files = walk(dir.DataPath(root, id))
	d.usage[id] = cached
	return cached, nil
}

// walk sums file sizes under path; Lstat only, never follows links.
func walk(path string) (used, files uint64) {
	_ = filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil // a file deleted mid-walk
		}
		if info, err := e.Info(); err == nil {
			used += uint64(max(0, info.Size()))
			files++
		}
		return nil
	})
	return used, files
}

// ---- size groups: v/dir only ----

func noGroups() error {
	return connect.NewError(connect.CodeUnimplemented, errors.New("size groups need v/dir (filesystem project quotas); this copy-on-write driver gives each volume its own size"))
}

func (d *Driver) PutGroup(context.Context, *connect.Request[volumev1.PutGroupRequest]) (*connect.Response[volumev1.PutGroupResponse], error) {
	return nil, noGroups()
}

func (d *Driver) GetGroup(context.Context, *connect.Request[volumev1.GetGroupRequest]) (*connect.Response[volumev1.GetGroupResponse], error) {
	return nil, noGroups()
}

func (d *Driver) DeleteGroup(context.Context, *connect.Request[volumev1.DeleteGroupRequest]) (*connect.Response[volumev1.DeleteGroupResponse], error) {
	return nil, noGroups()
}

func (d *Driver) SetVolumeGroup(context.Context, *connect.Request[volumev1.SetVolumeGroupRequest]) (*connect.Response[volumev1.SetVolumeGroupResponse], error) {
	return nil, noGroups()
}

// SetOwner is "Fix volume permissions" (D71), shared with v/dir.
func (d *Driver) SetOwner(ctx context.Context, req *connect.Request[volumev1.SetOwnerRequest], stream *connect.ServerStream[volumev1.SetOwnerResponse]) error {
	c, root, _, err := d.state()
	if err != nil {
		return err
	}
	open := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		m, err := load(root, req.Msg.VolumeId)
		if err != nil {
			return err
		}
		return m.ClosedErr()
	}
	if err := open(); err != nil {
		return err
	}
	if err := dir.ChownTree(ctx, dir.DataPath(root, req.Msg.VolumeId), req.Msg.Uid, req.Msg.Gid, time.Duration(c.SetOwnerProgressMs)*time.Millisecond, stream.Send); err != nil {
		return err
	}
	return open() // closed meanwhile: the copy on the other machine may have the old owners
}

// ---- copies on other machines: the same as v/dir ----

func (d *Driver) newTransfer() *dir.Transfer {
	return &dir.Transfer{Log: d.env.Logger, Mu: &d.mu,
		State: func() (dir.TransferConfig, string, error) {
			c, root, _, err := d.state()
			return c.TransferConfig, root, err
		},
		Validate: func(spec *volumev1.VolumeSpec) error {
			c, _, be, err := d.state()
			if err != nil {
				return err
			}
			return diagErr(validate(spec, c, be.Quota()))
		},
		Create: func(ctx context.Context, m *dir.Meta) error {
			if m.SizeBytes == 0 {
				m.SizeBytes = gib(d.cfg.DefaultSizeGiB)
			}
			return d.emptyVolume(ctx, d.be, d.root, m, d.cfg)
		},
		Grow: func(ctx context.Context, m *dir.Meta, size uint64) error {
			if err := d.be.SetSize(ctx, m.VolumeID, dir.DataPath(d.root, m.VolumeID), size); err != nil {
				return backendErr(err)
			}
			m.SizeBytes = size
			return nil
		},
		Free: func(ctx context.Context) (int64, bool) {
			c, _, be, err := d.state()
			if err != nil {
				return 0, false
			}
			free, ok := be.Free(ctx)
			return int64(min(free, math.MaxInt64)) - int64(gib(c.MinFreeGiB)), ok //nolint:gosec // bounded
		},
		Changed: func(id string) { delete(d.usage, id) },
	}
}

func (d *Driver) Export(ctx context.Context, req *connect.Request[volumev1.ExportRequest], stream *connect.ServerStream[volumev1.ExportResponse]) error {
	_, root, be, err := d.state()
	if err != nil {
		return err
	}
	d.mu.Lock()
	m, err := load(root, req.Msg.VolumeId)
	if err == nil {
		err = mounted(ctx, be, root, m.VolumeID)
	}
	d.mu.Unlock()
	if err != nil {
		return err
	}
	return d.transfer.Export(ctx, req, stream)
}

func (d *Driver) Import(ctx context.Context, stream *connect.ClientStream[volumev1.ImportRequest]) (*connect.Response[volumev1.ImportResponse], error) {
	return d.transfer.Import(ctx, stream)
}
