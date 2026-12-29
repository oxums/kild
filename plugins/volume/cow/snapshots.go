package cow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
)

// snapDir holds snapshot records (and, for some backends, snapshot data).
// It starts with a dot, so it is never a volume id.
const snapDir = ".snapshots"

// SnapshotsDir is where records live under root.
func SnapshotsDir(root string) string { return filepath.Join(root, snapDir) }

// Record is <root>/.snapshots/<id>.json. Snapshots are independent records:
// they outlive the volume they were taken of where the backend allows it.
type Record struct {
	SnapshotID      string            `json:"snapshotId"`
	VolumeID        string            `json:"volumeId"`
	CreatedMs       int64             `json:"createdMs"`
	Labels          map[string]string `json:"labels,omitempty"`
	SizeBytes       uint64            `json:"sizeBytes"`       // the volume's size when taken; the smallest a clone may be
	ReferencedBytes uint64            `json:"referencedBytes"` // data in the volume when taken
	Ref             string            `json:"ref"`             // the backend's handle: a path or a dataset@snapshot
}

func recordPath(root, id string) string { return filepath.Join(SnapshotsDir(root), id+".json") }

// readRecord returns the record, nil if there is none.
func readRecord(root, id string) (*Record, error) {
	data, err := os.ReadFile(recordPath(root, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("snapshot %s: its record is damaged: %w", id, err)
	}
	return &r, nil
}

func readRecords(root string, log func(id string, err error)) ([]*Record, error) {
	entries, err := os.ReadDir(SnapshotsDir(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !dir.ValidID(id) {
			continue
		}
		r, err := readRecord(root, id)
		if err != nil || r == nil {
			log(id, err)
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (r *Record) proto(s Sizes) *volumev1.VolumeSnapshot {
	ref := r.ReferencedBytes
	if s.Referenced > 0 {
		ref = s.Referenced
	}
	return &volumev1.VolumeSnapshot{SnapshotId: r.SnapshotID, VolumeId: r.VolumeID, CreatedAtMs: r.CreatedMs, Labels: r.Labels, UsedBytes: s.Used, ReferencedBytes: ref}
}

// live returns rec's sizes if the backend still has it; callers hold d.mu.
func live(ctx context.Context, be Backend, rec *Record) (Sizes, bool, error) {
	m, err := be.Live(ctx, []*Record{rec})
	if err != nil {
		return Sizes{}, false, err
	}
	s, ok := m[rec.SnapshotID]
	return s, ok, nil
}

func (d *Driver) Snapshot(ctx context.Context, req *connect.Request[volumev1.SnapshotRequest]) (*connect.Response[volumev1.SnapshotResponse], error) {
	snaps, _, err := d.take(ctx, []*volumev1.SnapshotRequest{req.Msg})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.SnapshotResponse{SnapshotId: snaps[0].SnapshotId, CreatedAtMs: snaps[0].CreatedAtMs, Snapshot: snaps[0]}), nil
}

func (d *Driver) SnapshotGroup(ctx context.Context, req *connect.Request[volumev1.SnapshotGroupRequest]) (*connect.Response[volumev1.SnapshotGroupResponse], error) {
	snaps, spread, err := d.take(ctx, req.Msg.Snapshots)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.SnapshotGroupResponse{Snapshots: snaps, SpreadMs: spread}), nil
}

// take makes snapshots, all of them or none. What is slow comes first, so that
// they are as close together as the filesystem can take them; spread is the
// time between them in milliseconds, 0 when it took them in one step.
func (d *Driver) take(ctx context.Context, reqs []*volumev1.SnapshotRequest) (snaps []*volumev1.VolumeSnapshot, spread int64, err error) {
	c, root, be, err := d.state()
	if err != nil {
		return nil, 0, err
	}
	if len(reqs) == 0 {
		return nil, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("name at least one volume to take a snapshot of"))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	recs := make([]*Record, len(reqs))
	seen := map[string]bool{}
	for i, r := range reqs {
		if seen["v"+r.GetVolumeId()] || seen["s"+r.GetSnapshotId()] {
			return nil, 0, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("volume %s or snapshot id %s is named twice in one group", r.GetVolumeId(), r.GetSnapshotId()))
		}
		seen["v"+r.GetVolumeId()], seen["s"+r.GetSnapshotId()] = true, true
		if recs[i], err = d.ready(ctx, c, root, be, r); err != nil {
			return nil, 0, err
		}
	}
	defer func() {
		if err == nil {
			return
		}
		for _, r := range recs { // without its record nobody can see one that was made
			if derr := be.DeleteSnapshot(context.WithoutCancel(ctx), r.SnapshotID, r.Ref); derr != nil {
				d.env.Logger.Warn("a snapshot of a failed group is left behind", "snapshot", r.SnapshotID, "volume", r.VolumeID, "err", derr)
			}
			_ = os.Remove(recordPath(root, r.SnapshotID))
		}
	}()
	start := time.Now()
	if g, ok := be.(Grouper); ok && len(recs) > 1 {
		if err := g.SnapshotGroup(ctx, recs); err != nil {
			return nil, 0, backendErr(fmt.Errorf("snapshot %d volumes together: %w", len(recs), err))
		}
	} else {
		for _, r := range recs {
			if r.Ref, err = be.Snapshot(ctx, r.VolumeID, dir.DataPath(root, r.VolumeID), r.SnapshotID); err != nil {
				return nil, 0, backendErr(fmt.Errorf("snapshot volume %s: %w", r.VolumeID, err))
			}
		}
		if len(recs) > 1 {
			spread = time.Since(start).Milliseconds() + 1 // rounded up: 0 says "in one step"
		}
	}
	now := time.Now().UnixMilli()
	for _, r := range recs {
		r.CreatedMs = now
		if err := writeJSON(recordPath(root, r.SnapshotID), r); err != nil {
			return nil, 0, connect.NewError(connect.CodeInternal, err)
		}
		snaps = append(snaps, r.proto(Sizes{}))
	}
	for _, r := range recs {
		d.env.Logger.Info("snapshot taken", "snapshot", r.SnapshotID, "volume", r.VolumeID)
	}
	return snaps, spread, nil
}

// ready checks that a snapshot can be taken, and does what takes long: the
// record of a snapshot about to be made, without its reference. Callers hold d.mu.
func (d *Driver) ready(ctx context.Context, c Common, root string, be Backend, req *volumev1.SnapshotRequest) (*Record, error) {
	sid := req.GetSnapshotId()
	if !dir.ValidID(sid) {
		return nil, badID("snapshot", sid)
	}
	m, err := load(root, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if m.Arriving { // half a copy would look like a backup
		return nil, m.ClosedErr()
	}
	old, err := readRecord(root, sid)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if old != nil {
		_, ok, err := live(ctx, be, old)
		if err != nil {
			return nil, backendErr(err)
		}
		if ok {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("snapshot %s already exists (of volume %s): pick another id, or delete it first", sid, old.VolumeID))
		}
		d.env.Logger.Info("reusing the id of a snapshot that no longer exists", "snapshot", sid)
	}
	// A snapshot without a record is left by a crash between the two steps below: clear it.
	ref := ""
	if old != nil {
		ref = old.Ref
	}
	if err := be.DeleteSnapshot(ctx, sid, ref); err != nil {
		return nil, backendErr(fmt.Errorf("clear what an earlier failed snapshot %s left: %w", sid, err))
	}
	u, err := d.measure(ctx, be, root, m.VolumeID, c)
	if err != nil {
		return nil, backendErr(err)
	}
	return &Record{SnapshotID: sid, VolumeID: m.VolumeID, Labels: req.GetLabels(), SizeBytes: m.SizeBytes, ReferencedBytes: u.used}, nil
}

func (d *Driver) ListSnapshots(ctx context.Context, req *connect.Request[volumev1.ListSnapshotsRequest]) (*connect.Response[volumev1.ListSnapshotsResponse], error) {
	_, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	recs, err := readRecords(root, func(id string, err error) {
		d.env.Logger.Warn("skipping unreadable snapshot record", "snapshot", id, "err", err)
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var want []*Record
	for _, r := range recs {
		if (req.Msg.VolumeId == "" || r.VolumeID == req.Msg.VolumeId) && labelsMatch(r.Labels, req.Msg.Labels) {
			want = append(want, r)
		}
	}
	out := &volumev1.ListSnapshotsResponse{}
	if len(want) == 0 {
		return connect.NewResponse(out), nil
	}
	alive, err := be.Live(ctx, want)
	if err != nil {
		return nil, backendErr(err)
	}
	for _, r := range want {
		if s, ok := alive[r.SnapshotID]; ok { // gone or kept alive only for its clones: hidden
			out.Snapshots = append(out.Snapshots, r.proto(s))
		}
	}
	sort.Slice(out.Snapshots, func(i, j int) bool {
		a, b := out.Snapshots[i], out.Snapshots[j]
		if a.CreatedAtMs != b.CreatedAtMs {
			return a.CreatedAtMs > b.CreatedAtMs
		}
		return a.SnapshotId > b.SnapshotId
	})
	return connect.NewResponse(out), nil
}

func (d *Driver) DeleteSnapshot(ctx context.Context, req *connect.Request[volumev1.DeleteSnapshotRequest]) (*connect.Response[volumev1.DeleteSnapshotResponse], error) {
	_, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	sid := req.Msg.SnapshotId
	if !dir.ValidID(sid) {
		return nil, badID("snapshot", sid)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rec, err := readRecord(root, sid)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	ref := ""
	if rec != nil {
		ref = rec.Ref
	}
	if err := be.DeleteSnapshot(ctx, sid, ref); err != nil {
		return nil, backendErr(fmt.Errorf("delete snapshot %s: %w", sid, err))
	}
	if err := os.Remove(recordPath(root, sid)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if rec != nil {
		d.env.Logger.Info("snapshot deleted", "snapshot", sid, "volume", rec.VolumeID)
	}
	return connect.NewResponse(&volumev1.DeleteSnapshotResponse{}), nil
}

func (d *Driver) Clone(ctx context.Context, req *connect.Request[volumev1.CloneRequest]) (*connect.Response[volumev1.CloneResponse], error) {
	v, err := d.fromSnapshot(ctx, req.Msg.SnapshotId, req.Msg.Spec, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.CloneResponse{Volume: v}), nil
}

func (d *Driver) Restore(ctx context.Context, req *connect.Request[volumev1.RestoreRequest]) (*connect.Response[volumev1.RestoreResponse], error) {
	v, err := d.fromSnapshot(ctx, req.Msg.SnapshotId, req.Msg.Spec, true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.RestoreResponse{Volume: v}), nil
}

// fromSnapshot is Clone (independent false) and Restore: always a new volume.
func (d *Driver) fromSnapshot(ctx context.Context, sid string, spec *volumev1.VolumeSpec, independent bool) (*volumev1.Volume, error) {
	c, root, be, err := d.state()
	if err != nil {
		return nil, err
	}
	if !dir.ValidID(sid) {
		return nil, badID("snapshot", sid)
	}
	if err := diagErr(validate(spec, c, be.Quota())); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rec, err := readRecord(root, sid)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if rec != nil {
		if _, ok, err := live(ctx, be, rec); err != nil {
			return nil, backendErr(err)
		} else if !ok {
			rec = nil
		}
	}
	if rec == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no snapshot %q: list them with ListSnapshots", sid))
	}
	if _, err := dir.ReadMeta(root, spec.VolumeId); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("volume %s already exists: a snapshot always becomes a new volume, so pick an id that is not in use", spec.VolumeId))
	}
	size := spec.SizeBytes
	if size == 0 {
		size = rec.SizeBytes
	}
	if size == 0 {
		size = gib(c.DefaultSizeGiB)
	}
	if size < rec.SizeBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"snapshot %s was taken of a %d-byte volume; a volume made from it can't be smaller. Use size_bytes ≥ %d, or 0 for the default", sid, rec.SizeBytes, rec.SizeBytes))
	}
	if err := d.checkFree(ctx, be, root, c); err != nil {
		return nil, err
	}
	m := &dir.Meta{VolumeID: spec.VolumeId, SizeBytes: size, CreatedMs: time.Now().UnixMilli(), Labels: spec.Labels}
	if err := d.newVolume(ctx, be, root, m, func(path string) error { return be.Clone(ctx, rec, m.VolumeID, path, size, independent) }); err != nil {
		return nil, err
	}
	d.env.Logger.Info("volume made from snapshot", "volume", m.VolumeID, "snapshot", sid, "independent", independent)
	return volumeProto(m), nil
}
