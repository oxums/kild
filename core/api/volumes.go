package api

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/store"
)

// Volumes attached to a service (D46): up to limits.service.volumes, each
// mounted at a path unique in the service, each volume on one service only
// (single writer). Attach, detach and mount-path edits are a ResourcePatch's
// `volumes` list; resizing is the volume's `config.sizeBytes` (grow only);
// deleting a volume also detaches it, in the same draft.

var setServiceVolumes = config.NewInt("limits.service.volumes", 3,
	config.Desc("Volumes per service", "How many volumes one service can have attached. Several volumes still mean a single replica."),
	config.Range(1, 16), config.In(config.ScopeInstance, config.ScopeProject))

// VolumeMount attaches a volume resource to a service.
type VolumeMount struct {
	Volume    string `json:"volume" doc:"The volume resource's id."`
	MountPath string `json:"mountPath" doc:"Absolute path inside the service; unique per service."`
}

func (s *Server) serviceVolumeLimit(e *domain.Environment) int {
	return setServiceVolumes.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}})
}

// checkVolumes validates a service's new attachment list against the draft
// and returns it as stored attachments (mount paths cleaned).
func checkVolumes(draft *domain.Document, id string, cur *domain.Resource, mounts []VolumeMount, limit int) ([]domain.VolumeAttachment, error) {
	if !deployable(cur.Kind) {
		return nil, problem(http.StatusUnprocessableEntity, "volumes_unsupported", "Volumes can't be attached here", fmt.Sprintf("A %s can't have volumes attached.", cur.Kind))
	}
	if len(mounts) > limit {
		return nil, problem(http.StatusUnprocessableEntity, "volume_limit", "Too many volumes",
			fmt.Sprintf("A service can have %d volumes attached (limits.service.volumes).", limit))
	}
	out := make([]domain.VolumeAttachment, 0, len(mounts))
	paths := map[string]string{}
	listed := map[string]bool{}
	keep := map[string]domain.VolumeAttachment{}
	for _, va := range cur.Volumes {
		keep[va.Volume] = va
	}
	for _, m := range mounts {
		if listed[m.Volume] {
			return nil, fmt.Errorf("%w: volume %s is listed twice", store.ErrInvalid, m.Volume)
		}
		listed[m.Volume] = true
		v := draft.Resources[m.Volume]
		if v == nil || v.Kind != domain.KindVolume {
			return nil, fmt.Errorf("%w: %s is not a volume of this environment", store.ErrInvalid, m.Volume)
		}
		for oid, o := range draft.Resources {
			if oid == id || o == nil {
				continue
			}
			for _, va := range o.Volumes {
				if va.Volume == m.Volume {
					return nil, problem(http.StatusConflict, "volume_attached", "Volume in use", fmt.Sprintf("“%s” is attached to “%s”. Detach it there first.", v.Name, o.Name))
				}
			}
		}
		p := strings.TrimSpace(m.MountPath)
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("%w: mount path %q must be absolute (start with /)", store.ErrInvalid, m.MountPath)
		}
		if slices.Contains(strings.Split(p, "/"), "..") {
			return nil, fmt.Errorf("%w: mount path %q can't contain \"..\"; write the path it leads to", store.ErrInvalid, m.MountPath)
		}
		if p = path.Clean(p); p == "/" {
			return nil, fmt.Errorf("%w: a volume can't be mounted at /", store.ErrInvalid)
		}
		if other, dup := paths[p]; dup {
			return nil, problem(http.StatusConflict, "mount_path_taken", "Mount path taken", fmt.Sprintf("%s is already used by “%s” in this service.", p, other))
		}
		paths[p] = v.Name
		out = append(out, domain.VolumeAttachment{Volume: m.Volume, MountPath: p, ReadOnly: keep[m.Volume].ReadOnly})
	}
	return out, nil
}

