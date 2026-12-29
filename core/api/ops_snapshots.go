package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/timetravel"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// Volume snapshots (docs/24-p2-storage.md "Volume snapshots"): the API the
// volume menu's Snapshot item, the backup engine and the CLI call. Taking and
// deleting snapshots acts at once; restore and clone stage a new volume into
// the caller's draft, so nothing a service sees changes until deploy.

var (
	setSnapshotTimeout = config.NewDuration("volumes.snapshots.timeout", 2*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Snapshot operation timeout", "Longest the API waits for the volume driver to take, restore, clone or delete a snapshot."))
	setSnapshotName = config.NewString("volumes.snapshots.default_name", "2006-01-02 15:04",
		config.Desc("Default snapshot name", "Name given to a snapshot taken without one: a Go time layout (2006-01-02 15:04 → 2026-12-13 14:30), in UTC."))
)

// Labels Kild puts on snapshots.
const (
	snapLabelName      = "kild/name"
	snapLabelReason    = "kild/reason"
	snapLabelActor     = "kild/actor"
	snapLabelActorName = "kild/actor-name"
)

// SnapshotView is one snapshot of a volume.
type SnapshotView struct {
	ID             string    `json:"id"`
	VolumeID       string    `json:"volumeId" doc:"The volume resource it was taken of."`
	Name           string    `json:"name"`
	Reason         string    `json:"reason" enum:"manual,backup,pre-restore,pre-update,point" doc:"point: part of a point in time of the environment, and deleted with it."`
	CreatedAt      time.Time `json:"createdAt"`
	SizeBytes      int64     `json:"sizeBytes" doc:"What the volume held when it was taken (0 if the driver doesn't know)."`
	ExclusiveBytes int64     `json:"exclusiveBytes,omitempty" doc:"Space only this snapshot holds (copy-on-write)."`
	CreatedBy      string    `json:"createdBy,omitempty"`
}

func snapshotView(resID string, s *volumev1.VolumeSnapshot) SnapshotView {
	l := s.Labels
	v := SnapshotView{ID: s.SnapshotId, VolumeID: resID, Name: cmpStr(l[snapLabelName], s.SnapshotId), Reason: cmpStr(l[snapLabelReason], "manual"),
		CreatedAt: time.UnixMilli(s.CreatedAtMs).UTC(), SizeBytes: int64(min(s.ReferencedBytes, 1<<62)), ExclusiveBytes: int64(min(s.UsedBytes, 1<<62)), //nolint:gosec // capped
		CreatedBy: l[snapLabelActorName]}
	if v.CreatedBy == "" && v.Reason == "backup" {
		v.CreatedBy = "system"
	}
	return v
}

// volumeTarget is a volume resource with the driver holding it.
type volumeTarget struct {
	env      *domain.Environment
	doc      *domain.Document
	resID    string
	res      *domain.Resource
	key      string // the driver's volume id
	instance string
	driver   volumev1connect.VolumeServiceClient
}

// volumeFor loads a volume resource of the head document and its driver: the
// one deployments of the service it is attached to use, else the
// environment's default.
func (s *Server) volumeFor(ctx context.Context, act authz.Action, envID, resID string) (*volumeTarget, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	e, _, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, err
	}
	rev, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	return s.volumeOf(ctx, e, rev.Document, resID)
}

// volumeOf is volumeFor without the permission check, for the system
// (automatic updates snapshot before updating, core/autoupdate).
func (s *Server) volumeOf(ctx context.Context, e *domain.Environment, doc *domain.Document, resID string) (*volumeTarget, error) {
	rev := struct{ Document *domain.Document }{doc}
	r := rev.Document.Resources[resID]
	if r == nil || r.Kind != domain.KindVolume {
		return nil, problem(http.StatusNotFound, "no_volume", "No such volume", fmt.Sprintf("%s has no deployed volume %s. A volume added in your draft can be snapshotted once it is applied and deployed.", e.Name, resID))
	}
	owner := resID
	for id, o := range rev.Document.Resources {
		for _, va := range o.Volumes {
			if va.Volume == resID {
				owner = id
			}
		}
	}
	b, err := s.deploy.ResourceBindings(ctx, e, rev.Document, owner)
	if err != nil {
		return nil, err
	}
	inst := b[deploy.KindVolume]
	if inst == "" {
		return nil, problem(http.StatusServiceUnavailable, "no_volume_driver", "No volume driver", "No volume driver is set up: add one in Settings → Components (v/dir, v/btrfs or v/zfs).")
	}
	v, err := s.deploy.Components().Volume(inst)
	if err != nil {
		return nil, problem(http.StatusServiceUnavailable, "volume_driver", "Volume driver unavailable", err.Error())
	}
	return &volumeTarget{env: e, doc: rev.Document, resID: resID, res: r, key: deploy.VolumeKey(e.ID, resID), instance: inst, driver: v}, nil
}

