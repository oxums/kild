package pgupgrade

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Actions of POST /v1/databases/{id}/upgrade.
const (
	ActPlan     = "plan"
	ActRehearse = "rehearse"
	ActRun      = "run"
	ActRevert   = "revert"
	ActStop     = "stop"
	ActKeep     = "keep"
)

// Request is one action on a database.
type Request struct {
	EnvironmentID, ResourceID string
	Action                    string
	Image                     string // plan, rehearse, run: the new image; "" with run: the rehearsed one
	Method                    string // "": Kild chooses
	Confirm                   string // run, revert, keep: the database's name
	SaveFirst                 bool   // revert: back up what the new version holds first
	Skip                      bool   // run: without a rehearsal
	By                        string
	OnTx                      func(tx store.Tx) error // the API's audit entry
}

// Plan is what an upgrade would do, before anything is copied.
type Plan struct {
	Image       string    `json:"image"`
	FromMajor   int       `json:"fromMajor"`
	ToMajor     int       `json:"toMajor" doc:"0: the image's tag does not say; the rehearsal finds out."`
	Method      string    `json:"method" enum:"dump,pg_upgrade"`
	Why         string    `json:"why" doc:"Why this method."`
	SizeBytes   int64     `json:"sizeBytes"`
	SkipLimitMs int64     `json:"skipLimitMs" doc:"With run and skipRehearsal: after this long with writes stopped, the old version starts again."`
	NeedBytes   int64     `json:"needBytes" doc:"What it takes on the disk while it works, next to the database."`
	FreeBytes   int64     `json:"freeBytes" doc:"0: unknown."`
	Findings    []Finding `json:"findings" nullable:"false" doc:"What the running database says. The new image is only looked at in the rehearsal."`
}

// A tag is the version (17.2-alpine), or names it after "pg" (0.8.0-pg17, 2.19.0-pg17).
var reMajor = regexp.MustCompile(`pg(\d{1,2})(?:\D|$)|^(\d{1,2})(?:[.\-]|$)`)

// tagMajor is the Postgres version an image's tag names, 0 for none.
func tagMajor(image string) int {
	image, _, _ = strings.Cut(image, "@")
	_, tag, ok := strings.Cut(image[strings.LastIndex(image, "/")+1:], ":")
	if !ok {
		return 0
	}
	n := 0
	for _, m := range reMajor.FindAllStringSubmatch(tag, -1) {
		if n == 0 || m[1] != "" {
			n, _ = strconv.Atoi(cmp.Or(m[1], m[2]))
		}
	}
	return n
}

// ready resolves a database that an upgrade can start from.
func (m *Manager) ready(ctx context.Context, envID, resID string) (*backup.Live, error) {
	l, err := m.Backups.Live(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	switch {
	case !l.Postgres:
		return nil, backup.NewProblem("not_postgres", l.Name+" is not a Postgres database", "The guided upgrade knows Postgres only.", "Back it up, switch the image with an empty volume, and restore the backup into it (Settings, Image).", nil)
	case l.VolumeKey == "":
		return nil, backup.NewProblem("no_volume", l.Name+" has no volume", "Its data lives in its container and is gone with it, so there is nothing to carry over.", "Attach a volume first, or just change the image.", nil)
	case l.DeploymentID == "" || l.Asleep:
		return nil, backup.NewProblem("not_running", l.Name+" is not running", "The upgrade asks the running database what is in it.", "Start it (deploy it, or resume it), then try again.", nil)
	}
	return l, nil
}

// readyBack is ready for a way back, which people want most when the new version
// crashed: then it is about the deployment that ran last, and down is true.
func (m *Manager) readyBack(ctx context.Context, envID, resID string) (l *backup.Live, down bool, err error) {
	l, err = m.ready(ctx, envID, resID)
	var p *backup.Problem
	if !errors.As(err, &p) || p.Code != "not_running" {
		return l, false, err
	}
	ds, derr := m.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Latest: true}, store.Page{Limit: 1})
	if derr != nil {
		return nil, false, derr
	}
	if len(ds.Items) == 0 || !ds.Items[0].State.Terminal() { // paused, asleep or on its way: it can be asked soon
		return nil, false, err
	}
	l, err = m.Backups.LiveOf(ctx, envID, resID, ds.Items[0].ID)
	return l, true, err
}

func cleanImage(img string) (string, error) {
	img = strings.TrimSpace(img)
	if img == "" || strings.ContainsAny(img, " \t\n\"'$`") {
		return "", fmt.Errorf("%w: image %q is not an image reference: write it as repository:tag, like postgres:18", store.ErrInvalid, img)
	}
	return img, nil
}