// checkResize refuses shrinking a volume (data could be lost).
func checkResize(cur *domain.Resource, cfg map[string]any) error {
	if cur.Kind != domain.KindVolume {
		return nil
	}
	raw, ok := cfg["sizeBytes"]
	if !ok {
		return nil
	}
	n, ok := raw.(float64)
	if !ok {
		if i, isInt := raw.(int64); isInt {
			n, ok = float64(i), true
		}
	}
	if !ok {
		return fmt.Errorf("%w: sizeBytes must be a number", store.ErrInvalid)
	}
	if cur.VolumeGroup != "" {
		return problem(http.StatusUnprocessableEntity, "volume_in_group", "Size comes from the group",
			"This volume shares its size group's max and has no size of its own. Resize the group, or take the volume out of the group first.")
	}
	if int64(n) < volumeSize(cur) {
		return problem(http.StatusUnprocessableEntity, "volume_shrink", "Volumes only grow", "A volume can be made bigger, never smaller: shrinking could lose data.")
	}
	return nil
}

// detachPatches are the patches that detach volume id from every resource of the draft.
func detachPatches(draft *domain.Document, id string) []domain.Patch {
	var out []domain.Patch
	for _, rid := range sortedKeys(draft.Resources) {
		r := draft.Resources[rid]
		if r == nil {
			continue
		}
		kept := make([]domain.VolumeAttachment, 0, len(r.Volumes))
		for _, va := range r.Volumes {
			if va.Volume != id {
				kept = append(kept, va)
			}
		}
		if len(kept) != len(r.Volumes) {
			var v any = kept
			if len(kept) == 0 {
				v = nil
			}
			out = append(out, domain.Patch{ResourceID: rid, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"volumes": v})})
		}
	}
	return out
}

// ---- size groups (D48) ----

// VolumeGroupChange creates, edits or deletes a size group in the draft.
type VolumeGroupChange struct {
	ID       string  `json:"id,omitempty" doc:"The group to edit or delete; empty creates one."`
	Name     *string `json:"name,omitempty" minLength:"1" maxLength:"100" doc:"Unique in the environment."`
	MaxBytes *int64  `json:"maxBytes,omitempty" minimum:"1" doc:"What the member volumes may use together; never below what they use now."`
	Delete   bool    `json:"delete,omitempty"`
	Confirm  bool    `json:"confirm,omitempty" doc:"Delete a group that still has volumes: each leaves it and gets the group's max as its own size."`
}

// VolumeGroupView is a size group with its members' total usage.
type VolumeGroupView struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	MaxBytes          int64    `json:"maxBytes"`
	UsedBytes         int64    `json:"usedBytes" doc:"What the member volumes use together."`
	Members           []string `json:"members" doc:"Member volume ids, sorted."`
	Measured          bool     `json:"measured" doc:"True: usedBytes and enforced come from the volume driver. False: nothing is deployed yet or the driver did not answer, and usedBytes is an estimate."`
	Enforced          bool     `json:"enforced" doc:"The host blocks writes past maxBytes (filesystem project quotas). False: usage is reported, writes are not blocked."`
	EnforcementDetail string   `json:"enforcementDetail,omitempty" doc:"Why the max is not enforced, and how to turn enforcement on."`
}

// measureGroups replaces estimated group usage with what the volume driver reports.
func (s *Server) measureGroups(ctx context.Context, env *domain.Environment, doc *domain.Document, views []VolumeGroupView) {
	if len(views) == 0 || s.deploy == nil {
		return
	}
	got := s.deploy.VolumeGroups(ctx, env, doc)
	for i := range views {
		if g := got[views[i].ID]; g != nil {
			views[i].UsedBytes = int64(min(g.UsedBytes, 1<<62)) //nolint:gosec // capped
			views[i].Measured, views[i].Enforced, views[i].EnforcementDetail = true, g.Enforced, g.EnforcementDetail
		}
	}
}

