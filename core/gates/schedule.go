package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// Scheduled changesets (docs/17 "Scheduled deploys"): a staged draft gets an
// applyAt time; a durable job applies it then, as its author, after checking
// again that it may (rights, approval collected beforehand, conflicts).

// What to do when the environment changed between scheduling and applying.
const (
	ConflictRebase = "rebase" // apply on top (refused only when the same settings changed)
	ConflictFail   = "fail"   // do not apply; tell the author
)

// Schedule states.
const (
	ScheduleWaiting   = "scheduled"
	ScheduleApplied   = "applied"
	ScheduleFailed    = "failed"
	ScheduleCancelled = "cancelled"
)

// Schedule is one scheduled changeset.
type Schedule struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environmentId"`
	ProjectID     string    `json:"projectId"`
	ChangesetID   string    `json:"changesetId"`
	AuthorID      string    `json:"authorId"`
	ApplyAt       time.Time `json:"applyAt"`
	TimeZone      string    `json:"timeZone,omitempty" doc:"The zone it was scheduled in, for showing it back."`
	OnConflict    string    `json:"onConflict,omitempty" enum:"rebase,fail," doc:"Empty: the environment's policy, else gates.schedule.on_conflict."`
	Deploy        bool      `json:"deploy" doc:"Deploy the changed resources once applied."`
	Message       string    `json:"message,omitempty"`
	Changes       int       `json:"changes"`
	BaseRevision  int64     `json:"baseRevision" doc:"The head revision when it was scheduled."`
	State         string    `json:"state" enum:"scheduled,applied,failed,cancelled"`
	Note          string    `json:"note,omitempty" doc:"Why it failed, or what applying did."`
	Revision      int64     `json:"revision,omitempty" doc:"The revision applying it created."`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

func saveSchedule(ctx context.Context, tx store.Tx, s *Schedule) error {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if s.ID == "" {
		s.ID = domain.NewID("sch")
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindSchedule, ID: s.ID, Scope: "environment", ScopeID: s.EnvironmentID, Data: raw, CreatedAt: s.CreatedAt}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(s.EnvironmentID), "schedule.updated", s.ID, s))
}

// GetSchedule reads one schedule.
func GetSchedule(ctx context.Context, ops store.Ops, id string) (*Schedule, error) {
	rec, err := ops.GetRecord(ctx, KindSchedule, id)
	if err != nil {
		return nil, err
	}
	var s Schedule
	return &s, json.Unmarshal(rec.Data, &s)
}

// ListSchedules returns an environment's schedules, newest first (one query per 500).
func ListSchedules(ctx context.Context, ops store.Ops, envID string) ([]*Schedule, error) {
	out := []*Schedule{}
	p := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: KindSchedule, Scope: "environment", ScopeIDs: []string{envID}, Newest: true}, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var s Schedule
			if err := json.Unmarshal(rec.Data, &s); err != nil {
				return nil, err
			}
			out = append(out, &s)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// ScheduleFor returns the pending schedule of a changeset, or nil.
func ScheduleFor(ctx context.Context, ops store.Ops, envID, changesetID string) (*Schedule, error) {
	list, err := ListSchedules(ctx, ops, envID)
	if err != nil {
		return nil, err
	}
	for _, s := range list {
		if s.ChangesetID == changesetID && s.State == ScheduleWaiting {
			return s, nil
		}
	}
	return nil, nil
}

// ScheduleInput is what a person asks for.
type ScheduleInput struct {
	ApplyAt    time.Time `json:"applyAt" doc:"When to apply, RFC 3339 with an offset, e.g. 2026-12-19T22:00:00+01:00."`
	TimeZone   string    `json:"timeZone,omitempty" doc:"IANA zone it was picked in (shown back); empty: UTC."`
	OnConflict string    `json:"onConflict,omitempty" enum:"rebase,fail," doc:"Empty: the environment's policy, else gates.schedule.on_conflict."`
	Deploy     bool      `json:"deploy,omitempty" doc:"Deploy the changed resources once applied."`
	Message    string    `json:"message,omitempty" maxLength:"2000"`
}