func checkMethod(s string) error {
	if s != "" && s != MethodDump && s != MethodLink {
		return fmt.Errorf("%w: method must be %s, %s or empty (Kild chooses)", store.ErrInvalid, MethodDump, MethodLink)
	}
	return nil
}

// Plan looks at the running database only. It takes a second and changes nothing.
func (m *Manager) Plan(ctx context.Context, q Request) (*Plan, error) {
	img, err := cleanImage(q.Image)
	if err == nil {
		err = checkMethod(q.Method)
	}
	if err != nil {
		return nil, err
	}
	if m.Group != nil { // before the server is asked: one that is failing over answers nothing useful
		g, err := m.Group(ctx, q.EnvironmentID, q.ResourceID)
		if err != nil {
			return nil, err
		}
		if g != nil {
			return nil, groupProblem(g)
		}
	}
	live, err := m.ready(ctx, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, err
	}
	j := &job{Manager: m, live: live, w: &work{}, log: func(string, ...any) {}}
	j.set, _ = m.Backups.Chain(ctx, live.ProjectID, live.EnvironmentID)
	l, _, err := j.readLiveServer(ctx)
	if err != nil {
		return nil, err
	}
	p := &Plan{Image: img, FromMajor: l.major(), ToMajor: tagMajor(img)}
	if p.ToMajor > 0 {
		if pr := refuse(p.FromMajor, p.ToMajor, img); pr != nil {
			return nil, pr
		}
	}
	r := j.room(ctx, l)
	p.Method, p.Why, _ = pickMethod(q.Method, l, nil, r.Used, int64(setDumpMax.Get(m.Config, j.set)))
	p.SizeBytes, p.FreeBytes, p.NeedBytes = r.Used, r.Free, need(p.Method, r.Used, l.TextIndexes)
	p.SkipLimitMs = stopLimit(m.Config, j.set, &work{Unrehearsed: true}).Milliseconds()
	p.Findings = judge(l, nil, r, p.FromMajor, p.ToMajor, p.NeedBytes, nil)
	return p, nil
}

// Act starts or stops something. What it started runs as a job.
func (m *Manager) Act(ctx context.Context, q Request) (*store.Restore, error) {
	switch q.Action {
	case ActRehearse:
		return m.rehearse(ctx, q)
	case ActRun:
		return m.startRun(ctx, q)
	case ActRevert:
		return m.startRevert(ctx, q)
	case ActStop:
		return m.stopRun(ctx, q)
	case ActKeep:
		return m.keep(ctx, q)
	}
	return nil, fmt.Errorf("%w: unknown action %q", store.ErrInvalid, q.Action)
}

func (m *Manager) enabled(ctx context.Context, l *backup.Live) error {
	c, _ := m.Backups.Chain(ctx, l.ProjectID, l.EnvironmentID)
	if SetEnabled.Get(m.Config, c) {
		return nil
	}
	return backup.NewProblem("upgrades_off", "Guided upgrades are turned off", "The setting pgupgrade.enabled is off on this server.", "Turn it on: kild config set pgupgrade.enabled true.", nil)
}

func newResourceID() string { return domain.NewID(domain.PrefixResource) }

// create writes a record and books its job, unless something else is going on with the database.
func (m *Manager) create(ctx context.Context, q Request, l *backup.Live, w *work) (*store.Restore, error) {
	w.By = q.By
	r := &store.Restore{ID: domain.NewID("rst"), Purpose: backup.PurposeUpgrade, SourceEnvironmentID: l.EnvironmentID, SourceResourceID: l.ResourceID, TargetEnvironmentID: l.EnvironmentID,
		TargetResourceID: l.ResourceID, TargetResourceName: l.Name, State: store.RestorePreparing, Work: marshal(w)}
	for _, n := range stepsOf[w.Mode] {
		s := store.RestoreStep{Name: n, State: store.StepPending}
		if n == stepSave && !w.SaveFirst {
			s.State = store.StepSkipped
		}
		r.Steps = append(r.Steps, s)
	}
	return r, m.Store.Tx(ctx, func(tx store.Tx) error {
		if err := m.free(ctx, tx, l, w); err != nil {
			return err
		}
		if err := tx.CreateRestore(ctx, r); err != nil {
			return err
		}
		if q.OnTx != nil {
			if err := q.OnTx(tx); err != nil {
				return err
			}
		}
		return m.Backups.EnqueueUpgrade(ctx, tx, r.ID)
	})
}