// driverComponent names the component of a volume instance ("v/dir").
func (s *Server) driverComponent(ctx context.Context, inst string) string {
	if list, err := s.deploy.Components().Instances(ctx, deploy.KindVolume); err == nil {
		for _, ci := range list {
			if ci.ID == inst {
				return ci.Component
			}
		}
	}
	return inst
}

func snapshotsUnsupported(component string) *Problem {
	return problem(http.StatusConflict, "snapshots_unsupported", "This volume driver can't take snapshots", snapshotFix(component))
}

func snapshotFix(component string) string {
	if component == "v/image" {
		return "v/image keeps each volume as a disk that only its microVM opens, and has no snapshots yet. Make a backup instead, with the method archive: Kild reads the files through the running service."
	}
	if component == claimDriver {
		return "The cluster has a snapshot class for that, or not: set Snapshot class in Settings → Components → Kubernetes volumes. Without one, make a backup instead. To see what the cluster has: kubectl get volumesnapshotclass"
	}
	// The command goes last: the dashboard shows it in its own copy box (buckets/snapshots/logic.ts commandIn).
	return fmt.Sprintf("%s keeps volumes as plain directories. Add v/btrfs (or v/zfs on a ZFS host) in Settings → Components and make it the environment's volume driver. "+
		"Existing volumes stay on %s: restore a backup into a new volume to move one. v/btrfs needs: sudo apt-get install -y btrfs-progs", component, component)
}

func (s *Server) snapshotsOf(ctx context.Context, t *volumeTarget) ([]*volumev1.VolumeSnapshot, error) {
	res, err := t.driver.ListSnapshots(ctx, connect.NewRequest(&volumev1.ListSnapshotsRequest{VolumeId: t.key}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return nil, snapshotsUnsupported(s.driverComponent(ctx, t.instance))
		}
		return nil, problem(http.StatusBadGateway, "volume_driver", "The volume driver failed", connectMsg(err))
	}
	list := res.Msg.Snapshots
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAtMs > list[j].CreatedAtMs })
	return list, nil
}

func (s *Server) findSnapshot(ctx context.Context, t *volumeTarget, id string) (*volumev1.VolumeSnapshot, error) {
	list, err := s.snapshotsOf(ctx, t)
	if err != nil {
		return nil, err
	}
	for _, sn := range list {
		if sn.SnapshotId == id {
			return sn, nil
		}
	}
	return nil, problem(http.StatusNotFound, "no_snapshot", "No such snapshot", fmt.Sprintf("Volume %s has no snapshot %s.", t.res.Name, id))
}

// stageVolumeFrom makes a new driver volume from a snapshot (restore or
// clone) and stages the matching volume resource into the caller's draft;
// with replace, the service using the old volume gets the new one at the same path.
func (s *Server) stageVolumeFrom(ctx context.Context, t *volumeTarget, sn *volumev1.VolumeSnapshot, name string, restore, replace bool) (string, error) {
	pr, err := me(ctx)
	if err != nil {
		return "", err
	}
	newID := domain.NewID(domain.PrefixResource)
	if name = strings.TrimSpace(name); name == "" {
		verb := "copy"
		if restore {
			verb = "restored"
		}
		name = fmt.Sprintf("%s (%s %s)", t.res.Name, verb, time.UnixMilli(sn.CreatedAtMs).UTC().Format("Jan 2 15:04"))
	}
	nr := *t.res
	nr.Name, nr.Hostname, nr.Volumes, nr.VolumeGroup = name, "", nil, ""
	nv := backup.NewVolume{ID: newID, Volume: &nr}
	if replace {
		nv.Old = t.resID
	}
	stage := func(tx store.Tx) error {
		_, _, err := backup.StageSwap(ctx, tx, t.env.ID, pr.User.ID, t.doc, nv)
		return err
	}
	tried := errors.New("tried") // and taken back: what is in the way is said before the volume is made
	if err := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := stage(tx); err != nil {
			return err
		}
		return tried
	}); !errors.Is(err, tried) {
		return "", err
	}
	// Size 0: the driver sizes it as the snapshotted volume was, which a configured size smaller than that would fail.
	spec := &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(t.env.ID, newID),
		Labels: map[string]string{deploy.LabelProject: t.env.ProjectID, deploy.LabelEnvironment: t.env.ID, deploy.LabelResource: newID, "kild/from-snapshot": sn.SnapshotId}}
	ctx2, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	if restore { // on ZFS the snapshot and all older ones move to the new volume, and those of a point in time could be deleted with it
		list, err := s.snapshotsOf(ctx2, t)
		if err != nil {
			return "", err
		}
		restore = !slices.ContainsFunc(list, func(x *volumev1.VolumeSnapshot) bool { return x.Labels[timetravel.LabelPoint] != "" })
	}
	if restore {
		_, err = t.driver.Restore(ctx2, connect.NewRequest(&volumev1.RestoreRequest{SnapshotId: sn.SnapshotId, Spec: spec}))
	} else {
		_, err = t.driver.Clone(ctx2, connect.NewRequest(&volumev1.CloneRequest{SnapshotId: sn.SnapshotId, Spec: spec}))
	}
	if err != nil {
		return "", problem(http.StatusBadGateway, "volume_driver", "The volume driver could not make the volume", connectMsg(err))
	}
	if err := s.st.Tx(ctx, stage); err != nil {
		// shortcut: the driver volume stays behind if staging fails; it is labelled kild/from-snapshot for cleanup.
		return "", err
	}
	return newID, nil
}

