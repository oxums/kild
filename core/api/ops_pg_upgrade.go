package api

// Guided Postgres major version upgrades (core/pgupgrade, D364): one resource,
// one verb. POST /v1/databases/{id}/upgrade plans, rehearses, runs, reverts,
// stops, or gives up the way back; GET says where it stands. Every rehearsal
// and run is a restore record of purpose "upgrade", so its log is
// GET /v1/restores/{id}/logs and its progress is restore.* on env.<id>.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/pgupgrade"
	"github.com/lu2000luk/kild/core/store"
)

var _ = flags.Adopt(pgupgrade.SetEnabled, flags.Beta)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "pgupgrade.finished", Group: "Backups", Title: "Postgres upgraded", Description: "A database runs a new major version, or went back to the old one.", Severity: notify.Info})
	notify.RegisterEvent(notify.EventType{Name: "pgupgrade.failed", Group: "Backups", Title: "Postgres upgrade failed", Description: "An upgrade stopped before or during the switch. The old version runs again, unless the message says otherwise.", Severity: notify.Warning})
}

func (s *Server) startPGUpgrade(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.pgupgrade.Run(ctx)
	}()
}

// upgradeProblem is a conflict where the upgrade says so.
func upgradeProblem(err error) error {
	var p *backup.Problem
	if errors.As(err, &p) && errors.Is(p.Err, store.ErrConflict) {
		_, code, title, detail := p.Problem()
		return problem(http.StatusConflict, code, title, detail)
	}
	return err
}

func (s *Server) registerPGUpgrade() {
	s.pgupgrade = pgupgrade.New(pgupgrade.Options{Store: s.st, Config: s.cfg, Backups: s.backupService(), Host: upgradeHost{s}, Group: s.haGroup, Logger: s.log, Notify: s.backupService().Notify, Flush: s.pitr.Flush})
	tags := []string{"Databases"}

	type upgradeOut struct{ Body *pgupgrade.State }
	type upgradeGetIn struct {
		ID     string `path:"id" doc:"The database."`
		Writes bool   `query:"writes" doc:"Also ask the running database how much was written since its upgrade: what going back would lose."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-database-upgrade", Method: http.MethodGet, Path: "/v1/databases/{id}/upgrade", Tags: tags,
		Summary: "Where a database stands with its major version upgrade", Description: "Its phase, the newest rehearsal with the measured estimate, the newest upgrade, and until when it can go back. Changes arrive as restore.updated on env.<id>."},
		func(ctx context.Context, in *upgradeGetIn) (*upgradeOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.pgupgrade.State(ctx, e.ID, in.ID, in.Writes)
			return &upgradeOut{v}, s.fail(err)
		})

	type upgradeActIn struct {
		ID   string `path:"id" doc:"The database."`
		Body struct {
			Action        string `json:"action" enum:"plan,rehearse,run,revert,stop,keep" doc:"plan: look, change nothing. rehearse: do all of it on a copy of the running database, measure it, and delete the copy. run: stop writes, do it again on a fresh copy, compare, switch. revert: go back to the old version and its data. stop: end what runs; the old version goes on. keep: delete the old version's volume now."`
			Image         string `json:"image,omitempty" maxLength:"512" doc:"plan, rehearse: the new version's image, repository:tag. run: left out, the rehearsed one; with skipRehearsal, the new one."`
			Method        string `json:"method,omitempty" enum:"dump,pg_upgrade," doc:"dump: dump and restore, works between any two images. pg_upgrade: faster for large databases, the images have to be built alike. Left out: Kild chooses (pgupgrade.dump_max_bytes)."`
			Confirm       string `json:"confirm,omitempty" doc:"run, revert, keep: the database's name."`
			SaveFirst     bool   `json:"saveFirst,omitempty" doc:"revert: back up the new version's data first."`
			SkipRehearsal bool   `json:"skipRehearsal,omitempty" doc:"run: upgrade to image without a rehearsal. Then nobody knows how long writes stop, nor whether the data loads into the new version, until it is tried with the database stopped. The 428 says so. Does nothing when a rehearsal of that image is still valid."`
		}
	}
	type upgradeActOut struct {
		Body struct {
			Plan  *pgupgrade.Plan  `json:"plan" doc:"Only for plan."`
			State *pgupgrade.State `json:"state"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "upgrade-database", Method: http.MethodPost, Path: "/v1/databases/{id}/upgrade", Tags: tags,
		Summary: "Upgrade a Postgres database to a newer major version, with its data",
		Description: "Start with rehearse, then run. The live volume is never written to: everything happens on a second one, and only when a comparison finds no difference does the database point at it. " +
			"The old volume is kept for pgupgrade.revert.window. run and revert answer 428 with what will happen until confirm is the database's name, and 409 when there is no rehearsal (skipRehearsal does without one), or something else works with the database. A newer version can't go back to an older one that it never came from (pg_downgrade)."},
		func(ctx context.Context, in *upgradeActIn) (*upgradeActOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			act := in.Body.Action
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if act == pgupgrade.ActRun || act == pgupgrade.ActRevert || act == pgupgrade.ActKeep {
				if err := s.approvalGate(ctx, p, e); err != nil {
					return nil, s.fail(err)
				}
			}
			if act == pgupgrade.ActRun || act == pgupgrade.ActRevert { // now, not when the database is stopped already
				if err := s.gates.Ahead(ctx, p, e, pr, false); err != nil {
					return nil, s.fail(err)
				}
			}
			meta := map[string]string{"environment": e.ID, "image": in.Body.Image}
			if in.Body.SkipRehearsal {
				meta["skipRehearsal"] = "true"
			}
			q := pgupgrade.Request{EnvironmentID: e.ID, ResourceID: in.ID, Action: act, Image: in.Body.Image, Method: in.Body.Method, Confirm: in.Body.Confirm, SaveFirst: in.Body.SaveFirst, Skip: in.Body.SkipRehearsal, By: p.User.ID,
				OnTx: func(tx store.Tx) error {
					if act != pgupgrade.ActStop {
						if err := s.travelling(ctx, tx, e.ID, in.ID); err != nil { // D379
							return err
						}
					}
					return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "database.upgrade." + act, TargetKind: "resource", TargetID: in.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
						Meta: meta})
				}}
			out := &upgradeActOut{}
			if act == pgupgrade.ActPlan {
				out.Body.Plan, err = s.pgupgrade.Plan(ctx, q)
			} else {
				_, err = s.pgupgrade.Act(ctx, q)
			}
			if err != nil {
				return nil, s.fail(upgradeProblem(err))
			}
			out.Body.State, err = s.pgupgrade.State(ctx, e.ID, in.ID, false)
			return out, s.fail(err)
		})
}