// free fails when another job works on the database.
func (m *Manager) free(ctx context.Context, tx store.Tx, l *backup.Live, w *work) error {
	var busy *store.Restore
	if err := each(ctx, tx, l.EnvironmentID, func(r *store.Restore) bool {
		if r.TargetResourceID == l.ResourceID && open(r) {
			busy = r
		}
		return busy == nil
	}); err != nil {
		return err
	}
	if busy != nil {
		return backup.NewProblem("upgrade_running", "This database is being upgraded already", "A "+cmp.Or(map[string]string{ModeRun: "upgrade", ModeRevert: "way back"}[workOf(busy).Mode], "rehearsal")+" runs ("+busy.ID+").", "Wait for it, or stop it: kild db upgrade "+l.Name+" --stop.", store.ErrConflict)
	}
	if w.Mode == ModeRehearsal {
		return nil
	}
	// These work with the running database, and it is about to stop.
	bs, err := tx.ListBackups(ctx, store.BackupFilter{EnvironmentID: l.EnvironmentID, ResourceID: l.ResourceID, States: []store.BackupState{store.BackupQueued, store.BackupRunning}}, store.Page{Limit: 1})
	if err != nil {
		return err
	}
	if len(bs.Items) > 0 {
		return backup.NewProblem("backup_running", "A backup of this database runs", "Stopping the database now would break it off.", "Wait for backup "+bs.Items[0].ID+" (kild backup list), then start again.", store.ErrConflict)
	}
	rs, err := tx.ListRestores(ctx, store.RestoreFilter{EnvironmentID: l.EnvironmentID, Purpose: backup.PurposeRestore, States: []string{store.RestorePreparing, store.RestoreRestoring, store.RestoreVerifying, store.RestoreReady}}, store.Page{Limit: 500})
	if err != nil {
		return err
	}
	for _, r := range rs.Items {
		if r.TargetResourceID == l.ResourceID {
			return backup.NewProblem("restore_open", "A restore of this database is open", "Restore "+r.ID+" is "+r.State+", and it would put data of the old version in place.", "Swap it in and deploy, or abort it: kild backup restores abort "+r.ID+".", store.ErrConflict)
		}
	}
	return settled(ctx, tx, l.EnvironmentID, l.ResourceID, l.DeploymentID, w.state(domain.DeployActive), "")
}

func (m *Manager) rehearse(ctx context.Context, q Request) (*store.Restore, error) {
	p, err := m.Plan(ctx, q)
	if err != nil {
		return nil, err
	}
	l, err := m.ready(ctx, q.EnvironmentID, q.ResourceID)
	if err == nil {
		err = m.enabled(ctx, l)
	}
	if err != nil {
		return nil, err
	}
	if f := blocked(p.Findings); f != nil { // known already: no need to try
		return nil, backup.NewProblem(f.Code, f.What, f.Why+cond(len(f.Items) > 0, " ("+strings.Join(f.Items, ", ")+")", ""), f.Fix, nil)
	}
	w := m.fresh(l, ModeRehearsal, p.Image, q.Method)
	w.From, w.To = p.FromMajor, p.ToMajor
	return m.create(ctx, q, l, w)
}

func (m *Manager) fresh(l *backup.Live, mode, image, method string) *work {
	return &work{Mode: mode, FromImage: l.Image, FromTag: l.ProjectImage(), ToImage: image, Want: method, DeploymentID: l.DeploymentID, OldVolume: l.VolumeID()}
}

func confirmed(q Request, name, what string) error {
	if strings.TrimSpace(q.Confirm) == name {
		return nil
	}
	return backup.NewProblem("confirm_mismatch", "Type the database's name to confirm", what, fmt.Sprintf("Send confirm: %q (CLI: --yes after reading the prompt).", name), nil)
}

// latest finds the newest record of a database that fits.
func (m *Manager) latest(ctx context.Context, envID, resID string, fits func(*store.Restore, *work) bool) (r *store.Restore, w *work, err error) {
	err = each(ctx, m.Store, envID, func(x *store.Restore) bool {
		if xw := workOf(x); x.TargetResourceID == resID && fits(x, xw) {
			r, w = x, xw
		}
		return r == nil
	})
	return r, w, err
}