func (s *Server) registerSnapshots() {
	s.registerVolumePermissions() // Fix volume permissions (ops_volperms.go, D71)
	tags := []string{"Volumes"}
	type volIn struct {
		Env string `path:"env"`
		ID  string `path:"id" doc:"The volume resource's id."`
	}
	type listOut struct {
		Body struct {
			Items []SnapshotView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-volume-snapshots", Method: http.MethodGet, Path: "/v1/environments/{env}/volumes/{id}/snapshots", Tags: tags,
		Summary: "A volume's snapshots", Description: "Newest first. A driver without snapshots answers 409 snapshots_unsupported with how to switch."},
		func(ctx context.Context, in *volIn) (*listOut, error) {
			t, err := s.volumeFor(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := s.snapshotsOf(ctx, t)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = make([]SnapshotView, 0, len(list))
			for _, sn := range list {
				out.Body.Items = append(out.Body.Items, snapshotView(in.ID, sn))
			}
			return out, nil
		})

	type capOut struct {
		Body struct {
			Supported bool   `json:"supported"`
			Driver    string `json:"driver,omitempty" doc:"The bound volume component, e.g. v/dir."`
			Reason    string `json:"reason,omitempty"`
			Fix       string `json:"fix,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "volume-snapshot-capability", Method: http.MethodGet, Path: "/v1/environments/{env}/volumes/{id}/snapshots/capability", Tags: tags,
		Summary: "Can this volume be snapshotted", Description: "Whether the volume's driver takes snapshots, and if not why and how to switch."},
		func(ctx context.Context, in *volIn) (*capOut, error) {
			t, err := s.volumeFor(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &capOut{}
			out.Body.Driver = s.driverComponent(ctx, t.instance)
			res, err := t.driver.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
			switch {
			case err != nil:
				out.Body.Reason, out.Body.Fix = "The volume driver did not answer: "+connectMsg(err), "Check its health in Settings → Components."
			case res.Msg.GetCapabilities().GetSnapshots():
				out.Body.Supported = true
			default:
				out.Body.Reason, out.Body.Fix = out.Body.Driver+" can't take snapshots.", snapshotFix(out.Body.Driver)
			}
			return out, nil
		})

	type takeIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Name   string `json:"name,omitempty" maxLength:"100"`
			Reason string `json:"reason,omitempty" enum:"manual,backup,pre-restore," doc:"Default manual."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "take-volume-snapshot", Method: http.MethodPost, Path: "/v1/environments/{env}/volumes/{id}/snapshots", Tags: tags,
		Summary: "Take a snapshot", DefaultStatus: http.StatusCreated,
		Description: "A read-only, crash-consistent copy of the volume as it is now, taken while services keep running. Copy-on-write: it costs space only as the volume changes."},
		func(ctx context.Context, in *takeIn) (*struct{ Body SnapshotView }, error) {
			t, err := s.volumeFor(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, _ := me(ctx)
			name := strings.TrimSpace(in.Body.Name)
			if name == "" {
				name = time.Now().UTC().Format(setSnapshotName.Get(s.cfg, config.Instance))
			}
			labels := map[string]string{snapLabelName: name, snapLabelReason: cmpStr(in.Body.Reason, "manual"), snapLabelActor: p.User.ID, snapLabelActorName: p.User.Name,
				deploy.LabelEnvironment: t.env.ID, deploy.LabelResource: t.resID}
			ctx2, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			res, err := t.driver.Snapshot(ctx2, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: t.key, SnapshotId: strings.ReplaceAll(domain.NewID("snap"), "_", "-"), Labels: labels}))
			if err != nil {
				switch connect.CodeOf(err) {
				case connect.CodeUnimplemented:
					return nil, s.fail(snapshotsUnsupported(s.driverComponent(ctx, t.instance)))
				case connect.CodeNotFound:
					return nil, problem(http.StatusConflict, "volume_not_created", "Volume not created yet", "The volume is made when the service it is attached to first deploys. Deploy it, then take a snapshot.")
				}
				return nil, problem(http.StatusBadGateway, "volume_driver", "The volume driver could not take the snapshot", connectMsg(err))
			}
			sn := res.Msg.Snapshot
			if sn == nil {
				sn = &volumev1.VolumeSnapshot{SnapshotId: res.Msg.SnapshotId, VolumeId: t.key, CreatedAtMs: res.Msg.CreatedAtMs, Labels: labels}
			}
			return &struct{ Body SnapshotView }{snapshotView(t.resID, sn)}, nil
		})

	type snapIn struct {
		Env     string `path:"env"`
		ID      string `path:"id"`
		Snap    string `path:"snap"`
		Confirm bool   `query:"confirm" doc:"Required: deleting a snapshot can't be undone."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-volume-snapshot", Method: http.MethodDelete, Path: "/v1/environments/{env}/volumes/{id}/snapshots/{snap}", Tags: tags,
		Summary: "Delete a snapshot", DefaultStatus: http.StatusNoContent, Description: "Volumes made from it keep working. Can't be undone."},
		func(ctx context.Context, in *snapIn) (*struct{}, error) {
			if !in.Confirm {
				return nil, problem(http.StatusUnprocessableEntity, "confirmation_required", "Confirm deleting the snapshot", "Deleting a snapshot can't be undone. Send ?confirm=true.")
			}
			t, err := s.volumeFor(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			sn, err := s.findSnapshot(ctx, t, in.Snap)
			if err != nil {
				return nil, s.fail(err)
			}
			if pt := sn.Labels[timetravel.LabelPoint]; pt != "" { // D379
				return nil, problem(http.StatusConflict, "part_of_a_point", "It is part of a point in time",
					fmt.Sprintf("Without it, “%s” could not go back to that moment. Delete the point instead: kild environment travel point delete %s", t.env.Name, pt))
			}
			ctx2, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			if _, err := t.driver.DeleteSnapshot(ctx2, connect.NewRequest(&volumev1.DeleteSnapshotRequest{SnapshotId: sn.SnapshotId})); err != nil {
				return nil, problem(http.StatusBadGateway, "volume_driver", "The volume driver could not delete the snapshot", connectMsg(err))
			}
			s.auditStorage(ctx, t.env, "volume.snapshot_deleted", "volume", t.resID, t.res.Name, map[string]any{"snapshot": sn.SnapshotId, "name": sn.Labels[snapLabelName]})
			return &struct{}{}, nil
		})

	type restoreIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Snap string `path:"snap"`
		Body struct {
			Mode string `json:"mode,omitempty" required:"false" enum:"new,replace" default:"new" doc:"new: a separate volume. replace: also move the service's attachment to it (same mount path)."`
			Name string `json:"name,omitempty" maxLength:"100"`
		}
	}
	type stagedOut struct {
		Body struct {
			VolumeID string `json:"volumeId" doc:"The new volume resource, staged in your draft."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "restore-volume-snapshot", Method: http.MethodPost, Path: "/v1/environments/{env}/volumes/{id}/snapshots/{snap}/restore", Tags: tags,
		Summary:     "Restore a snapshot (staged)",
		Description: "Makes a new, independent volume from the snapshot and stages it into your draft; with mode replace the service using this volume is staged to use the new one at the same path. Nothing changes until you deploy; the old volume is kept."},
		func(ctx context.Context, in *restoreIn) (*stagedOut, error) {
			t, err := s.volumeFor(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			sn, err := s.findSnapshot(ctx, t, in.Snap)
			if err != nil {
				return nil, s.fail(err)
			}
			id, err := s.stageVolumeFrom(ctx, t, sn, in.Body.Name, true, in.Body.Mode == "replace")
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditStorage(ctx, t.env, "volume.snapshot_restored", "volume", t.resID, t.res.Name, map[string]any{"snapshot": sn.SnapshotId, "mode": in.Body.Mode, "newVolume": id})
			out := &stagedOut{}
			out.Body.VolumeID = id
			return out, nil
		})

	type cloneIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Snap string `path:"snap"`
		Body struct {
			Name string `json:"name,omitempty" maxLength:"100"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "clone-volume-snapshot", Method: http.MethodPost, Path: "/v1/environments/{env}/volumes/{id}/snapshots/{snap}/clone", Tags: tags,
		Summary:     "Clone a snapshot into a new volume (staged)",
		Description: "A new, unattached volume with the snapshot's data, staged into your draft. On ZFS the clone shares blocks with the snapshot."},
		func(ctx context.Context, in *cloneIn) (*stagedOut, error) {
			t, err := s.volumeFor(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			sn, err := s.findSnapshot(ctx, t, in.Snap)
			if err != nil {
				return nil, s.fail(err)
			}
			id, err := s.stageVolumeFrom(ctx, t, sn, in.Body.Name, false, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &stagedOut{}
			out.Body.VolumeID = id
			return out, nil
		})
}