// groupMembers lists a group's member volume ids, sorted.
func groupMembers(doc *domain.Document, gid string) []string {
	var out []string
	for id, r := range doc.Resources {
		if r != nil && r.Kind == domain.KindVolume && r.VolumeGroup == gid {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// volumeCapacity is what a volume can hold: its own size, or its group's max (shared).
func volumeCapacity(doc *domain.Document, r *domain.Resource) int64 {
	if g, ok := doc.VolumeGroups[r.VolumeGroup]; ok && r.VolumeGroup != "" {
		return g.MaxBytes
	}
	return volumeSize(r)
}

// volumeUsage is a volume's used space. shortcut: simulated (volumeUsed) like
// the rest of the view, and a member's share is found by scanning the document
// (fine for tens of volumes); switch to driver-reported usage when deploy feeds it.
func volumeUsage(doc *domain.Document, id string, r *domain.Resource, now time.Time) int64 {
	if g, ok := doc.VolumeGroups[r.VolumeGroup]; ok && r.VolumeGroup != "" {
		return volumeUsed(id, g.MaxBytes/int64(max(1, len(groupMembers(doc, r.VolumeGroup)))), now)
	}
	return volumeUsed(id, volumeSize(r), now)
}

// volumeGroupViews lists the groups with usage totals: one pass over the document, no queries.
func volumeGroupViews(doc *domain.Document, now time.Time) []VolumeGroupView {
	byID := make(map[string]*VolumeGroupView, len(doc.VolumeGroups))
	for id, g := range doc.VolumeGroups {
		byID[id] = &VolumeGroupView{ID: id, Name: g.Name, MaxBytes: g.MaxBytes, Members: []string{}}
	}
	count := map[string]int64{}
	for _, r := range doc.Resources {
		if r != nil && r.VolumeGroup != "" {
			count[r.VolumeGroup]++
		}
	}
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindVolume {
			continue
		}
		if g := byID[r.VolumeGroup]; g != nil {
			g.Members = append(g.Members, id)
			g.UsedBytes += volumeUsed(id, g.MaxBytes/count[r.VolumeGroup], now)
		}
	}
	out := make([]VolumeGroupView, 0, len(byID))
	for _, g := range byID {
		sort.Strings(g.Members)
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func groupUsed(doc *domain.Document, gid string, now time.Time) int64 {
	for _, g := range volumeGroupViews(doc, now) {
		if g.ID == gid {
			return g.UsedBytes
		}
	}
	return 0
}

// groupPatches turns a VolumeGroupChange into draft patches.
func groupPatches(draft *domain.Document, ch *VolumeGroupChange, now time.Time) ([]domain.Patch, error) {
	if ch == nil {
		return nil, fmt.Errorf("%w: op group needs group", store.ErrInvalid)
	}
	docPatch := func(id string, v any) domain.Patch {
		return domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"volumeGroups": map[string]any{id: v}})}
	}
	uniqueGroupName := func(name, self string) (string, error) {
		name = strings.TrimSpace(name)
		if name == "" {
			return "", fmt.Errorf("%w: a size group needs a name", store.ErrInvalid)
		}
		for id, g := range draft.VolumeGroups {
			if id != self && strings.EqualFold(g.Name, name) {
				return "", problem(http.StatusConflict, "group_name_taken", "That name is taken", fmt.Sprintf("A size group called “%s” already exists in this environment. Join it instead, or pick another name.", g.Name))
			}
		}
		return name, nil
	}
	if ch.ID == "" {
		if ch.Delete {
			return nil, fmt.Errorf("%w: delete needs the group's id", store.ErrInvalid)
		}
		if ch.Name == nil || ch.MaxBytes == nil {
			return nil, fmt.Errorf("%w: a new size group needs a name and maxBytes", store.ErrInvalid)
		}
		name, err := uniqueGroupName(*ch.Name, "")
		if err != nil {
			return nil, err
		}
		if *ch.MaxBytes <= 0 {
			return nil, fmt.Errorf("%w: maxBytes must be positive", store.ErrInvalid)
		}
		return []domain.Patch{docPatch(domain.NewID(domain.PrefixVolumeGroup), domain.VolumeGroup{Name: name, MaxBytes: *ch.MaxBytes})}, nil
	}
	g, ok := draft.VolumeGroups[ch.ID]
	if !ok {
		return nil, fmt.Errorf("size group %s: %w", ch.ID, store.ErrNotFound)
	}
	members := groupMembers(draft, ch.ID)
	if ch.Delete {
		if len(members) > 0 && !ch.Confirm {
			names := make([]string, len(members))
			for i, id := range members {
				names[i] = "“" + draft.Resources[id].Name + "”"
			}
			return nil, problem(http.StatusConflict, "group_has_volumes", "The group still has volumes",
				fmt.Sprintf("%s still share “%s”. Take them out of the group first, or delete with confirm: each then gets %s (the group's max) as its own size.",
					strings.Join(names, ", "), g.Name, helpers.HumanBytes(g.MaxBytes)))
		}
		out := make([]domain.Patch, 0, len(members)+1)
		for _, id := range members {
			out = append(out, domain.Patch{ResourceID: id, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{
				"volumeGroup": nil, "spec": map[string]any{"config": map[string]any{"sizeBytes": g.MaxBytes}}})})
		}
		return append(out, docPatch(ch.ID, nil)), nil
	}
	if ch.Name != nil {
		name, err := uniqueGroupName(*ch.Name, ch.ID)
		if err != nil {
			return nil, err
		}
		g.Name = name
	}
	if ch.MaxBytes != nil {
		if used := groupUsed(draft, ch.ID, now); *ch.MaxBytes < used {
			return nil, problem(http.StatusUnprocessableEntity, "group_too_small", "Below what the volumes use",
				fmt.Sprintf("The volumes in “%s” use %s together, so its max can't go below that. Pick at least %s, or free space in its volumes first.",
					g.Name, helpers.HumanBytes(used), helpers.HumanBytes(used)))
		}
		g.MaxBytes = *ch.MaxBytes
	}
	return []domain.Patch{docPatch(ch.ID, g)}, nil
}