func (m *Manager) startRun(ctx context.Context, q Request) (*store.Restore, error) {
	l, err := m.ready(ctx, q.EnvironmentID, q.ResourceID)
	if err == nil {
		err = m.enabled(ctx, l)
	}
	if err == nil {
		err = checkMethod(q.Method)
	}
	if err != nil {
		return nil, err
	}
	r, w, err := m.latest(ctx, q.EnvironmentID, q.ResourceID, func(r *store.Restore, w *work) bool { return w.Mode == ModeRehearsal && r.State == store.RestoreDone })
	if err != nil {
		return nil, err
	}
	img := strings.TrimSpace(q.Image)
	c, _ := m.Backups.Chain(ctx, l.ProjectID, l.EnvironmentID)
	other := r == nil || img != "" && img != w.ToImage || q.Method != "" && q.Method != w.Method || w.DeploymentID != l.DeploymentID && w.FromImage != l.Image
	if q.Skip && (other || time.Since(r.UpdatedAt) > setStale.Get(m.Config, c)) { // a rehearsal that fits is worth more: then it is a run like any other
		return m.unrehearsed(ctx, q, l, c)
	}
	if other {
		return nil, backup.NewProblem("not_rehearsed", "Rehearse this upgrade first", "An upgrade stops the database, and only a rehearsal on a copy knows for how long and whether it works. There is none of "+cmp.Or(img, "a new version")+" for what runs now.",
			"Rehearse it: kild db upgrade "+l.Name+" --image "+cmp.Or(img, "postgres:<version>")+".", store.ErrConflict)
	}
	if d := setStale.Get(m.Config, c); time.Since(r.UpdatedAt) > d {
		return nil, backup.NewProblem("rehearsal_stale", "The rehearsal is too old", "It is from "+r.UpdatedAt.Format("2 January 15:04 MST")+", and the database may have changed a lot since.", "Rehearse again. How old one may be is pgupgrade.rehearsal.max_age.", store.ErrConflict)
	}
	if err := confirmed(q, l.Name, fmt.Sprintf("Writes to %s stop for about %s while its data is copied, upgraded and compared.", l.Name, time.Duration(w.EstimateMs*int64(time.Millisecond)).Round(time.Second))); err != nil {
		return nil, err
	}
	n := m.fresh(l, ModeRun, w.ToImage, w.Method)
	n.From, n.To, n.Method, n.EstimateMs, n.EstimateMaxMs, n.Of = w.From, w.To, w.Method, w.EstimateMs, w.EstimateMaxMs, ""
	return m.create(ctx, q, l, n)
}

// unrehearsed starts an upgrade that nobody tried on a copy: the check runs, and the rest is found out
// while the database is stopped.
func (m *Manager) unrehearsed(ctx context.Context, q Request, l *backup.Live, c config.Chain) (*store.Restore, error) {
	p, err := m.Plan(ctx, q)
	if err != nil {
		return nil, err
	}
	if f := blocked(p.Findings); f != nil {
		return nil, backup.NewProblem(f.Code, f.What, f.Why+cond(len(f.Items) > 0, " ("+strings.Join(f.Items, ", ")+")", ""), f.Fix, nil)
	}
	n := m.fresh(l, ModeRun, p.Image, q.Method)
	n.From, n.To, n.Unrehearsed = p.FromMajor, p.ToMajor, true
	if err := confirmed(q, l.Name, fmt.Sprintf("There was no rehearsal, so nobody knows how long writes to %s stop, nor whether its data loads into the new version. You find out while it is stopped. "+
		"If it does not work, or takes longer than %s, the old version starts again with all its data.", l.Name, span(stopLimit(m.Config, c, n)))); err != nil {
		return nil, err
	}
	return m.create(ctx, q, l, n)
}

