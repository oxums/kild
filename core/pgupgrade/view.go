package pgupgrade

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// State is where a database stands with its upgrades.
type State struct {
	ResourceID    string `json:"resourceId"`
	EnvironmentID string `json:"environmentId"`
	Name          string `json:"name"`
	Image         string `json:"image" doc:"What the project names now."`
	Major         int    `json:"major" doc:"The running version by its image's tag; 0: the tag does not say."`
	Supported     bool   `json:"supported" doc:"A guided upgrade can start."`
	Reason        string `json:"reason,omitempty" doc:"Why not, and what to do about it."`
	Phase         string `json:"phase" enum:"idle,rehearsing,rehearsed,stale,running,switching,upgraded,reverting,failed" doc:"rehearsed: run can start. stale: its rehearsal is too old, or of something else than what runs. switching: it can't be stopped any more. upgraded: it can go back. failed: the newest try did not work; its error says why, and noHarm that the old version goes on."`

	Rehearsal *Run     `json:"rehearsal" doc:"The newest one."`
	Run       *Run     `json:"run" doc:"The newest upgrade."`
	Revert    *Run     `json:"revert" doc:"The newest way back, when it is newer than the upgrade."`
	Writes    *Written `json:"writes" doc:"Only with ?writes=true, while it can go back."`

	RevertWindowMs int64 `json:"revertWindowMs" doc:"How long an upgrade could be taken back (pgupgrade.revert.window)."`
	StopLimitMs    int64 `json:"stopLimitMs" doc:"After this much of stopped writes an upgrade gives up and starts the old version again."`
}

// Run is a rehearsal, an upgrade or a way back.
type Run struct {
	ID        string              `json:"id" doc:"Its log is GET /v1/restores/{id}/logs."`
	Mode      string              `json:"mode" enum:"rehearsal,run,revert"`
	State     string              `json:"state" enum:"running,done,failed,stopped"`
	FromImage string              `json:"fromImage"`
	ToImage   string              `json:"toImage"`
	FromMajor int                 `json:"fromMajor"`
	ToMajor   int                 `json:"toMajor"`
	Method    string              `json:"method,omitempty" enum:"dump,pg_upgrade"`
	Why       string              `json:"why,omitempty" doc:"Why this method."`
	Steps     []store.RestoreStep `json:"steps" nullable:"false"`
	StartedAt time.Time           `json:"startedAt"`
	EndedAt   *time.Time          `json:"endedAt"`

	WritesStoppedAt *time.Time `json:"writesStoppedAt"`
	WritesResumedAt *time.Time `json:"writesResumedAt"`
	EstimateMs      int64      `json:"estimateMs" doc:"How long writes stop, measured in the rehearsal."`
	EstimateMaxMs   int64      `json:"estimateMaxMs" doc:"With the margin of pgupgrade.estimate.padding."`
	SizeBytes       int64      `json:"sizeBytes"`

	Findings []Finding          `json:"findings" nullable:"false"`
	Compared *Compared          `json:"compared"`
	Error    *store.BackupError `json:"error"`
	NoHarm   bool               `json:"noHarm" doc:"It failed, and what ran before runs, with all its data."`
	Undoing  bool               `json:"undoing" doc:"It failed, and the version that ran before is being started again."`

	KeptUntil *time.Time `json:"keptUntil" doc:"Until then the other version's volume is kept."`
	CanRevert bool       `json:"canRevert"`
	BackupID  string     `json:"backupId,omitempty" doc:"A way back: the backup of the newer data that was asked for."`
}

func view(r *store.Restore, w *work) *Run {
	v := &Run{ID: r.ID, Mode: w.Mode, State: "running", FromImage: w.FromTag, ToImage: w.ToImage, FromMajor: w.From, ToMajor: w.To, Method: w.Method, Why: w.Why, Steps: r.Steps, StartedAt: r.CreatedAt,
		WritesStoppedAt: w.StoppedAt, WritesResumedAt: w.StartedAt, EstimateMs: w.EstimateMs, EstimateMaxMs: w.EstimateMaxMs, SizeBytes: w.Size, Findings: append([]Finding{}, w.Findings...), Compared: w.Compared, Error: r.Error,
		KeptUntil: w.SpareUntil, BackupID: r.PreRestoreBackupID}
	if v.Steps == nil {
		v.Steps = []store.RestoreStep{}
	}
	if w.NewDeploymentID == "" { // a copy that is only waiting to be deleted
		v.KeptUntil = nil
	}
	if open(r) {
		if w.Undo {
			v.Undoing, v.Error = true, w.UndoWhy
		}
		return v
	}
	v.State, v.EndedAt = "done", &r.UpdatedAt
	if r.State == store.RestoreFailed {
		v.State, v.NoHarm = "failed", !w.Harm
		if r.Error != nil && r.Error.Code == errStopped.Code {
			v.State = "stopped"
		}
	}
	return v
}

