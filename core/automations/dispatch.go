package automations

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks"
)

// followed reports the event kinds the dispatcher acts on (its wake-up filter).
func followed(kind string) bool {
	switch kind {
	case "coding.task.updated", "coding.task.deleted", "project.deleted", "environment.deleted":
		return true
	}
	return webhooks.IsMapped(kind)
}

// noTrigger are catalog types nothing can start on: this package's own
// notices, a question of its own runs, a test, what is said about something that
// is gone, a fork's request for approval, and trouble with Kild's own storage (no code of yours fixes it,
// and a fork's preview can cause it).
func noTrigger(typ string) bool {
	switch typ {
	case webhooks.TypeTest, "environment.deleted", "preview.removed", "preview.approval_needed", "analytics.problem", "inspector.problem", coding.EventNeedsOK:
		return true
	}
	return strings.HasPrefix(typ, "automation.")
}

// Events lists the types an automation can start on.
func Events() []webhooks.WebhookEventType {
	return slices.DeleteFunc(webhooks.Catalog(), func(t webhooks.WebhookEventType) bool { return noTrigger(t.Name) })
}

// DispatchOnce reads one batch of the event log after the cursor, acts on it
// and moves the cursor. A crash in between reads the batch again, which
// starts nothing twice (runID). It returns how many events it read.
func (s *Service) DispatchOnce(ctx context.Context) (int, error) {
	var c struct {
		Seq uint64 `json:"seq"`
	}
	cur, err := s.Store.GetRecord(ctx, kindCursor, "dispatch")
	if errors.Is(err, store.ErrNotFound) { // the first start begins at the head: history starts nothing
		head, err := s.Store.HeadSeq(ctx)
		if err != nil {
			return 0, err
		}
		return 0, s.putCursor(ctx, head)
	}
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(cur.Data, &c); err != nil {
		return 0, err
	}
	evs, err := s.Store.EventsAfter(ctx, c.Seq, nil, setBatch.Get(s.Config, config.Instance))
	if err != nil || len(evs) == 0 {
		return 0, err
	}
	byProject := map[string][]*record{} // read once per batch; every start reads its automation again under the lock
	for i, ev := range evs {
		err := s.handle(ctx, ev, byProject)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if s.stuck != ev.Seq {
			s.stuck, s.tries = ev.Seq, 0
		}
		if s.tries++; s.tries < setAttempts.Get(s.Config, config.Instance) { // read it again at the next look: what it did already is not done twice
			if i > 0 {
				err = errors.Join(err, s.putCursor(ctx, evs[i-1].Seq))
			}
			return 0, fmt.Errorf("event %d (%s): %w", ev.Seq, ev.Kind, err)
		}
		s.Logger.Error("automations: an event could not be handled and is left out", "seq", ev.Seq, "kind", ev.Kind, "tries", s.tries, "err", err)
	}
	return len(evs), s.putCursor(ctx, evs[len(evs)-1].Seq)
}

func (s *Service) putCursor(ctx context.Context, seq uint64) error {
	return s.Store.PutRecord(ctx, &store.Record{Kind: kindCursor, ID: "dispatch", Scope: "instance", Data: json.RawMessage(fmt.Sprintf(`{"seq":%d}`, seq))})
}