// span writes a duration without the parts that are zero: 6h, not 6h0m0s.
func span(d time.Duration) string {
	s := d.Round(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// wayBack is the upgrade that can be taken back, with its old volume.
func (m *Manager) wayBack(ctx context.Context, envID, resID string) (*store.Restore, *work, error) {
	r, w, err := m.latest(ctx, envID, resID, func(r *store.Restore, w *work) bool {
		return r.State == store.RestoreSwapped && (w.Mode == ModeRun || w.Mode == ModeRevert)
	})
	if err != nil || r == nil || w.Mode != ModeRun || w.Spare == "" || w.SpareUntil == nil || time.Now().After(*w.SpareUntil) {
		return nil, nil, err
	}
	return r, w, nil
}

func (m *Manager) startRevert(ctx context.Context, q Request) (*store.Restore, error) {
	l, down, err := m.readyBack(ctx, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, err
	}
	of, w, err := m.wayBack(ctx, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, err
	}
	if of == nil || l.VolumeID() != w.NewVolume {
		return nil, errNoWayBack
	}
	if down && q.SaveFirst {
		return nil, backup.NewProblem("not_running", "The newer data can't be backed up now", l.Name+" is not running, and a backup asks the running database.",
			"Go back without the backup: the volume with the newer data is kept as well. Or deploy it again first.", store.ErrConflict)
	}
	lost := m.Writes(ctx, l, w)
	if err := confirmed(q, l.Name, "The data goes back to what it was at "+w.StoppedAt.Format("2 January 15:04:05 MST")+". "+lost.words()); err != nil {
		return nil, err
	}
	n := m.fresh(l, ModeRevert, w.FromTag, "")
	n.From, n.To, n.Method = w.To, w.From, w.Method
	n.NewVolume, n.BackID, n.Of, n.SaveFirst, n.SetPGData = w.OldVolume, w.DeploymentID, of.ID, q.SaveFirst, w.SetPGData
	n.Down = down
	return m.create(ctx, q, l, n)
}

func (m *Manager) stopRun(ctx context.Context, q Request) (*store.Restore, error) {
	r, _, err := m.latest(ctx, q.EnvironmentID, q.ResourceID, func(r *store.Restore, _ *work) bool { return open(r) })
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: nothing runs that could be stopped", store.ErrConflict)
	}
	if err := m.change(ctx, r.ID, func(tx store.Tx, cur *store.Restore, w *work) error {
		if !open(cur) {
			return fmt.Errorf("%w: it has just ended", store.ErrConflict)
		}
		if w.NewDeploymentID != "" {
			return backup.NewProblem("too_late", "It is switching already", "The new version is starting.", "Wait a moment. If you want the old version, use Go back then: kild db upgrade "+r.TargetResourceName+" --back.", store.ErrConflict)
		}
		w.Stop, r = true, cur
		if q.OnTx != nil {
			return q.OnTx(tx)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if stop := m.stops[r.ID]; stop != nil {
		stop(errStopped)
	}
	return r, nil
}

// keep ends the time to go back now, to have the disk space.
func (m *Manager) keep(ctx context.Context, q Request) (*store.Restore, error) {
	r, w, err := m.latest(ctx, q.EnvironmentID, q.ResourceID, func(_ *store.Restore, w *work) bool { return w.Spare != "" })
	if err != nil {
		return nil, err
	}
	if r == nil || open(r) {
		return nil, fmt.Errorf("%w: there is no old volume that is kept", store.ErrConflict)
	}
	if err := confirmed(q, r.TargetResourceName, "The volume with the other version's data is deleted now. After that there is no way back."); err != nil {
		return nil, err
	}
	return r, m.drop(ctx, r, w, q.OnTx)
}

// drop deletes the volume a record keeps: first nobody can choose it any more, then its data goes.
func (m *Manager) drop(ctx context.Context, r *store.Restore, w *work, onTx func(store.Tx) error) error {
	forget := func() error {
		return m.change(ctx, r.ID, func(_ store.Tx, _ *store.Restore, cur *work) error {
			if cur.Spare == w.Spare {
				cur.Spare, cur.SpareUntil = "", nil
			}
			return nil
		})
	}
	err := m.Store.Tx(ctx, func(tx store.Tx) error {
		var busy *store.Restore
		if err := each(ctx, tx, r.TargetEnvironmentID, func(x *store.Restore) bool {
			if x.TargetResourceID == r.TargetResourceID && open(x) && workOf(x).Mode != ModeRehearsal {
				busy = x
			}
			return busy == nil
		}); err != nil {
			return err
		}
		if busy != nil {
			return fmt.Errorf("%w: %s works with it", store.ErrConflict, busy.ID)
		}
		if onTx != nil {
			return onTx(tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	log := m.Backups.Logf(r.ID)
	if err := m.Host.DropVolume(ctx, r.TargetEnvironmentID, w.Spare); errors.Is(err, ErrInUse) {
		log("The old volume is in use again, so it is kept")
		return forget()
	} else if errors.Is(err, store.ErrNotFound) { // the environment is gone
		if w.On != nil && w.Spare == w.NewVolume && w.NewDeploymentID == "" { // a copy that nothing was ever switched to
			if err := m.gone(r, w).DeleteVolume(ctx, w.Spare); err != nil && !errors.Is(err, component.ErrNotFound) {
				return err
			}
		}
		return forget()
	} else if err != nil {
		return err
	}
	l, err := m.Backups.LiveOf(ctx, r.TargetEnvironmentID, r.TargetResourceID, w.DeploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return forget()
	}
	if err != nil {
		return err
	}
	for _, id := range []string{helperID(r.ID, "old"), helperID(r.ID, "new")} {
		if err := l.Release(ctx, deploy.VolumeKey(r.TargetEnvironmentID, w.Spare), id); err != nil {
			return err
		}
	}
	if err := l.DeleteVolume(ctx, w.Spare); err != nil {
		return err
	}
	log("The volume that was kept to go back is deleted")
	return forget()
}

// Run deletes old volumes whose time is over, until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	start := time.Now()
	for {
		m.Expire(ctx, start.Add(time.Since(start))) // the time that really passed: a clock set ahead must not end the time to go back
		t := time.NewTimer(setExpire.Get(m.Config, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Expire is one round of Run.
func (m *Manager) Expire(ctx context.Context, now time.Time) {
	var due []*store.Restore
	if err := each(ctx, m.Store, "", func(r *store.Restore) bool {
		if w := workOf(r); !open(r) && w.Spare != "" && w.SpareUntil != nil && now.After(*w.SpareUntil) {
			due = append(due, r)
		}
		return true
	}); err != nil {
		m.Logger.Warn("looking for old volumes failed; the next round tries again", "err", err)
	}
	for _, r := range slices.Backward(due) {
		if err := m.drop(ctx, r, workOf(r), nil); err != nil && ctx.Err() == nil {
			m.Logger.Warn("an old volume could not be deleted; the next round tries again", "upgrade", r.ID, "volume", workOf(r).Spare, "err", err)
		}
	}
}

// Written is how much changed in a database since its upgrade.
type Written struct {
	Known bool  `json:"known" doc:"false: the database was restarted hard or its statistics were reset, so nobody can tell. Something may have been written."`
	Rows  int64 `json:"rows" doc:"Rows inserted, changed or deleted since the upgrade."`
}

func (w *Written) words() string {
	switch {
	case !w.Known:
		return "How much was written since then can't be told: assume that something was, and that it would be missing."
	case w.Rows == 0:
		return "Nothing was written since then."
	case w.Rows == 1:
		return "One changed row since then would be missing."
	}
	return fmt.Sprintf("%d changed rows since then would be missing.", w.Rows)
}

// Writes asks the running database how much was written since the upgrade w.
func (m *Manager) Writes(ctx context.Context, l *backup.Live, w *work) *Written {
	out := &Written{}
	j := &job{Manager: m, live: l, w: w, log: func(string, ...any) {}}
	c, err := l.Workload(ctx)
	if err != nil {
		return out
	}
	ask := j.askLive(c)
	info, err := ask(ctx, "Reading the databases", "template1", `SELECT json_build_array('db', datname) FROM pg_database WHERE datallowconn;`)
	if err != nil {
		return out
	}
	left := len(w.Baseline)
	for _, d := range info {
		ls, err := ask(ctx, "Counting changes", d.at(1), changesSQL)
		if err != nil || len(ls) == 0 {
			return &Written{}
		}
		n, _ := strconv.ParseInt(ls[0].at(2), 10, 64)
		if b := w.Baseline[d.at(1)]; b != nil { // else it is new: all of it was written since
			left--
			was, _ := strconv.ParseInt(b[0], 10, 64)
			if n -= was; n < 0 || ls[0].at(3) != b[1] {
				return &Written{}
			}
		}
		out.Rows += n
	}
	out.Known = left == 0 // a database that is gone was changed too, by how much nobody knows
	return out
}

// OldDeployment says why deployment d can't be rolled back to: it ran another
// major version, on data that is not the resource's any more. nil: it can.
func (m *Manager) OldDeployment(ctx context.Context, d *domain.Deployment, volumes []string) error {
	r, w, err := m.latest(ctx, d.EnvironmentID, d.ResourceID, func(_ *store.Restore, w *work) bool {
		return w.NewDeploymentID != "" && (slices.Contains(volumes, w.OldVolume) || slices.Contains(volumes, w.NewVolume))
	})
	if err != nil || r == nil {
		return err
	}
	return backup.NewProblem("before_upgrade", "That deployment ran Postgres of another major version", "It would start on the data from before (or after) the upgrade of "+w.StoppedAt.Format("2 January 15:04 MST")+", and everything written since would be missing without a word.",
		"Use Go back in Settings, Image (kild db upgrade "+r.TargetResourceName+" --back). It says what would be missing. After the time to go back, restore a backup.", store.ErrConflict)
}
