package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

// Scheduling: a self-rebooking backup.tick job (every backup.schedule.tick)
// books each enabled resource's next slot as a backup.scheduled job keyed by
// resource and slot, once the slot is within two ticks. Keys make booking
// idempotent across ticks, restarts and several servers; the scheduled job
// re-reads the policy and runs only if the slot is still in the schedule, so
// a changed or disabled policy never fires a stale slot. A slot missed while
// the server was down for longer than the booking horizon is skipped.

type slotArgs struct {
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Slot          int64  `json:"slot"` // unix seconds
}

func (s *Service) tickEvery() time.Duration {
	return max(setTick.Get(s.cfg, config.Instance), time.Second)
}

// bookTick books the next tick after now.
func (s *Service) bookTick(ctx context.Context, now time.Time) error {
	every := s.tickEvery()
	next := now.Truncate(every).Add(every)
	_, err := jobs.Enqueue(ctx, s.st, s.cfg, JobTick, nil, jobs.UniqueKey("backup:tick:"+strconv.FormatInt(next.Unix(), 10)), jobs.At(next), jobs.MaxAttempts(1))
	return err
}

func (s *Service) tickJob(ctx context.Context, _ *domain.Job) error {
	now := time.Now()
	// Always book the next tick, even when this one fails: the chain must not break.
	defer func() {
		if err := s.bookTick(context.WithoutCancel(ctx), now); err != nil {
			s.log.Error("booking the next backup tick failed", "err", err)
		}
	}()
	return errors.Join(s.settleInterrupted(ctx), s.Book(ctx, now))
}