// Put schedules (or reschedules) a draft of e for in.ApplyAt.
func (g *Gates) Put(ctx context.Context, tx store.Tx, e *domain.Environment, cs *domain.Changeset, authorID string, in ScheduleInput) (*Schedule, error) {
	now := time.Now()
	ahead := SetScheduleMaxAhead.Get(g.o.Config, config.Instance)
	switch {
	case !in.ApplyAt.After(now):
		return nil, problem(http.StatusUnprocessableEntity, "in_the_past", "Pick a time in the future",
			fmt.Sprintf("%s has already passed. To apply now, use Review › Apply.", in.ApplyAt.Format(time.RFC3339)))
	case in.ApplyAt.Sub(now) > ahead:
		return nil, problem(http.StatusUnprocessableEntity, "too_far", "That is too far ahead",
			fmt.Sprintf("Changes can be scheduled up to %s ahead (gates.schedule.max_ahead).", ahead.Round(time.Hour)))
	case in.OnConflict != "" && in.OnConflict != ConflictRebase && in.OnConflict != ConflictFail:
		return nil, problem(http.StatusUnprocessableEntity, "bad_conflict", "Unknown conflict rule", "onConflict is rebase or fail.")
	}
	if _, err := location(in.TimeZone); err != nil {
		return nil, problem(http.StatusUnprocessableEntity, "bad_zone", "Unknown time zone", err.Error())
	}
	s, err := ScheduleFor(ctx, tx, e.ID, cs.ID)
	if err != nil {
		return nil, err
	}
	head, err := tx.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	if s == nil {
		s = &Schedule{EnvironmentID: e.ID, ProjectID: e.ProjectID, ChangesetID: cs.ID, AuthorID: authorID, State: ScheduleWaiting}
	}
	s.ApplyAt, s.TimeZone, s.OnConflict, s.Deploy = in.ApplyAt.UTC(), in.TimeZone, in.OnConflict, in.Deploy
	s.Message, s.Changes, s.BaseRevision = strings.TrimSpace(in.Message), len(cs.Patches), head.Number
	if err := saveSchedule(ctx, tx, s); err != nil {
		return nil, err
	}
	if _, err := jobs.Enqueue(ctx, tx, g.o.Config, JobApply, applyArgs{ScheduleID: s.ID, At: s.ApplyAt.Unix()},
		jobs.UniqueKey("gates.apply:"+s.ID+":"+strconv.FormatInt(s.ApplyAt.Unix(), 10)), jobs.At(s.ApplyAt)); err != nil {
		return nil, err
	}
	return s, tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "changes.scheduled", EnvironmentID: e.ID,
		Text: fmt.Sprintf("Scheduled %d change(s) to %s for %s", s.Changes, e.Name, when(s.ApplyAt, s.TimeZone)), Message: s.Message}))
}

// Cancel cancels a pending schedule; the draft stays.
func (g *Gates) Cancel(ctx context.Context, tx store.Tx, s *Schedule, by string) error {
	if s.State != ScheduleWaiting {
		return problem(http.StatusConflict, "not_scheduled", "Not scheduled any more", fmt.Sprintf("It is %s.", s.State))
	}
	s.State, s.Note = ScheduleCancelled, "Cancelled"
	if err := saveSchedule(ctx, tx, s); err != nil {
		return err
	}
	return tx.Emit(activity.Event(ctx, s.ProjectID, activity.Entry{Kind: "changes.schedule_cancelled", EnvironmentID: s.EnvironmentID,
		Text: fmt.Sprintf("Cancelled the %d change(s) scheduled for %s", s.Changes, when(s.ApplyAt, s.TimeZone))}))
}

type applyArgs struct {
	ScheduleID string `json:"scheduleId"`
	At         int64  `json:"at"` // ApplyAt it was enqueued for: a rescheduled job is stale
}