// upgrading refuses to start a database that an upgrade holds stopped: writes
// to the old data would be missing in the new one.
func (s *Server) upgrading(ctx context.Context, st store.Ops, envID, resID, name string) error {
	if s.pgupgrade == nil {
		return nil
	}
	r, err := s.pgupgrade.Busy(ctx, st, envID, resID)
	if err != nil || r == nil {
		return err
	}
	return problem(http.StatusConflict, "upgrade_running", name+" is being upgraded", "The upgrade holds it stopped while it copies the data, and starts it again by itself. To end it and have the old version back now: kild db upgrade "+name+" --stop, or Stop in Settings, Image.")
}

// dbChanging is core/backup's hook: a restore does not start beside an upgrade
// (D364), a change of the database's group (D360), or while its environment goes
// back in time (D379).
func (s *Server) dbChanging(ctx context.Context, st store.Ops, envID, resID string) error {
	if err := s.travelling(ctx, st, envID, resID); err != nil {
		return err
	}
	if s.pgupgrade != nil {
		if err := s.pgupgrade.Changing(ctx, st, envID, resID); err != nil {
			return err
		}
	}
	if s.pgha != nil {
		return s.pgha.Changing(ctx, st, resID)
	}
	return nil
}

// beforeUpgrade refuses to roll back to a deployment on the other side of an
// upgrade, or to one of another arrangement of a high-availability group.
func (s *Server) beforeUpgrade(ctx context.Context, d *domain.Deployment) error {
	if s.pgha != nil {
		if err := upgradeProblem(s.pgha.Stale(ctx, d)); err != nil { // D360
			return err
		}
	}
	if s.pgupgrade == nil {
		return nil
	}
	head, err := s.st.GetRevision(ctx, d.EnvironmentID, 0)
	if err != nil {
		return err
	}
	var had []string
	for _, m := range deploy.ReadSnapshot(d).Volumes {
		had = append(had, m.VolumeID)
	}
	if r := head.Document.Resources[d.ResourceID]; r == nil || len(had) == 0 || slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return slices.Contains(had, v.Volume) }) {
		return nil
	}
	return upgradeProblem(s.pgupgrade.OldDeployment(ctx, d, had))
}

