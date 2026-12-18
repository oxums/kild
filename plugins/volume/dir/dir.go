// Package dir is v/dir: volumes as plain host directories (docs/05, "Volumes").
//
// Layout under the configured root:
//
//	<root>/<volume id>/meta.json   spec, generation, lease (written atomically)
//	<root>/<volume id>/data/       what the workload sees at its mount path
//
// Single writer: Attach leases a volume to one workload and bumps the
// generation whenever the holder changes. c/container reads the lease with
// ReadMeta and refuses a mount whose lease is not the workload's own.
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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
      "description": "How often \"Fix volume permissions\" reports how far it is (0: only when done).", "x-ui": {"group": "Storage", "order": 7, "unit": "ms", "advanced": true}}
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
}

// New is v/dir's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return NewWith(Options{ID: ID, DisplayName: "Directory volumes",
		Description: "Volumes stored as directories on this node. Simple and fast; size groups use project quotas where the filesystem has them; no snapshots."})(env)
}

// NewWith builds the Factory for opts.
func NewWith(o Options) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		d := &driver{env: env, opts: o, usage: map[string]usageEntry{}}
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

	mu    sync.Mutex // serialises every change; meta files are the truth
	root  string
	usage map[string]usageEntry

	quotaOnce sync.Once // project-quota detection for root; reset when root changes
	pq        *projectQuota
	pqDetail  string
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
	d.mu.Lock()
	if d.root != root {
		d.quotaOnce, d.pq, d.pqDetail = sync.Once{}, nil, ""
	}
	d.root = root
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
	path := filepath.Join(dir, "meta.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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

func gib(f float64) uint64 { return uint64(f * (1 << 30)) }

func (m *Meta) proto() *volumev1.Volume {
	v := &volumev1.Volume{VolumeId: m.VolumeID, Kind: "dir", SizeBytes: m.SizeBytes, CreatedAtMs: m.CreatedMs, Labels: m.Labels, Generation: m.Generation}
	if m.Lease != nil {
		v.Lease = &volumev1.Lease{WorkloadId: m.Lease.WorkloadID, Generation: m.Lease.Generation, AcquiredAtMs: m.Lease.AcquiredMs}
	}
	return v
}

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
	caps := &volumev1.Capabilities{Kind: "dir", Resize: true, SharedQuota: true, Files: true, SetOwner: ownersSupported}
	if d.opts.Capabilities != nil {
		d.opts.Capabilities(caps)
	}
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

func (d *driver) Validate(_ context.Context, req *connect.Request[volumev1.ValidateRequest]) (*connect.Response[volumev1.ValidateResponse], error) {
	return connect.NewResponse(&volumev1.ValidateResponse{Diagnostics: validate(req.Msg.Spec, *d.cfg.Get())}), nil
}

func (d *driver) Create(_ context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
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
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, err := ReadMeta(root, spec.VolumeId); err == nil { // idempotent; grows only
		if size > m.SizeBytes && m.Group == "" {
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
	if free, ok := freeBytes(root); ok && free < gib(c.MinFreeGiB) {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"only %.1f GiB free on the disk holding %s, below the %g GiB floor (minFreeGiB). Free up space (kild agent images prune removes unused images) or lower minFreeGiB",
			float64(free)/(1<<30), root, c.MinFreeGiB))
	}
	// Build in a temp directory and rename, so a crash never leaves a half-made volume.
	tmp, err := os.MkdirTemp(root, ".creating-"+spec.VolumeId+"-")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create volume directory in %s: %w", root, err))
	}
	m := &Meta{VolumeID: spec.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels, Group: spec.GroupId}
	err = os.Mkdir(filepath.Join(tmp, "data"), 0o755)
	if pq, _ := d.quota(root); err == nil && group != nil && pq != nil {
		err = setProjectTree(filepath.Join(tmp, "data"), group.ProjectID)
	}
	if err == nil {
		err = writeMetaIn(tmp, m)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(root, spec.VolumeId))
	}
	if err != nil {
		_ = os.RemoveAll(tmp) // best effort: the half-made volume
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create volume %s: %w", spec.VolumeId, err))
	}
	d.env.Logger.Info("created volume", "volume", spec.VolumeId, "sizeBytes", size)
	return connect.NewResponse(&volumev1.CreateResponse{Volume: volumeProto(root, m)}), nil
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

func (d *driver) Resize(_ context.Context, req *connect.Request[volumev1.ResizeRequest]) (*connect.Response[volumev1.ResizeResponse], error) {
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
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

func (d *driver) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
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
	if m.Lease != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is attached to workload %s: stop and detach it first", m.VolumeID, m.Lease.WorkloadID))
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

func (d *driver) Attach(_ context.Context, req *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	_, root, err := d.state()
	if err != nil {
		return nil, err
	}
	if req.Msg.WorkloadId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workload id is required"))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := d.load(root, req.Msg.VolumeId)
	if err != nil {
		return nil, err
	}
	switch {
	case m.Lease != nil && m.Lease.WorkloadID == req.Msg.WorkloadId: // idempotent
	case m.Lease != nil && !req.Msg.TakeOver:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s is attached to workload %s (single writer). Stop that workload first, then attach with take_over",
			m.VolumeID, m.Lease.WorkloadID))
	default:
		m.Generation++
		m.Lease = &LeaseMeta{WorkloadID: req.Msg.WorkloadId, Generation: m.Generation, AcquiredMs: time.Now().UnixMilli()}
		if err := writeMeta(root, m); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		d.env.Logger.Info("attached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId, "generation", m.Generation)
	}
	v := m.proto()
	return connect.NewResponse(&volumev1.AttachResponse{Lease: proto.Clone(v.Lease).(*volumev1.Lease), Volume: v}), nil
}

func (d *driver) Detach(_ context.Context, req *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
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
	l := m.Lease
	if l == nil || l.WorkloadID != req.Msg.WorkloadId || req.Msg.Generation != 0 && req.Msg.Generation != l.Generation {
		return connect.NewResponse(&volumev1.DetachResponse{}), nil // stale: someone else holds it now
	}
	m.Lease = nil
	if err := writeMeta(root, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d.env.Logger.Info("detached volume", "volume", m.VolumeID, "workload", req.Msg.WorkloadId)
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
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: cached.used, SizeBytes: size, FreeBytes: free, Files: cached.files, MeasuredAtMs: cached.at.UnixMilli()}), nil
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

// InstanceSchema is v/dir's instance schema, for drivers that extend it (v/nfs).
func InstanceSchema() []byte { return append([]byte(nil), instanceSchema...) }
