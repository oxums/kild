package api

import (
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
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