// upgradeHost is what core/pgupgrade needs of deployments and the project.
type upgradeHost struct{ s *Server }

// find is the deployment that counts: the paused one, else one that serves,
// else one on its way. nil: there is none.
func (h upgradeHost) find(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	ds, err := h.s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		return nil, err
	}
	for _, fits := range []func(domain.DeploymentState) bool{
		func(s domain.DeploymentState) bool { return s == domain.DeployPaused },
		func(s domain.DeploymentState) bool { return s == domain.DeployActive || s == domain.DeploySleeping },
		func(s domain.DeploymentState) bool { return s != domain.DeployDraining },
	} {
		if i := slices.IndexFunc(ds.Items, func(d *domain.Deployment) bool { return fits(d.State) }); i >= 0 {
			return ds.Items[i], nil
		}
	}
	return nil, nil
}

func (h upgradeHost) Stop(ctx context.Context, envID, resID string) error {
	_, err := h.s.deploy.PauseResource(store.WithActor(ctx, "system"), envID, resID, "the Postgres upgrade", nil)
	if err == nil || ctx.Err() != nil {
		return err
	}
	// Paused before, or paused now with a container that did not stop: core/pgupgrade looks after those itself.
	if d, ferr := h.find(ctx, envID, resID); ferr != nil || d != nil && d.State == domain.DeployPaused {
		return ferr
	}
	return err
}

func (h upgradeHost) Start(ctx context.Context, envID, resID, depID string) error {
	ctx = store.WithActor(ctx, "system")
	for {
		var d *domain.Deployment
		var err error
		if depID == "" {
			if d, err = h.find(ctx, envID, resID); err == nil && d == nil {
				return fmt.Errorf("%w: it has no deployment any more", pgupgrade.ErrNotStarted)
			}
		} else {
			d, err = h.s.st.GetDeployment(ctx, depID)
		}
		if err != nil {
			return err
		}
		switch d.State {
		case domain.DeployActive, domain.DeploySleeping:
			return nil
		case domain.DeployPaused:
			_, err := h.s.deploy.ResumeResource(ctx, envID, resID, nil)
			switch {
			case err == nil:
				continue
			case errors.Is(err, deploy.ErrStartFailed):
				return fmt.Errorf("%w: %s", pgupgrade.ErrNotStarted, strings.TrimPrefix(err.Error(), deploy.ErrStartFailed.Error()+": "))
			case errors.Is(err, deploy.ErrStillStarting), errors.Is(err, store.ErrConflict): // look again
			default:
				return err
			}
		case domain.DeployFailed, domain.DeployCrashed, domain.DeployCancelled, domain.DeploySkipped, domain.DeployRemoved, domain.DeployDraining:
			return fmt.Errorf("%w: its deployment %s is %s: %s", pgupgrade.ErrNotStarted, d.ID, d.State, d.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// reUpgraded is the suffix an earlier upgrade gave a volume's name.
var reUpgraded = regexp.MustCompile(` \(Postgres \d+\)( \d+)?$`)

func (h upgradeHost) Switch(ctx context.Context, sw pgupgrade.Switch, onTx func(tx store.Tx, revision int64, deploymentID string) error) error {
	s := h.s
	ctx = store.WithActor(ctx, firstNonEmpty(sw.By, "system"))
	e, err := s.st.GetEnvironment(ctx, sw.EnvironmentID)
	if err != nil {
		return err
	}
	return s.pgCommit(ctx, e, sw.Message, func(tx store.Tx, doc *domain.Document) error {
		return switchDocument(doc, sw)
	}, func(tx store.Tx, rev *domain.Revision) error {
		var d *domain.Deployment
		if sw.Rollback != "" { // the image by digest, and the variables, that data ran with
			old, err := tx.GetDeployment(ctx, sw.Rollback)
			if err == nil {
				d, err = s.deploy.Rollback(ctx, tx, old, sw.Message)
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalid) {
				return err
			}
		}
		if d == nil {
			if d, err = s.createDeployment(ctx, tx, e, rev.Number, rev.Document, sw.ResourceID, sw.Message); err != nil {
				return err
			}
		}
		if err := s.gates.Let(ctx, tx, e.ID, d.ID, sw.By, sw.Message); err != nil { // the database is stopped: nothing may hold this
			return err
		}
		return onTx(tx, rev.Number, d.ID)
	})
}

// switchDocument points the database at its other volume and image, or says that it is not what sw expects.
func switchDocument(doc *domain.Document, sw pgupgrade.Switch) error {
	r := doc.Resources[sw.ResourceID]
	if r == nil || specOf(r).imageRef() != sw.FromImage {
		return pgupgrade.ErrChanged
	}
	at := slices.IndexFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == sw.FromVolume })
	old := doc.Resources[sw.FromVolume]
	if at < 0 || old == nil {
		return pgupgrade.ErrChanged
	}
	if sw.Suffix != "" {
		var nv domain.Resource
		raw, _ := json.Marshal(old)
		_ = json.Unmarshal(raw, &nv)
		nv.Hostname = ""
		base := reUpgraded.ReplaceAllString(old.Name, "") + " (" + sw.Suffix + ")"
		nv.Name = base
		for i := 2; uniqueName(doc, nv.Name, sw.ToVolume) != nil; i++ {
			nv.Name = base + " " + strconv.Itoa(i)
		}
		doc.Resources[sw.ToVolume] = &nv
	} else if doc.Resources[sw.ToVolume] == nil {
		return pgupgrade.ErrChanged
	}
	r.Volumes[at].Volume = sw.ToVolume
	var spec any
	_ = json.Unmarshal(r.Spec, &spec)
	raw, err := json.Marshal(domain.MergePatch(spec, map[string]any{"source": map[string]any{"image": sw.ToImage}}))
	if err != nil {
		return err
	}
	r.Spec = raw
	if v, ok := r.Variables["PGDATA"]; ok && sw.UnsetPGData != "" && v.Value == sw.UnsetPGData {
		delete(r.Variables, "PGDATA")
	}
	if sw.SetPGData != "" {
		if r.Variables == nil {
			r.Variables = map[string]domain.Variable{}
		}
		r.Variables["PGDATA"] = domain.Variable{Value: sw.SetPGData}
	}
	return nil
}

// pgCommit writes a revision of e that edit makes, and what after adds, in one transaction.
func (s *Server) pgCommit(ctx context.Context, e *domain.Environment, msg string, edit func(store.Tx, *domain.Document) error, after func(store.Tx, *domain.Revision) error) error {
	var rev *domain.Revision
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		if err := edit(tx, doc); err != nil {
			return err
		}
		if rev, err = tx.AppendRevision(ctx, e.ID, head.Number, doc, msg); err != nil {
			return err
		}
		if err := s.emitRevision(ctx, tx, nil, e, head.Document, rev); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number, Text: fmt.Sprintf("%s (revision %d)", msg, rev.Number), Message: msg})); err != nil {
			return err
		}
		if after != nil {
			return after(tx, rev)
		}
		return nil
	})
	if err == nil {
		s.index.put(e.ID, rev.Document)
	}
	return err
}

