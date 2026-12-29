// Package dir is v/dir: volumes as plain host directories (docs/05, "Volumes").
//
// Layout under the configured root:
//
//	<root>/<volume id>/meta.json   spec, generation, lease, fence (written atomically)
//	<root>/<volume id>/data/       what the workload sees at its mount path
//	<root>/<volume id>/*           notes of c/container and of copies (transfer.go)
//
// Single writer: Attach leases a volume to one workload and bumps the
// generation whenever the holder changes. c/container reads the lease with
// ReadMeta and refuses a mount whose lease is not the workload's own, and any
// mount of a volume that is closed because it moved to another machine
// (lease.go, D356).
//
// Volume sizes are advisory (no per-volume quota): Usage reports what is
// used, and Create refuses to start when the backing filesystem is below its
// free-space floor. Size groups (groups.go) are enforced with project quotas
// when the filesystem has them.
// Snapshots are not supported; v/btrfs and v/zfs (P2) add them.
package dir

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
	"regexp"
	"runtime"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "v/dir"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Root              string  `json:"root"`
	DefaultSizeGiB    float64 `json:"defaultSizeGiB"`
	MaxSizeGiB        float64 `json:"maxSizeGiB"`
	MinFreeGiB        float64 `json:"minFreeGiB"`
	UsageCacheSeconds float64 `json:"usageCacheSeconds"`
	ProjectIDBase     float64 `json:"projectIdBase"`
	// SetOwnerProgressMs is how often SetOwner ("Fix volume permissions") reports progress.
	SetOwnerProgressMs int `json:"setOwnerProgressMs"`
	TransferConfig
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Directory volumes",
  "properties": {
    "root": {"type": "string", "default": "", "title": "Volume directory",
      "description": "Where volumes are stored. Empty: volumes in the component's state directory (under the agent, /var/lib/kild-agent/volumes).",
      "x-ui": {"group": "Storage", "order": 1}},
    "defaultSizeGiB": {"type": "number", "default": 10, "minimum": 0.01, "maximum": 1048576, "title": "Default size",
      "description": "Size of a volume created without one. Advisory: directories have no quota.", "x-ui": {"group": "Storage", "order": 2, "unit": "GiB"}},
    "maxSizeGiB": {"type": "number", "default": 1024, "minimum": 0.01, "maximum": 1048576, "title": "Largest volume", "x-ui": {"group": "Storage", "order": 3, "unit": "GiB"}},
    "minFreeGiB": {"type": "number", "default": 1, "minimum": 0, "maximum": 1048576, "title": "Free space floor",
      "description": "Create refuses new volumes when the disk has less free space than this.", "x-ui": {"group": "Storage", "order": 4, "unit": "GiB", "advanced": true}},
    "usageCacheSeconds": {"type": "number", "default": 30, "minimum": 0, "maximum": 86400, "title": "Usage cache",
      "description": "Measuring usage walks the whole directory; results are reused for this long.", "x-ui": {"group": "Storage", "order": 5, "unit": "s", "advanced": true}},
    "projectIdBase": {"type": "integer", "default": 1000000, "minimum": 1, "maximum": 4000000000, "title": "First project id",
      "description": "Size groups take filesystem project ids from here up. Change it only if other software on this filesystem uses project ids in that range.",
      "x-ui": {"group": "Storage", "order": 6, "advanced": true}},
    "setOwnerProgressMs": {"type": "integer", "default": 1000, "minimum": 0, "maximum": 600000, "title": "Permission fix progress interval",
      "description": "How often \"Fix volume permissions\" reports how far it is (0: only when done).", "x-ui": {"group": "Storage", "order": 7, "unit": "ms", "advanced": true}},
    ` + TransferProps + `
  }
}`)

// Options let other packages register the same driver under another id (v/fake).
type Options struct {
	ID          string
	DisplayName string
	Description string
	// P3 (v/nfs, D92): the same driver on another directory.
	Icon   string
	Schema []byte // replaces v/dir's instance schema
	// Root prepares and returns the volume directory (v/nfs mounts its export
	// there) instead of the root setting. raw is the whole instance config.
	Root         func(ctx context.Context, raw json.RawMessage, stateDir string) (string, error)
	Health       func(ctx context.Context, root string) error
	Capabilities func(*volumev1.Capabilities)
	Requirements []require.Requirement // host programs it needs (D114)
	// Shared: with this config every machine has the same root (D356). The
	// driver then says so in its capabilities, if locks work there.
	Shared func(raw json.RawMessage) bool
	Fault  func(what string) bool // Transfer.Fault, for v/fake
}

// New is v/dir's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return NewWith(Options{ID: ID, DisplayName: "Directory volumes",
		Description: "Volumes stored as directories on this node. Simple and fast; size groups use project quotas where the filesystem has them; no snapshots."})(env)
}

// NewWith builds the Factory for opts.
func NewWith(o Options) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		d := newDriver(env, o)
		schema, icon := instanceSchema, "hard-drive"
		if o.Schema != nil {
			schema = o.Schema
		}
		if o.Icon != "" {
			icon = o.Icon
		}
		return &sdk.Plugin{
			Info: sdk.Info{
				ID: o.ID, Kind: "volume", Version: "0.1.0", DisplayName: o.DisplayName, Icon: icon,
				Description: o.Description, Contracts: map[string][]string{"volume": {"1.0"}},
				InstanceSchema: schema, ConfigVersion: 1, LiveReload: true, Provides: []string{"dir"}, Requirements: o.Requirements,
			},
			Configure: d.configure,
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(volumev1connect.NewVolumeServiceHandler(d, opts...))
			},
			Health: d.health,
		}, nil
	}
}

// writable creates dir and proves a file can be written in it: MkdirAll alone
// succeeds on an existing directory of a read-only mount.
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

type usageEntry struct {
	at    time.Time
	used  uint64
	files uint64
}

type driver struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	env  *sdk.Env
	opts Options
	cfg  sdk.Config[Config]

	mu       sync.Mutex // serialises every change; meta files are the truth
	root     string
	shared   bool // other machines have the same root
	usage    map[string]usageEntry
	transfer *Transfer

	quotaOnce sync.Once // project-quota detection for root; reset when root changes
	pq        *projectQuota
	pqDetail  string
}

func newDriver(env *sdk.Env, o Options) *driver {
	d := &driver{env: env, opts: o, usage: map[string]usageEntry{}}
	d.transfer = d.newTransfer()
	return d
}

func (d *driver) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := d.cfg.Set(raw)
	if err != nil {
		return err
	}
	root := c.Root
	if d.opts.Root != nil {
		if root, err = d.opts.Root(ctx, raw, d.env.StateDir); err != nil {
			return err
		}
	}
	if root == "" {
		if d.env.StateDir == "" {
			return errors.New("no volume directory: set root in the instance config")
		}
		root = filepath.Join(d.env.StateDir, "volumes")
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("volume directory %q must be an absolute path", root)
	}
	if err := writable(root); err != nil {
		return fmt.Errorf("the volume directory %s is not writable: %w. v/dir runs under the kild agent (root); a v/dir in the server can only write "+
			"its own state directory (systemd ProtectSystem=strict makes the rest read-only). Fix: leave root empty to use the state directory, "+
			"or set root to a directory the process can write (for the server: sudo systemctl edit kild, add ReadWritePaths=%s)", root, err, root)
	}
	shared := d.opts.Shared != nil && d.opts.Shared(raw)
	if shared {
		unlock, err := lockFile(ctx, filepath.Join(root, ".lock-probe"), c.wait())
		if err != nil {
			shared = false
			d.env.Logger.Warn("volumes here do not move between machines: file locks do not work on this storage, and without them two machines could write one volume. "+
				"With NFS version 3 the lock service (rpc.statd) has to run on both sides; version 4 has locks built in", "root", root, "err", err)
		} else {
			unlock()
		}
	}
	d.mu.Lock()
	if d.root != root {
		d.quotaOnce, d.pq, d.pqDetail = sync.Once{}, nil, ""
	}
	d.root, d.shared = root, shared
	pq, detail := d.quota(root)
	d.mu.Unlock()
	if pq == nil {
		d.env.Logger.Info("size groups are measured, not enforced", "why", detail)
	}
	d.env.Logger.Info("configured", "root", root)
	return nil
}

func (d *driver) health(context.Context) error {
	d.mu.Lock()
	root := d.root
	d.mu.Unlock()
	if root == "" {
		return nil
	}
	if d.opts.Health != nil {
		return d.opts.Health(context.Background(), root)
	}
	if _, err := os.Stat(root); err != nil {
		return fmt.Errorf("volume directory %s is gone: %w", root, err)
	}
	return nil
}

// ---- layout, shared with c/container ----

// idPattern is the volume id allowlist: no separators, so an id can never
// leave the root.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidID reports whether id is an acceptable volume id.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// DataPath is where a volume's data lives. id must pass ValidID.
func DataPath(root, id string) string { return filepath.Join(root, id, "data") }

// Meta is meta.json.
type Meta struct {
	VolumeID   string            `json:"volumeId"`
	SizeBytes  uint64            `json:"sizeBytes"`
	CreatedMs  int64             `json:"createdMs"`
	Labels     map[string]string `json:"labels,omitempty"`
	Generation uint64            `json:"generation"`
	Lease      *LeaseMeta        `json:"lease,omitempty"`
	Group      string            `json:"group,omitempty"` // size group id; SizeBytes is then unused

	// Which machine may write the volume (D356, lease.go). None of these is
	// written before a fence was given.
	Fence    uint64 `json:"fence,omitempty"`    // the highest number seen
	Closed   bool   `json:"closed,omitempty"`   // nothing may mount it
	Arriving bool   `json:"arriving,omitempty"` // no import is complete yet
}

// LeaseMeta is the holder of a volume.
type LeaseMeta struct {
	WorkloadID string `json:"workloadId"`
	Generation uint64 `json:"generation"`
	AcquiredMs int64  `json:"acquiredMs"`
}

// ReadMeta reads a volume's meta.json. id must pass ValidID.
func ReadMeta(root, id string) (*Meta, error) {
	data, err := os.ReadFile(filepath.Join(root, id, "meta.json"))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("volume %s: meta.json is damaged: %w", id, err)
	}
	return &m, nil
}

func writeMeta(root string, m *Meta) error { return writeMetaIn(filepath.Join(root, m.VolumeID), m) }

func writeMetaIn(dir string, m *Meta) error {
	data, _ := json.MarshalIndent(m, "", "  ")
	return replaceFile(filepath.Join(dir, "meta.json"), data)
}

// replaceFile writes a file so that after a power cut either the old or the new
// one is there, and returns when it is the new one: the file is synced before
// it takes the name, and the folder after (fsync(2)).
func replaceFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// SyncDir makes the names in a folder durable. Windows has no such call.
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// ---- helpers ----

func (d *driver) state() (Config, string, error) {
	d.mu.Lock()
	root := d.root
	d.mu.Unlock()
	if root == "" {
		return Config{}, "", connect.NewError(connect.CodeUnavailable, errors.New("v/dir is not configured yet"))
	}
	return *d.cfg.Get(), root, nil
}

// hold takes the driver's lock to change volume id. On storage other machines
// have too it is also a lock against the same driver there: two of them that
// read, decide and write meta.json at the same time could lose a fence.
func (d *driver) hold(ctx context.Context, root, id string, c Config) (release func(), err error) {
	d.mu.Lock()
	if !d.shared || !ValidID(id) {
		return d.mu.Unlock, nil
	}
	unlock, err := lockFile(ctx, filepath.Join(root, id, "lock"), c.wait())
	if errors.Is(err, fs.ErrNotExist) {
		return d.mu.Unlock, nil // no such volume (yet)
	}
	if err != nil {
		d.mu.Unlock()
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("lock volume %s on the shared storage: %w. Another machine is changing it, or the storage does not answer; try again", id, err))
	}
	return func() { unlock(); d.mu.Unlock() }, nil
}

func gib(f float64) uint64 { return uint64(f * (1 << 30)) }

func (m *Meta) proto() *volumev1.Volume { return m.Proto("dir") }

func badID(id string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volume id %q is not allowed: use 1–128 letters, digits, '.', '_' or '-', starting with a letter or digit", id))
}

// load reads a volume; callers hold d.mu.
func (d *driver) load(root, id string) (*Meta, error) {
	if !ValidID(id) {
		return nil, badID(id)
	}
	m, err := ReadMeta(root, id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no volume %q", id))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return m, nil
}

func validate(spec *volumev1.VolumeSpec, c Config) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if spec == nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "", Code: "required", Message: "spec is required"})
		return d
	}
	if !ValidID(spec.VolumeId) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/volumeId", Code: "pattern",
			Message: "volume id must be 1–128 letters, digits, '.', '_' or '-', starting with a letter or digit"})
	}
	if spec.SizeBytes > gib(c.MaxSizeGiB) && c.MaxSizeGiB > 0 {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/sizeBytes", Code: "range",
			Message: fmt.Sprintf("larger than this driver's limit of %g GiB (maxSizeGiB)", c.MaxSizeGiB)})
	}
	if spec.GroupId != "" && !ValidID(spec.GroupId) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/groupId", Code: "pattern",
			Message: "group id must be 1–128 letters, digits, '.', '_' or '-', starting with a letter or digit"})
	}
	if spec.GroupId != "" && spec.SizeBytes > 0 {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/sizeBytes", Code: "ignored",
			Message: "a volume in a size group has no size of its own: the group's max applies"})
	} else if spec.SizeBytes > 0 {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/sizeBytes", Code: "advisory",
			Message: "directory volumes have no quota: the size is shown and alerted on, not enforced"})
	}
	return d
}

// ---- service ----

func (d *driver) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	caps := &volumev1.Capabilities{Kind: "dir", Resize: true, SharedQuota: true, Files: true, SetOwner: ownersSupported, Transfer: true}
	d.mu.Lock()
	caps.Shared = d.shared
	d.mu.Unlock()
	if d.opts.Capabilities != nil {
		d.opts.Capabilities(caps)
	}
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

func (d *driver) Validate(_ context.Context, req *connect.Request[volumev1.ValidateRequest]) (*connect.Response[volumev1.ValidateResponse], error) {
	return connect.NewResponse(&volumev1.ValidateResponse{Diagnostics: validate(req.Msg.Spec, *d.cfg.Get())}), nil
}

func (d *driver) Create(ctx context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	spec := req.Msg.Spec
	if diag := validate(spec, c); len(diag.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(diag.Errors[0].Path+": "+diag.Errors[0].Message))
	}
	size := spec.SizeBytes
	if size == 0 {
		size = gib(c.DefaultSizeGiB)
	}
	release, err := d.hold(ctx, root, spec.VolumeId, c)
	if err != nil {
		return nil, err
	}
	defer release()
	if m, err := ReadMeta(root, spec.VolumeId); err == nil { // idempotent; grows only; a closed one stays as it is, and closed
		if size > m.SizeBytes && m.Group == "" && !m.Closed {
			m.SizeBytes = size
			if err := writeMeta(root, m); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
		}
		return connect.NewResponse(&volumev1.CreateResponse{Volume: volumeProto(root, m)}), nil
	}
	var group *GroupMeta
	if spec.GroupId != "" {
		if group, err = loadGroup(root, spec.GroupId); err != nil {
			return nil, err
		}
		size = 0
	}
	m := &Meta{VolumeID: spec.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels, Group: spec.GroupId}
	if err := d.makeVolume(root, m, group, c); err != nil {
		return nil, err
	}
	d.env.Logger.Info("created volume", "volume", spec.VolumeId, "sizeBytes", size)
	return connect.NewResponse(&volumev1.CreateResponse{Volume: volumeProto(root, m)}), nil
}

// makeVolume makes an empty volume; callers hold d.mu.
func (d *driver) makeVolume(root string, m *Meta, group *GroupMeta, c Config) error {
	if free, ok := freeBytes(root); ok && free < gib(c.MinFreeGiB) {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"only %.1f GiB free on the disk holding %s, below the %g GiB floor (minFreeGiB). Free up space (kild agent images prune removes unused images) or lower minFreeGiB",
			float64(free)/(1<<30), root, c.MinFreeGiB))
	}
	// Build in a temp directory and rename, so a crash never leaves a half-made volume.
	tmp, err := os.MkdirTemp(root, ".creating-"+m.VolumeID+"-")
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("create volume directory in %s: %w", root, err))
	}
	err = os.Mkdir(filepath.Join(tmp, "data"), 0o755)
	if pq, _ := d.quota(root); err == nil && group != nil && pq != nil {
		err = setProjectTree(filepath.Join(tmp, "data"), group.ProjectID)
	}
	if err == nil {
		err = writeMetaIn(tmp, m)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(root, m.VolumeID))
	}
	if err != nil {
		_ = os.RemoveAll(tmp) // best effort: the half-made volume
		return connect.NewError(connect.CodeInternal, fmt.Errorf("create volume %s: %w", m.VolumeID, err))
	}
	if err := SyncDir(root); err != nil { // the core never makes it again, so it has to be there after a power cut
		return connect.NewError(connect.CodeInternal, fmt.Errorf("create volume %s: %w", m.VolumeID, err))
	}
	return nil
}

func (d *driver) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	_, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.GetResponse{Volume: volumeProto(root, m)}), nil
}

func (d *driver) List(_ context.Context, req *connect.Request[volumev1.ListRequest]) (*connect.Response[volumev1.ListResponse], error) {
	_, root, err := d.state()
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
		if !e.IsDir() || !ValidID(e.Name()) {
			continue // .creating-*, .deleting-* and strays
		}
		m, err := ReadMeta(root, e.Name())
		if err != nil {
			d.env.Logger.Warn("skipping unreadable volume", "volume", e.Name(), "err", err)
			continue
		}
		match := true
		for k, v := range req.Msg.Labels {
			if m.Labels[k] != v {
				match = false
			}
		}
		if match {
			out.Volumes = append(out.Volumes, volumeProto(root, m))
		}
	}
	sort.Slice(out.Volumes, func(i, j int) bool { return out.Volumes[i].CreatedAtMs < out.Volumes[j].CreatedAtMs })
	return connect.NewResponse(out), nil
}

func (d *driver) Resize(ctx context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	release, err := d.hold(ctx, root, req.Msg.VolumeId, c)
	if err != nil {
		return nil, err
	}
	defer release()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	switch {
	case m.Group != "":
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is in size group %s and has no size of its own: resize the group with PutGroup, or move the volume out with SetVolumeGroup", m.VolumeID, m.Group))
	case req.Msg.SizeBytes < m.SizeBytes:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volumes only grow: %d bytes is smaller than the current %d. To shrink, create a smaller volume and copy the data", req.Msg.SizeBytes, m.SizeBytes))
	case c.MaxSizeGiB > 0 && req.Msg.SizeBytes > gib(c.MaxSizeGiB):
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("larger than this driver's limit of %g GiB (maxSizeGiB)", c.MaxSizeGiB))
	}
	m.SizeBytes = req.Msg.SizeBytes
	if err := writeMeta(root, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&volumev1.ResizeResponse{Volume: volumeProto(root, m)}), nil
}

func (d *driver) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	unlock, err := d.transfer.Lock(ctx, req.Msg.VolumeId, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	release, err := d.hold(ctx, root, req.Msg.VolumeId, c)
	if err != nil {
		return nil, err
	}
	defer release()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	if m.Lease != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s: stop and detach it first", m.VolumeID, m.Lease.WorkloadID))
	}
	if d.shared && m.Closed { // elsewhere this is the old copy; here it is all there is
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s is between two machines, and both have the same files on this storage: deleting it here would delete them for both. "+
				"Start its service once on the machine it belongs to, then delete it; or remove %s by hand", m.VolumeID, filepath.Join(root, m.VolumeID)))
	}
	// Rename first, so the volume disappears atomically even if removal is slow or fails.
	trash := filepath.Join(root, fmt.Sprintf(".deleting-%s-%d", m.VolumeID, time.Now().UnixNano()))
	if err := os.Rename(filepath.Join(root, m.VolumeID), trash); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	delete(d.usage, m.VolumeID)
	go func() {
		if err := os.RemoveAll(trash); err != nil { // RemoveAll never follows symlinks
			d.env.Logger.Warn("volume data left behind", "dir", trash, "err", err)
		}
	}()
	d.env.Logger.Info("deleted volume", "volume", m.VolumeID)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

func (d *driver) Attach(ctx context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	release, err := d.hold(ctx, root, req.Msg.VolumeId, c)
	if err != nil {
		return nil, err
	}
	defer release()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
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
	v := m.proto()
	return connect.NewResponse(&volumev1.AttachResponse{Lease: proto.Clone(v.Lease).(*volumev1.Lease), Volume: v}), nil
}

func (d *driver) Detach(ctx context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	release, err := d.hold(ctx, root, req.Msg.VolumeId, c)
	if err != nil {
		return nil, err
	}
	defer release()
	m, err := d.load(root, req.Msg.VolumeId)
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

func (d *driver) Usage(_ context.Context, req *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	size := volumeProto(root, m).SizeBytes
	cached := d.measure(root, m.VolumeID, c)
	d.mu.Unlock()
	free, _ := freeBytes(root)
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: cached.used, SizeBytes: size, FreeBytes: free, TotalBytes: totalBytes(root), Files: cached.files, MeasuredAtMs: cached.at.UnixMilli()}), nil
}

// measure walks a volume's data (cached for usageCacheSeconds); callers hold d.mu.
// shortcut: the walk holds d.mu, so a cache miss on a huge volume pauses other
// calls; measure outside the lock if volumes get that big.
func (d *driver) measure(root, id string, c Config) usageEntry {
	cached, ok := d.usage[id]
	if ok && time.Since(cached.at) <= time.Duration(c.UsageCacheSeconds*float64(time.Second)) {
		return cached
	}
	cached = usageEntry{at: time.Now()}
	// Lstat only, never follows links.
	_ = filepath.WalkDir(DataPath(root, id), func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil // a file deleted mid-walk
		}
		if info, err := e.Info(); err == nil {
			cached.used += uint64(max(0, info.Size()))
			cached.files++
		}
		return nil
	})
	d.usage[id] = cached
	return cached
}

// ---- copies on other machines ----

func (d *driver) newTransfer() *Transfer {
	return &Transfer{Log: d.env.Logger, Mu: &d.mu, Fault: d.opts.Fault,
		State: func() (TransferConfig, string, error) {
			c, root, err := d.state()
			return c.TransferConfig, root, err
		},
		Validate: func(spec *volumev1.VolumeSpec) error {
			if diag := validate(spec, *d.cfg.Get()); len(diag.Errors) > 0 {
				return connect.NewError(connect.CodeInvalidArgument, errors.New(diag.Errors[0].Path+": "+diag.Errors[0].Message))
			}
			return nil
		},
		Create: func(_ context.Context, m *Meta) error {
			c := *d.cfg.Get()
			if m.SizeBytes == 0 {
				m.SizeBytes = gib(c.DefaultSizeGiB)
			}
			return d.makeVolume(d.root, m, nil, c)
		},
		Grow: func(_ context.Context, m *Meta, size uint64) error { m.SizeBytes = size; return nil },
		Free: func(context.Context) (int64, bool) {
			c, root, err := d.state()
			free, ok := freeBytes(root)
			return int64(min(free, math.MaxInt64)) - int64(gib(c.MinFreeGiB)), ok && err == nil //nolint:gosec // bounded
		},
		Changed: func(id string) { delete(d.usage, id) },
	}
}

// noTransfer refuses copies on a driver whose capabilities hook turns them off.
func (d *driver) noTransfer() error {
	if d.opts.Capabilities == nil {
		return nil
	}
	caps := &volumev1.Capabilities{Transfer: true}
	d.opts.Capabilities(caps)
	if caps.Transfer {
		return nil
	}
	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s does not copy volumes to other machines: its storage is reached from every machine that has the same settings, or take a backup and restore it there", d.opts.ID))
}

func (d *driver) Export(ctx context.Context, req *connect.Request[volumev1.ExportRequest], stream *connect.ServerStream[volumev1.ExportResponse]) error {
	if err := d.noTransfer(); err != nil {
		return err
	}
	return d.transfer.Export(ctx, req, stream)
}

func (d *driver) Import(ctx context.Context, stream *connect.ClientStream[volumev1.ImportRequest]) (*connect.Response[volumev1.ImportResponse], error) {
	if err := d.noTransfer(); err != nil {
		return nil, err
	}
	return d.transfer.Import(ctx, stream)
}

// InstanceSchema is v/dir's instance schema, for drivers that extend it (v/nfs).
func InstanceSchema() []byte { return append([]byte(nil), instanceSchema...) }
