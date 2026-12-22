package dir

// Size groups (D48): a shared quota for the volumes that join it. Each group
// gets a filesystem project id; member data directories are tagged with it,
// so the kernel counts (and, with project quotas on, limits) their blocks
// together. This is how xfs_quota "project" and ext4 prjquota work
// (xfs_quota(8), "PROJECT QUOTA"; ext4 project quota, Linux 4.5). Without
// project quotas the driver reports usage by walking the members and warns
// at the limit without blocking writes.
//
// Layout: <root>/.groups/<group id>.json; volumes name their group in meta.json.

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
)

// GroupMeta is <root>/.groups/<id>.json.
type GroupMeta struct {
	GroupID   string `json:"groupId"`
	MaxBytes  uint64 `json:"maxBytes"`
	ProjectID uint32 `json:"projectId"`
	CreatedMs int64  `json:"createdMs"`
}

func groupsDir(root string) string { return filepath.Join(root, ".groups") }

func badGroupID(id string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("group id %q is not allowed: use 1–128 letters, digits, '.', '_' or '-', starting with a letter or digit", id))
}

// loadGroup reads a group; callers hold d.mu.
func loadGroup(root, id string) (*GroupMeta, error) {
	if !ValidID(id) {
		return nil, badGroupID(id)
	}
	data, err := os.ReadFile(filepath.Join(groupsDir(root), id+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no size group %q: create it with PutGroup first", id))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var g GroupMeta
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("size group %s: its file is damaged: %w", id, err))
	}
	return &g, nil
}

func writeGroup(root string, g *GroupMeta) error {
	if err := os.MkdirAll(groupsDir(root), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(g, "", "  ")
	path := filepath.Join(groupsDir(root), g.GroupID+".json")
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func allGroups(root string) ([]*GroupMeta, error) {
	entries, err := os.ReadDir(groupsDir(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*GroupMeta
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && ValidID(id) {
			if g, err := loadGroup(root, id); err == nil {
				out = append(out, g)
			}
		}
	}
	return out, nil
}

// members lists the volumes in a group; callers hold d.mu.
func members(root, gid string) []*Meta {
	entries, _ := os.ReadDir(root)
	var out []*Meta
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		if m, err := ReadMeta(root, e.Name()); err == nil && m.Group == gid {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VolumeID < out[j].VolumeID })
	return out
}

// quota returns the project-quota handle for root, or nil and why not (with the fix).
func (d *driver) quota(root string) (*projectQuota, string) {
	d.quotaOnce.Do(func() { d.pq, d.pqDetail = openProjectQuota(root) })
	return d.pq, d.pqDetail
}

// groupView builds a Group with usage; callers hold d.mu.
func (d *driver) groupView(root string, g *GroupMeta, c Config) *volumev1.Group {
	out := &volumev1.Group{GroupId: g.GroupID, MaxBytes: g.MaxBytes, MeasuredAtMs: time.Now().UnixMilli()}
	ms := members(root, g.GroupID)
	for _, m := range ms {
		out.VolumeIds = append(out.VolumeIds, m.VolumeID)
	}
	pq, detail := d.quota(root)
	if pq != nil {
		used, err := pq.used(g.ProjectID)
		if err == nil {
			out.UsedBytes, out.Enforced = used, true
			return out
		}
		detail = "reading the project quota failed: " + err.Error()
	}
	out.EnforcementDetail = detail
	for _, m := range ms {
		u := d.measure(root, m.VolumeID, c)
		out.UsedBytes += u.used
		out.MeasuredAtMs = min(out.MeasuredAtMs, u.at.UnixMilli())
	}
	if out.UsedBytes >= g.MaxBytes && g.MaxBytes > 0 {
		d.env.Logger.Warn("size group is full; writes are not blocked because the filesystem has no project quotas",
			"group", g.GroupID, "usedBytes", out.UsedBytes, "maxBytes", g.MaxBytes, "fix", detail)
	}
	return out
}

// volumeProto is m as a Volume; a member's size is its group's max.
func volumeProto(root string, m *Meta) *volumev1.Volume {
	v := m.proto()
	if m.Group != "" {
		v.GroupId = m.Group
		if g, err := loadGroup(root, m.Group); err == nil {
			v.SizeBytes = g.MaxBytes
		}
	}
	return v
}

// retag moves a volume's data into project projid (0: out of every group).
func (d *driver) retag(root, id string, projid uint32) error {
	pq, _ := d.quota(root)
	if pq == nil {
		return nil // nothing to tag: usage is measured by walking
	}
	if err := setProjectTree(DataPath(root, id), projid); err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("tag volume %s with project %d: %w", id, projid, err))
	}
	return nil
}

func (d *driver) PutGroup(_ context.Context, req *connect.Request[volumev1.PutGroupRequest]) (*connect.Response[volumev1.PutGroupResponse], error) {
	if err := d.groupsOff(); err != nil {
		return nil, err
	}
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	id, maxBytes := req.Msg.GroupId, req.Msg.MaxBytes
	if !ValidID(id) {
		return nil, badGroupID(id)
	}
	if maxBytes == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("max_bytes must be positive"))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	g, err := loadGroup(root, id)
	if connect.CodeOf(err) == connect.CodeNotFound {
		g = &GroupMeta{GroupID: id, CreatedMs: time.Now().UnixMilli()}
		if g.ProjectID, err = nextProjectID(root, c.ProjectIDBase); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if used := d.groupView(root, g, c).UsedBytes; maxBytes < used {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"size group %s already uses %d bytes; its max can't go below that. Free space in its volumes or pick at least %d", id, used, used))
	}
	g.MaxBytes = maxBytes
	if pq, _ := d.quota(root); pq != nil {
		if err := pq.setLimit(g.ProjectID, maxBytes); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("set the project quota for size group %s: %w", id, err))
		}
	}
	if err := writeGroup(root, g); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d.env.Logger.Info("size group set", "group", id, "maxBytes", maxBytes, "projectId", g.ProjectID)
	return connect.NewResponse(&volumev1.PutGroupResponse{Group: d.groupView(root, g, c)}), nil
}