// Book enqueues every scheduled backup, restore test and retention pass due
// within the booking horizon (two ticks) after now. Reads: projects (paged),
// environments, head documents and policies in a few batch queries; writes
// one transaction.
func (s *Service) Book(ctx context.Context, now time.Time) error {
	if !setEnabled.Get(s.cfg, config.Instance) {
		return nil
	}
	horizon := now.Add(2 * s.tickEvery())
	var projects []string
	for after := ""; ; {
		page, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, p := range page.Items {
			projects = append(projects, p.ID)
			s.workspaces.Store(p.ID, p.WorkspaceID) // so that no chain below asks for it
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	if len(projects) == 0 {
		return nil
	}
	envs, err := s.st.ListEnvironments(ctx, projects...)
	if err != nil {
		return err
	}
	envIDs := make([]string, 0, len(envs))
	for _, e := range envs {
		envIDs = append(envIDs, e.ID)
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return err
	}
	stored, err := s.st.ListBackupPolicies(ctx, envIDs...)
	if err != nil {
		return err
	}
	byRes := map[string]*store.BackupPolicy{}
	for _, p := range stored {
		byRes[p.EnvironmentID+"/"+p.ResourceID] = p
	}
	type booking struct {
		kind, key string
		args      slotArgs
		at        time.Time
	}
	var due []booking
	for _, env := range envs {
		head := heads[env.ID]
		if head == nil || head.Document == nil {
			continue
		}
		set, err := s.Chain(ctx, env.ProjectID, env.ID)
		if err != nil {
			return err
		}
		if !setEnabled.Get(s.cfg, set) {
			continue
		}
		for _, id := range sortedIDs(head.Document) {
			r := head.Document.Resources[id]
			image := specOf(r).Source.Image
			if r.HA != nil && !r.InHA(domain.HADatabase) {
				continue
			}
			if eng, _ := Detect(r, image); eng == nil && r.Kind != domain.KindVolume && !isMachine(r) {
				continue
			}
			p := s.Effective(set, r, image, byRes[env.ID+"/"+id], false)
			if p.NextRunAt != nil && !p.NextRunAt.After(horizon) {
				slot := p.NextRunAt.Unix()
				due = append(due, booking{JobScheduled, fmt.Sprintf("backup:sched:%s:%s:%d", env.ID, id, slot), slotArgs{env.ID, id, slot}, *p.NextRunAt})
			}
			if p.Enabled && p.RestoreTest.Enabled {
				if next, err := NextRun(p.RestoreTest.Schedule, p.Timezone, now); err == nil && !next.After(horizon) {
					due = append(due, booking{JobTestSched, fmt.Sprintf("backup:test:%s:%s:%d", env.ID, id, next.Unix()), slotArgs{env.ID, id, next.Unix()}, next})
				}
			}
		}
	}
	prune := setPruneEvery.Get(s.cfg, config.Instance)
	if prune > 0 {
		at := now.Truncate(prune).Add(prune)
		if !at.After(horizon) {
			due = append(due, booking{JobPrune, "backup:prune:" + strconv.FormatInt(at.Unix(), 10), slotArgs{}, at})
		}
	}
	if len(due) == 0 {
		return nil
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		for _, b := range due {
			if _, err := jobs.Enqueue(ctx, tx, s.cfg, b.kind, b.args, jobs.UniqueKey(b.key), jobs.At(b.at), jobs.MaxAttempts(3)); err != nil {
				return err
			}
		}
		return nil
	})
}

// slotStillDue re-reads the policy: the slot fires only if it is still one
// of the schedule's firings (the policy may have changed since booking).
func (s *Service) slotStillDue(ctx context.Context, a slotArgs, test bool) (bool, error) {
	p, err := s.PolicyFor(ctx, a.EnvironmentID, a.ResourceID)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expr := p.Schedule
	if test {
		if !p.RestoreTest.Enabled {
			return false, nil
		}
		expr = p.RestoreTest.Schedule
	}
	if !p.Enabled || p.Detected.Method == "none" {
		return false, nil
	}
	slot := time.Unix(a.Slot, 0)
	next, err := NextRun(expr, p.Timezone, slot.Add(-time.Second))
	return err == nil && next.Equal(slot), nil
}

func (s *Service) scheduledJob(ctx context.Context, job *domain.Job) error {
	var a slotArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ok, err := s.slotStillDue(ctx, a, false)
	if err != nil || !ok {
		return err
	}
	_, _, err = s.BackupNow(store.WithActor(ctx, "system"), Request{EnvironmentID: a.EnvironmentID, ResourceID: a.ResourceID, Trigger: TriggerSchedule})
	if isNotFound(err) {
		return nil
	}
	return err
}

func (s *Service) testScheduledJob(ctx context.Context, job *domain.Job) error {
	var a slotArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ok, err := s.slotStillDue(ctx, a, true)
	if err != nil || !ok {
		return err
	}
	last, err := s.st.ListBackups(ctx, store.BackupFilter{EnvironmentID: a.EnvironmentID, ResourceID: a.ResourceID, States: []store.BackupState{store.BackupSucceeded}}, store.Page{Limit: 500})
	last.Items = notBase(last.Items)
	if err != nil || len(last.Items) == 0 {
		return err // nothing to test yet
	}
	_, err = s.StartRestore(store.WithActor(ctx, "system"), RestoreRequest{BackupID: last.Items[0].ID, Purpose: PurposeTest})
	var p *Problem
	if errors.As(err, &p) || errors.Is(err, store.ErrConflict) {
		s.log.Warn("scheduled restore test not started", "backup", last.Items[0].ID, "err", err)
		return nil
	}
	return err
}

func (s *Service) pruneJob(ctx context.Context, _ *domain.Job) error {
	s.sweepLocal(ctx)
	// One pass over every resource with backups that hold data, or that were being deleted.
	seen := map[Archived]bool{}
	for after := ""; ; {
		page, err := s.st.ListBackups(ctx, store.BackupFilter{States: prunedStates}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, b := range page.Items {
			k := Archived{b.EnvironmentID, b.ResourceID}
			if seen[k] || b.State == store.BackupFailed && !removing(b) {
				continue
			}
			seen[k] = true
			if err := s.Prune(ctx, b.EnvironmentID, b.ResourceID); err != nil {
				s.log.Warn("retention pass failed", "environment", b.EnvironmentID, "resource", b.ResourceID, "err", err)
			}
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	if s.pitr == nil {
		return nil
	}
	// An archive whose base backups all failed, or were deleted, has none of those and still takes room.
	left, err := s.pitr.Archived(ctx)
	if err != nil {
		return err
	}
	for _, k := range left {
		if seen[k] {
			continue
		}
		seen[k] = true
		if err := s.pitr.Prune(ctx, k.EnvironmentID, k.ResourceID); err != nil {
			s.log.Warn("retention pass failed", "environment", k.EnvironmentID, "resource", k.ResourceID, "err", err)
		}
	}
	return nil
}

// retentionKeys are the settings that decide what retention deletes.
var retentionKeys = []string{setKeepLast.Key, setKeepHourly.Key, setKeepDaily.Key, setKeepWeekly.Key, setKeepMonthly.Key, setTimezone.Key}

// prunedStates are those retention looks at: a failed row may be half deleted.
var prunedStates = []store.BackupState{store.BackupSucceeded, store.BackupFailed}

// sweepLocal removes what a server that crashed left half-written in the local destinations.
func (s *Service) sweepLocal(ctx context.Context) {
	ds, err := s.st.ListBackupDestinations(ctx)
	if err != nil {
		s.log.Warn("unfinished uploads were not looked for", "err", err)
		return
	}
	for _, d := range ds {
		if d.Kind != KindLocal {
			continue
		}
		dst, _, err := s.OpenDestination(ctx, d.ID)
		if l, ok := dst.(*localDest); err == nil && ok {
			err = l.sweep(ctx, setLeftovers.Get(s.cfg, config.Instance))
		}
		if err != nil {
			s.log.Warn("unfinished uploads were not removed", "destination", d.Name, "err", err)
		}
	}
}

// Prune applies the resource's retention to its succeeded backups: records
// which rules keep each one (tiers) and deletes the rest. Pinned backups and
// backups an unfinished restore uses are never deleted. Base backups follow
// the continuous archive's own window (core/pitr).
func (s *Service) Prune(ctx context.Context, envID, resID string) error {
	err := s.pruneDumps(ctx, envID, resID)
	if s.pitr != nil {
		err = errors.Join(err, s.pitr.Prune(ctx, envID, resID))
	}
	return err
}

func (s *Service) pruneDumps(ctx context.Context, envID, resID string) error {
	var errs []error // one destination that fails does not hold up the others
	all, err := s.dumps(ctx, envID, resID, func(b *store.Backup) { errs = append(errs, s.Delete(ctx, b)) })
	if err != nil {
		return err
	}
	if len(all) > 0 {
		errs = append(errs, s.applyRetention(ctx, envID, resID, all))
	}
	return errors.Join(errs...)
}

// dumps are a resource's succeeded backups that retention decides on. half gets
// those whose deletion was cut short, also of a resource that is deleted.
func (s *Service) dumps(ctx context.Context, envID, resID string, half func(b *store.Backup)) ([]*store.Backup, error) {
	var all []*store.Backup
	for after := ""; ; {
		page, err := s.st.ListBackups(ctx, store.BackupFilter{EnvironmentID: envID, ResourceID: resID, States: prunedStates}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, b := range notBase(page.Items) {
			switch {
			case b.State == store.BackupSucceeded:
				all = append(all, b)
			case half != nil && removing(b):
				half(b)
			}
		}
		if page.Next == "" {
			return all, nil
		}
		after = page.Next
	}
}

// applyRetention writes down why each of a resource's succeeded dumps stays, and deletes the rest.
func (s *Service) applyRetention(ctx context.Context, envID, resID string, all []*store.Backup) error {
	env, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return ignoreNotFound(err) // deleted: its backups stay until deleted by hand
	}
	stored, err := s.st.GetBackupPolicy(ctx, envID, resID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if errors.Is(err, store.ErrNotFound) {
		stored = nil
	}
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return err
	}
	var r *domain.Resource
	if head.Document != nil {
		r = head.Document.Resources[resID]
	}
	if r == nil && stored == nil {
		return nil // resource deleted: its backups stay until deleted by hand
	}
	set, err := s.SureChain(ctx, env.ProjectID, envID, retentionKeys...)
	if err != nil {
		return err
	}
	ret, tz := retentionOf(s.cfg, set, stored)
	tiers, remove, err := s.sortOut(ctx, all, Retention(ret), tz)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range all {
		if slices.Contains(remove, b.ID) {
			_, err := s.Expire(ctx, b.ID, openRestoreStates)
			errs = append(errs, err)
			continue
		}
		t := tiers[b.ID]
		if t == nil {
			t = []string{}
		}
		if !slices.Equal(t, b.Tiers) { // nil and empty compare equal
			if _, err := s.change(ctx, b.ID, func(_ store.Tx, b *store.Backup) error { b.Tiers = t; return nil }); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	return errors.Join(errs...)
}

// sortOut decides which of a resource's succeeded dumps a retention keeps, and why.
func (s *Service) sortOut(ctx context.Context, all []*store.Backup, ret Retention, tz string) (tiers map[string][]string, remove []string, err error) {
	loc, err := Location(tz)
	if err != nil {
		loc = time.Local
	}
	ids := make([]string, len(all))
	for i, b := range all {
		ids[i] = b.ID
	}
	used, err := OpenRestores(ctx, s.st, ids, openRestoreStates)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	var items []RetentionItem
	for _, b := range all {
		at := b.CreatedAt
		if b.FinishedAt != nil {
			at = *b.FinishedAt
		}
		// One from the future was made while the clock was ahead. It stays, and
		// counts for nothing: every new backup would look older, and go at once.
		if !at.After(now) {
			items = append(items, RetentionItem{ID: b.ID, Time: at, Protected: b.Pinned || used[b.ID]})
		}
	}
	tiers, remove = ApplyRetention(ret, items, loc)
	return tiers, remove, nil
}