// applyJob applies a schedule at its time.
func (g *Gates) applyJob(ctx context.Context, job *domain.Job) error {
	var a applyArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	s, err := GetSchedule(ctx, g.o.Store, a.ScheduleID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.State != ScheduleWaiting || s.ApplyAt.Unix() != a.At {
		return nil // cancelled, done, or rescheduled (another job has the new time)
	}
	e, err := g.o.Store.GetEnvironment(ctx, s.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	chain := chainOf(e, proj.WorkspaceID)
	if late := time.Since(s.ApplyAt); late > SetScheduleLate.Get(g.o.Config, chain) {
		return g.finish(ctx, s, e, ScheduleFailed, 0, fmt.Sprintf("Kild was not running at %s and came back %s later, past the late-start grace (gates.schedule.late_grace), so nothing was applied. Schedule it again.",
			when(s.ApplyAt, s.TimeZone), late.Round(time.Minute)))
	}
	cs, err := g.o.Store.GetChangeset(ctx, s.ChangesetID)
	if errors.Is(err, store.ErrNotFound) || err == nil && cs.State != domain.ChangesetDraft {
		return g.finish(ctx, s, e, ScheduleFailed, 0, "The draft was discarded or applied before its time, so there was nothing left to apply.")
	}
	if err != nil {
		return err
	}
	rule := s.OnConflict
	if rule == "" {
		pol, err := GetPolicy(ctx, g.o.Store, e.ID)
		if err != nil {
			return err
		}
		rule = pol.OnConflict
	}
	if rule == "" {
		rule = SetScheduleConflict.Get(g.o.Config, chain)
	}
	head, err := g.o.Store.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return err
	}
	if rule == ConflictFail && head.Number != cs.BaseRevision {
		return g.finish(ctx, s, e, ScheduleFailed, 0, fmt.Sprintf("“%s” changed since these changes were staged (revision %d is now %d) and this schedule says fail on changes, so nothing was applied. "+
			"Review the draft against the new revision and schedule it again, or choose rebase.", e.Name, cs.BaseRevision, head.Number))
	}
	rev, err := g.o.Apply(ctx, s)
	var pb interface {
		Problem() (int, string, string, string)
	}
	var ce *domain.ConflictError
	switch {
	case err == nil:
		return g.finish(ctx, s, e, ScheduleApplied, rev, fmt.Sprintf("Applied as revision %d", rev))
	case errors.As(err, &ce):
		return g.finish(ctx, s, e, ScheduleFailed, 0, fmt.Sprintf("The changes conflict with revision %d in %d place(s), so nothing was applied. Open the draft, resolve the conflicts and schedule it again.", ce.Head, len(ce.Conflicts)))
	case errors.As(err, &pb):
		_, _, title, detail := pb.Problem()
		return g.finish(ctx, s, e, ScheduleFailed, 0, title+": "+detail)
	case errors.Is(err, store.ErrInvalid), errors.Is(err, store.ErrNotFound), errors.Is(err, authz.ErrForbidden):
		return g.finish(ctx, s, e, ScheduleFailed, 0, "Nothing was applied: "+err.Error())
	}
	return err // transient: the job retries
}

func (g *Gates) finish(ctx context.Context, s *Schedule, e *domain.Environment, state string, rev int64, note string) error {
	s.State, s.Note, s.Revision = state, note, rev
	if err := g.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := saveSchedule(ctx, tx, s); err != nil {
			return err
		}
		if state == ScheduleApplied {
			return nil // applying wrote its own activity entry
		}
		return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "changes.schedule_failed", EnvironmentID: e.ID,
			Text: fmt.Sprintf("Scheduled changes to %s were not applied", e.Name), Message: note}))
	}); err != nil {
		return err
	}
	n := notify.Notification{Event: "schedule.applied", Severity: notify.Info, ProjectID: e.ProjectID, EnvironmentID: e.ID, UserIDs: []string{s.AuthorID},
		Link: "/p/" + e.ProjectID + "/e/" + e.ID, DedupKey: "schedule:" + s.ID + ":" + state,
		Title: fmt.Sprintf("Your %d scheduled change(s) to %s were applied (revision %d)", s.Changes, e.Name, rev)}
	if state == ScheduleFailed {
		n.Event, n.Severity, n.Body = "schedule.failed", notify.Warning, note
		n.Title = fmt.Sprintf("Your %d scheduled change(s) to %s were not applied", s.Changes, e.Name)
	}
	g.send(ctx, n)
	return nil
}