// State reads where a database stands. writes also asks it how much was written since its upgrade.
func (m *Manager) State(ctx context.Context, envID, resID string, writes bool) (*State, error) {
	l, err := m.Backups.Live(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	c, _ := m.Backups.Chain(ctx, l.ProjectID, envID)
	s := &State{ResourceID: resID, EnvironmentID: envID, Name: l.Name, Image: l.ProjectImage(), Major: tagMajor(l.Tag), Supported: true, Phase: "idle", RevertWindowMs: setWindow.Get(m.Config, c).Milliseconds(), StopLimitMs: setStopLimit.Get(m.Config, c).Milliseconds()}
	if _, err := m.ready(ctx, envID, resID); err != nil {
		s.Supported, s.Reason = false, reason(err)
	} else if err := m.enabled(ctx, l); err != nil {
		s.Supported, s.Reason = false, reason(err)
	} else if m.Group != nil {
		if g, err := m.Group(ctx, envID, resID); err != nil {
			return nil, err
		} else if g != nil {
			s.Supported, s.Reason = false, reason(groupProblem(g))
		}
	}

	var newest, runR *store.Restore
	var newestW, runW, rehW *work
	if err := each(ctx, m.Store, envID, func(r *store.Restore) bool {
		if r.TargetResourceID != resID {
			return true
		}
		w := workOf(r)
		if newest == nil {
			newest, newestW = r, w
		}
		switch {
		case w.Mode == ModeRehearsal && s.Rehearsal == nil:
			s.Rehearsal, rehW = view(r, w), w
		case w.Mode == ModeRevert && s.Revert == nil && s.Run == nil:
			s.Revert = view(r, w)
		case w.Mode == ModeRun && s.Run == nil:
			s.Run, runR, runW = view(r, w), r, w
		}
		return s.Rehearsal == nil || s.Run == nil
	}); err != nil {
		return nil, err
	}
	if newest == nil {
		return s, nil
	}
	back, backW, err := m.wayBack(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	if back != nil && runR != nil && back.ID == runR.ID && l.VolumeID() == backW.NewVolume {
		s.Run.CanRevert = true
	}
	if runW != nil && s.StopLimitMs == 0 {
		s.StopLimitMs = stopLimit(m.Config, c, runW).Milliseconds()
	} else if rehW != nil && s.StopLimitMs == 0 {
		s.StopLimitMs = stopLimit(m.Config, c, rehW).Milliseconds()
	}
	stopped := newest.Error != nil && newest.Error.Code == errStopped.Code
	switch {
	case open(newest) && newestW.Mode == ModeRehearsal:
		s.Phase = "rehearsing"
	case open(newest) && newestW.Mode == ModeRevert:
		s.Phase = "reverting"
	case open(newest) && newestW.NewDeploymentID != "" && !newestW.Undo:
		s.Phase = "switching"
	case open(newest):
		s.Phase = "running"
	case newest.State == store.RestoreFailed && !stopped:
		s.Phase = "failed"
	case newestW.Mode == ModeRehearsal && newest.State == store.RestoreDone:
		s.Phase = "rehearsed"
		if time.Since(newest.UpdatedAt) > setStale.Get(m.Config, c) || newestW.DeploymentID != l.DeploymentID && newestW.FromImage != l.Image {
			s.Phase = "stale"
		}
	case s.Run != nil && s.Run.CanRevert:
		s.Phase = "upgraded"
	}
	if writes && s.Run != nil && s.Run.CanRevert {
		s.Writes = m.Writes(ctx, l, runW)
	}
	return s, nil
}

func reason(err error) string {
	var p *backup.Problem
	if errors.As(err, &p) {
		return p.What + ". " + p.Why + " " + p.Fix
	}
	return err.Error()
}

// stopLimit is how long an upgrade may keep the database stopped.
func stopLimit(cfg *config.Resolver, c config.Chain, w *work) time.Duration {
	if d := setStopLimit.Get(cfg, c); d > 0 {
		return d
	}
	if w.Unrehearsed { // nothing says what is long for it
		return setTimeout.Get(cfg, c)
	}
	return max(3*time.Duration(w.EstimateMs)*time.Millisecond, 10*time.Minute)
}