// groupMembership fills a volume's merge patch for joining ("<group id>") or leaving ("") a size group.
func groupMembership(draft *domain.Document, id string, cur *domain.Resource, gid string, mp, cfg map[string]any, now time.Time) error {
	if cur.Kind != domain.KindVolume {
		return problem(http.StatusUnprocessableEntity, "group_not_volume", "Only volumes share size", fmt.Sprintf("A %s can't join a size group.", cur.Kind))
	}
	if gid == cur.VolumeGroup {
		return nil
	}
	if gid == "" { // leaving: keep the group's max as the volume's own size unless one is given
		used := volumeUsage(draft, id, cur, now)
		raw, given := cfg["sizeBytes"]
		if !given {
			cfg["sizeBytes"] = max(volumeCapacity(draft, cur), used)
		} else if n, ok := raw.(float64); !ok || int64(n) < used {
			return problem(http.StatusUnprocessableEntity, "volume_too_small", "Below what the volume uses",
				fmt.Sprintf("“%s” uses %s; give it at least that as its own size when it leaves the group.", cur.Name, helpers.HumanBytes(used)))
		}
		mp["volumeGroup"] = nil
		return nil
	}
	g, ok := draft.VolumeGroups[gid]
	if !ok {
		return fmt.Errorf("size group %s: %w", gid, store.ErrNotFound)
	}
	if used, mine := groupUsed(draft, gid, now), volumeUsage(draft, id, cur, now); used+mine > g.MaxBytes {
		return problem(http.StatusUnprocessableEntity, "group_full", "Not enough room in the group",
			fmt.Sprintf("“%s” uses %s and the group already holds %s of %s. Raise the group's max to at least %s first.",
				cur.Name, helpers.HumanBytes(mine), helpers.HumanBytes(used), helpers.HumanBytes(g.MaxBytes), helpers.HumanBytes(used+mine)))
	}
	mp["volumeGroup"] = gid
	cfg["sizeBytes"] = nil // members have no size of their own
	return nil
}