func (s *Service) handle(ctx context.Context, ev domain.Event, byProject map[string][]*record) error {
	switch ev.Kind {
	case "coding.task.updated":
		var t coding.CodingTask
		if json.Unmarshal(ev.Payload, &t) != nil || t.Automation == nil {
			return nil
		}
		return s.taskChanged(ctx, &t)
	case "coding.task.deleted":
		return s.taskDeleted(ctx, ev.SubjectID)
	case "project.deleted":
		return s.projectGone(ctx, ev.SubjectID)
	case "environment.deleted":
		return s.environmentGone(ctx, ev.SubjectID)
	}
	m := s.Map(ctx, ev)
	if m == nil || noTrigger(m.Type) {
		return nil
	}
	list, ok := byProject[m.ProjectID]
	if !ok {
		var err error
		if list, err = s.all(ctx, m.ProjectID); err != nil {
			return err
		}
		byProject[m.ProjectID] = list
	}
	var hits []start
	for _, a := range list {
		if t := a.matches(m); a.Enabled && t != nil {
			hits = append(hits, start{automation: a.ID, trigger: t.ID})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	pr, err := s.Store.GetProject(ctx, m.ProjectID)
	if errors.Is(err, store.ErrNotFound) { // deleted meanwhile
		return nil
	}
	if err != nil {
		return err
	}
	chain := s.chain(pr)
	if !Flag.On(s.Config, chain) {
		return nil
	}
	from, err := s.origin(ctx, m)
	if errors.Is(err, errForeign) {
		return nil
	}
	if err != nil {
		return err
	}
	quoted := ""
	var errs []error
	for _, h := range hits {
		h.key = fmt.Sprintf("event:%d", ev.Seq)
		h.at, h.parents, h.attachment = m.Time, from, quoted
		h.cause = AutomationCause{Type: TriggerEvent, Trigger: h.trigger, Event: m.Type, Title: m.Title, Link: m.Link, Seq: ev.Seq, At: m.Time}
		_, err := s.admit(ctx, h)
		if errors.Is(err, errUnquoted) { // reading its log is only worth it for a run
			if quoted, err = s.quoteEvent(ctx, chain, m); err != nil {
				return err
			}
			h.attachment = quoted
			_, err = s.admit(ctx, h)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) { // not found: deleted meanwhile
			errs = append(errs, fmt.Errorf("automation %s: %w", h.automation, err))
		}
	}
	return errors.Join(errs...)
}

// matches returns the event trigger of a that m sets off.
func (r *record) matches(m *webhooks.Mapped) *AutomationTrigger {
	for i, t := range r.Triggers {
		if t.Type != TriggerEvent || len(t.Environments) > 0 && !slices.Contains(t.Environments, m.EnvironmentID) {
			continue
		}
		if m.Fields[issues.FieldFrom] == issues.FromSDK && !t.SDKErrors { // anybody can send those
			continue
		}
		if slices.ContainsFunc(t.Events, func(p string) bool { return notify.Match(p, m.Type) }) {
			return &r.Triggers[i]
		}
	}
	return nil
}

// errForeign: the event comes from a fork's pull request, or from an
// environment that is gone (whether it was a fork's is then not known).
var errForeign = errors.New("the event is from outside the project's own branches")

// runMark finds a run's id where Kild wrote it: in the branch of its pull
// request, in the commit, or in anything a forge says about either.
var runMark = regexp.MustCompile(`(?:arun_|-)([0-9a-f]{24})\b`)

// origin is the runs whose pull requests an event came from, newest first.
func (s *Service) origin(ctx context.Context, m *webhooks.Mapped) ([]*AutomationRun, error) {
	branch, message, err := s.gitOf(ctx, m)
	if err != nil {
		return nil, err
	}
	texts := []string{branch, message}
	if m.EnvironmentID != "" {
		if _, err := s.Store.GetEnvironment(ctx, m.EnvironmentID); errors.Is(err, store.ErrNotFound) {
			return nil, errForeign
		} else if err != nil {
			return nil, err
		}
		pv, err := previews.Get(ctx, s.Store, m.EnvironmentID)
		switch {
		case err == nil && pv.Fork:
			return nil, errForeign
		case err == nil:
			texts = append(texts, pv.HeadRef)
		case !errors.Is(err, previews.ErrNotPreview):
			return nil, err
		}
	}
	return s.runsIn(ctx, m.ProjectID, texts...)
}

// runsIn finds the project's runs that texts name, newest first. A made-up id
// names none; a copied real one only makes a run less likely, never more.
func (s *Service) runsIn(ctx context.Context, projectID string, texts ...string) ([]*AutomationRun, error) {
	var found []*AutomationRun
	seen := map[string]bool{}
	for _, t := range texts {
		for _, m := range runMark.FindAllStringSubmatch(t, 20) {
			if seen[m[1]] {
				continue
			}
			seen[m[1]] = true
			run, err := s.loadRun(ctx, s.Store, "arun_"+m[1])
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if run.ProjectID == projectID {
				found = append(found, &run.AutomationRun)
			}
		}
	}
	slices.SortFunc(found, func(a, b *AutomationRun) int { return strings.Compare(b.ID, a.ID) })
	return found, nil
}

// start is one request to run an automation.
type start struct {
	automation, trigger string
	key                 string // what started it, unique per automation
	at                  time.Time
	cause               AutomationCause
	attachment          string
	parents             []*AutomationRun // the runs whose pull requests led here, newest first
}

// errUnquoted: the start becomes a run, and its event still has to be quoted.
var errUnquoted = errors.New("the event is not quoted yet")

// runID names the run that key starts at at: the same key is the same run, and
// ids sort by time. 24 hex digits: 12 of the time in ms, 12 of the hash.
func runID(automation, key string, at time.Time) string {
	h := sha256.Sum256([]byte(automation + "\x00" + key))
	return fmt.Sprintf("arun_%012x%x", at.UnixMilli(), h[:6])
}

// admit decides under the lock whether st becomes a run, waits, or is only
// counted. nil without an error: it did not become one.
func (s *Service) admit(ctx context.Context, st start) (*AutomationRun, error) {
	now := s.Now().UTC()
	manual := st.cause.Type == TriggerManual
	id := runID(st.automation, st.key, st.at)
	var out *runRecord
	launch, tooDeep := false, false
	var a *record
	s.mu.Lock()
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if a, err = s.load(ctx, tx, st.automation); err != nil {
			return err
		}
		if !manual && !a.Enabled {
			return nil
		}
		if run, err := s.loadRun(ctx, tx, id); err == nil {
			out = run // the same event again
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		pr, err := tx.GetProject(ctx, a.ProjectID)
		if err != nil {
			return err
		}
		chain := s.chain(pr)
		count := func(n *int) error {
			*n++
			a.Skipped.Last = &now
			return s.save(ctx, tx, a)
		}
		depth, parent := 0, ""
		if len(st.parents) > 0 {
			for _, p := range st.parents {
				if p.AutomationID == a.ID {
					return count(&a.Skipped.Own)
				}
				depth = max(depth, p.Depth+1)
			}
			parent = st.parents[0].ID
			if depth > SetMaxDepth.Get(s.Config, chain) {
				tooDeep = true
				return count(&a.Skipped.Depth)
			}
		}
		if a.used(now) >= a.budget() {
			if manual {
				return fmt.Errorf("%w: %s", store.ErrConflict, a.overBudget(now))
			}
			return count(&a.Skipped.Budget)
		}
		a.Admitted = slices.DeleteFunc(a.Admitted, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
		if !manual && len(a.Admitted) >= SetMaxPerHour.Get(s.Config, chain) {
			return count(&a.Skipped.Hourly)
		}
		run := &runRecord{Attachment: st.attachment, AutomationRun: AutomationRun{ID: id, AutomationID: a.ID, Name: a.Name, ProjectID: a.ProjectID, EnvironmentID: a.EnvironmentID,
			State: StateRunning, Message: "Starting.", Cause: st.cause, RunAs: a.RunAs, Attempt: 1, Depth: depth, Parent: parent, CreatedAt: now}}
		switch {
		case a.ActiveRun == "":
			a.ActiveRun, run.StartedAt, launch = id, &now, true
		case a.WaitingRun == "":
			a.WaitingRun, run.State, run.Message = id, StateWaiting, "Waiting for the run before it to finish."
		case manual:
			return fmt.Errorf("%w: one run is going and one waits; an automation does one at a time. Cancel one, or try again when the first is done", store.ErrConflict)
		case st.cause.Type == TriggerSchedule: // the newest time wins over an older one that still waits
			old, err := s.loadRun(ctx, tx, a.WaitingRun)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if old != nil && old.Cause.Type != TriggerSchedule {
				return count(&a.Skipped.Busy)
			}
			if old != nil {
				old.State, old.Message, old.FinishedAt = StateSkipped, "Still waiting when the next scheduled time came, so that one takes its place.", &now
				a.Recent = slices.DeleteFunc(a.Recent, func(d AutomationDot) bool { return d.ID == old.ID })
				if err := s.saveRun(ctx, tx, a, old); err != nil {
					return err
				}
			}
			a.WaitingRun, run.State, run.Message = id, StateWaiting, "Waiting for the run before it to finish."
		default:
			return count(&a.Skipped.Busy)
		}
		if st.cause.Type == TriggerEvent && st.attachment == "" {
			return errUnquoted
		}
		a.Admitted = append(a.Admitted, now)
		a.thisMonth(now).Runs++
		if err := s.saveRun(ctx, tx, a, run); err != nil {
			return err
		}
		out = run
		return s.save(ctx, tx, a)
	})
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if tooDeep {
		s.tell(ctx, a, EventStopped, "Automations set each other off: \""+a.Name+"\" did not start",
			"The pull requests of your automations kept starting other automations. The chain reached automations.max_depth, so \""+a.Name+
				"\" did not run. Change a trigger so they no longer follow from one another, or raise the setting in Settings → Automations.", "depth:"+st.parents[0].ID, nil)
	}
	if launch {
		s.launch(id)
	}
	if out == nil {
		return nil, nil
	}
	return &out.AutomationRun, nil
}

// tell sends a notice about a.
func (s *Service) tell(ctx context.Context, a *record, event, title, body, dedup string, users []string) {
	if s.Notify == nil {
		return
	}
	n := notify.Notification{Event: event, Title: title, Body: body, ProjectID: a.ProjectID, EnvironmentID: a.EnvironmentID, UserIDs: users,
		Link: "/p/" + a.ProjectID + "/automations?automation=" + a.ID, DedupKey: "automation:" + a.ID + ":" + dedup, Fields: map[string]string{"Automation": a.Name}}
	for _, t := range notify.Events() {
		if t.Name == event {
			n.Severity = t.Severity
		}
	}
	if err := s.Notify.Send(context.WithoutCancel(ctx), n); err != nil {
		s.Logger.Warn("automations: a notice was not sent", "automation", a.ID, "event", event, "err", err)
	}
}

// projectGone deletes a deleted project's automations and their runs, and stops what still runs.
func (s *Service) projectGone(ctx context.Context, projectID string) error {
	list, err := s.all(ctx, projectID)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		errs = append(errs, s.remove(ctx, a.ID))
	}
	return errors.Join(errs...)
}

// environmentGone pauses the automations that worked in a deleted environment, and stops their runs in it.
func (s *Service) environmentGone(ctx context.Context, envID string) error {
	list, err := s.all(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		if a.EnvironmentID == envID && a.Enabled {
			errs = append(errs, s.pause(ctx, a.ID, "The environment it works in was deleted. Choose another one, then turn it on again."))
		}
		for _, id := range a.open() {
			run, err := s.loadRun(ctx, s.Store, id)
			if err != nil || run.EnvironmentID != envID || over(run.State) {
				continue
			}
			if run.TaskID != "" {
				if _, err := s.Tasks.Cancel(ctx, run.TaskID); err != nil && !errors.Is(err, store.ErrNotFound) {
					s.Logger.Warn("automations: stopping the task of a deleted environment", "task", run.TaskID, "err", err)
				}
			}
			errs = append(errs, s.end(ctx, id, StateCancelled, "The environment it worked in was deleted."))
		}
	}
	return errors.Join(errs...)
}