func nextProjectID(root string, base float64) (uint32, error) {
	gs, err := allGroups(root)
	if err != nil {
		return 0, connect.NewError(connect.CodeInternal, err)
	}
	used := map[uint32]bool{}
	for _, g := range gs {
		used[g.ProjectID] = true
	}
	if base < 1 {
		base = 1_000_000 // configs saved before projectIdBase existed
	}
	for id := uint32(base); id != 0; id++ { //nolint:gosec // schema bounds base to uint32
		if !used[id] {
			return id, nil
		}
	}
	return 0, connect.NewError(connect.CodeResourceExhausted, errors.New("no free project id: lower projectIdBase"))
}

func (d *driver) GetGroup(_ context.Context, req *connect.Request[volumev1.GetGroupRequest]) (*connect.Response[volumev1.GetGroupResponse], error) {
	if err := d.groupsOff(); err != nil {
		return nil, err
	}
	c, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	g, err := loadGroup(root, req.Msg.GroupId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&volumev1.GetGroupResponse{Group: d.groupView(root, g, c)}), nil
}

func (d *driver) DeleteGroup(_ context.Context, req *connect.Request[volumev1.DeleteGroupRequest]) (*connect.Response[volumev1.DeleteGroupResponse], error) {
	if err := d.groupsOff(); err != nil {
		return nil, err
	}
	_, root, err := d.state()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	g, err := loadGroup(root, req.Msg.GroupId)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return connect.NewResponse(&volumev1.DeleteGroupResponse{}), nil // idempotent
	}
	if err != nil {
		return nil, err
	}
	if ms := members(root, g.GroupID); len(ms) > 0 {
		ids := make([]string, len(ms))
		for i, m := range ms {
			ids[i] = m.VolumeID
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"size group %s still has volumes (%s): move them out with SetVolumeGroup first", g.GroupID, strings.Join(ids, ", ")))
	}
	if pq, _ := d.quota(root); pq != nil {
		_ = pq.setLimit(g.ProjectID, 0) // best effort: an unused project with no limit is harmless
	}
	if err := os.Remove(filepath.Join(groupsDir(root), g.GroupID+".json")); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d.env.Logger.Info("size group deleted", "group", g.GroupID)
	return connect.NewResponse(&volumev1.DeleteGroupResponse{}), nil
}

func (d *driver) SetVolumeGroup(_ context.Context, req *connect.Request[volumev1.SetVolumeGroupRequest]) (*connect.Response[volumev1.SetVolumeGroupResponse], error) {
	if err := d.groupsOff(); err != nil {
		return nil, err
	}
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
	if err := m.ClosedErr(); err != nil {
		return nil, err
	}
	gid := req.Msg.GroupId
	if gid == m.Group {
		return connect.NewResponse(&volumev1.SetVolumeGroupResponse{Volume: volumeProto(root, m)}), nil
	}
	// shortcut: retagging walks the volume under d.mu, which pauses other calls on big volumes; move it out of the lock if that bites.
	if gid == "" {
		if err := d.retag(root, m.VolumeID, 0); err != nil {
			return nil, err
		}
		m.Group, m.SizeBytes = "", req.Msg.SizeBytes
		if m.SizeBytes == 0 {
			m.SizeBytes = gib(c.DefaultSizeGiB)
		}
	} else {
		g, err := loadGroup(root, gid)
		if err != nil {
			return nil, err
		}
		used, mine := d.groupView(root, g, c).UsedBytes, d.measure(root, m.VolumeID, c).used
		if used+mine > g.MaxBytes {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
				"volume %s uses %d bytes and size group %s already holds %d of %d: raise the group's max to at least %d first",
				m.VolumeID, mine, gid, used, g.MaxBytes, used+mine))
		}
		if err := d.retag(root, m.VolumeID, g.ProjectID); err != nil {
			return nil, err
		}
		m.Group, m.SizeBytes = gid, 0
	}
	if err := writeMeta(root, m); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d.env.Logger.Info("volume group changed", "volume", m.VolumeID, "group", gid)
	return connect.NewResponse(&volumev1.SetVolumeGroupResponse{Volume: volumeProto(root, m)}), nil
}

// groupsOff refuses size groups on a driver whose capabilities hook turns
// shared_quota off (v/nfs: project quotas do not apply over NFS).
func (d *driver) groupsOff() error {
	if d.opts.Capabilities == nil {
		return nil
	}
	caps := &volumev1.Capabilities{SharedQuota: true}
	d.opts.Capabilities(caps)
	if caps.SharedQuota {
		return nil
	}
	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s has no size groups: project quotas do not apply to its storage. Give each volume its own size, or use v/dir on XFS or ext4 for groups", d.opts.ID))
}