func (h upgradeHost) DropVolume(ctx context.Context, envID, volID string) error {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	e, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return err
	}
	gone := errors.New("not in the project")
	err = s.pgCommit(ctx, e, "Remove the volume of the other Postgres version", func(tx store.Tx, doc *domain.Document) error {
		for _, r := range doc.Resources {
			if r != nil && slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return v.Volume == volID }) {
				return pgupgrade.ErrInUse
			}
		}
		ds, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, Unfinished: true}, store.Page{Limit: 1000})
		if err != nil {
			return err
		}
		for _, d := range ds.Items {
			if slices.ContainsFunc(deploy.ReadSnapshot(d).Volumes, func(m deploy.Mount) bool { return m.VolumeID == volID }) {
				return pgupgrade.ErrInUse
			}
		}
		if doc.Resources[volID] == nil {
			return gone
		}
		delete(doc.Resources, volID)
		return nil
	}, nil)
	if errors.Is(err, gone) { // someone removed it from the project already: only its data is left
		return nil
	}
	return err
}

func (h upgradeHost) ImagesFor(ext string, major int) []string {
	c, err := bundledCatalog()
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range c.Databases() {
		if d.Service.Ext.Engine != "postgres" {
			continue
		}
		for _, x := range d.Service.Ext.Extensions {
			if img := strings.ReplaceAll(x.Image, "${MAJOR}", strconv.Itoa(major)); x.Name == ext && !slices.Contains(out, img) {
				out = append(out, img)
			}
		}
	}
	return out
}
