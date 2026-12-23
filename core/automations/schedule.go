package automations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// parseSchedule reads a trigger's cron expression in its time zone.
func parseSchedule(t AutomationTrigger) (cron.Schedule, error) {
	expr := strings.TrimSpace(t.Schedule)
	if expr == "" || strings.Contains(expr, "TZ=") {
		return nil, invalid("schedule %q: give five cron fields, e.g. \"0 9 * * 1\" for Mondays at 9:00, or @daily; the time zone goes in timezone", t.Schedule)
	}
	zone := firstNonEmpty(t.Timezone, "UTC")
	if _, err := time.LoadLocation(zone); err != nil || zone == "Local" {
		return nil, invalid("timezone %q is not known: use an IANA name, e.g. Europe/Rome or America/New_York", t.Timezone)
	}
	sc, err := cronParser.Parse("CRON_TZ=" + zone + " " + expr)
	if err != nil {
		return nil, invalid("schedule %q is not valid (%v): use five fields (minute hour day month weekday), e.g. \"0 9 * * 1\" for Mondays at 9:00, or @daily", t.Schedule, err)
	}
	if sc.Next(time.Now()).IsZero() {
		return nil, invalid("schedule %q never comes: there is no such day", t.Schedule)
	}
	return sc, nil
}

func nextRun(t AutomationTrigger, after time.Time) (time.Time, error) {
	if t.Type != TriggerSchedule {
		return time.Time{}, fmt.Errorf("trigger %s has no schedule", t.ID)
	}
	sc, err := parseSchedule(t)
	if err != nil {
		return time.Time{}, err
	}
	return sc.Next(after).UTC(), nil
}

// Tick starts what the schedules say is due and returns the next due time
// (zero: none). A time that passed while Kild was off starts one run when it
// is no older than automations.schedule.catch_up, however many passed.
func (s *Service) Tick(ctx context.Context) time.Time {
	var next time.Time
	list, err := s.all(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.Logger.Warn("automations: reading the schedules", "err", err)
		}
		return next
	}
	now := s.Now().UTC()
	grace := SetCatchUp.Get(s.Config, config.Instance)
	for _, a := range list {
		if !a.Enabled {
			continue
		}
		for _, t := range a.Triggers {
			if t.Type != TriggerSchedule {
				continue
			}
			sc, err := parseSchedule(t)
			if err != nil {
				s.Logger.Warn("automations: a schedule is not readable", "automation", a.ID, "err", err)
				continue
			}
			last := a.Cron[t.ID]
			if last.IsZero() {
				last = a.UpdatedAt
			}
			if last.After(now) { // the clock was ahead and was put right: without this nothing is due until it is there again
				if err := s.dealtWith(ctx, a.ID, t.ID, now, false); err != nil {
					s.Logger.Warn("automations: a schedule was not moved back", "automation", a.ID, "err", err)
				}
				last = now
			}
			if due := sc.Next(last); due.After(now) {
				if next.IsZero() || due.Before(next) {
					next = due
				}
				continue
			}
			// Only the newest due time counts; look back no further than the grace
			// (a minute more, for a tick that comes a moment late when it is 0).
			due := time.Time{}
			for d := sc.Next(maxTime(last, now.Add(-grace-time.Minute))); !d.IsZero() && !d.After(now); d = sc.Next(d) {
				due = d
			}
			// Started first, then moved on: a stop in between finds it due again, and the same time is the same run.
			on, err := s.on(ctx, a)
			if err != nil {
				s.Logger.Warn("automations: a scheduled run could not be started; trying again", "automation", a.ID, "err", err)
				continue
			}
			if !due.IsZero() && on {
				due = due.UTC()
				if _, err := s.admit(ctx, start{automation: a.ID, trigger: t.ID, key: "cron:" + t.ID + ":" + due.Format(time.RFC3339), at: due,
					cause: AutomationCause{Type: TriggerSchedule, Trigger: t.ID, Title: t.Schedule, At: due}}); err != nil {
					s.Logger.Warn("automations: a scheduled run could not be started; trying again", "automation", a.ID, "err", err)
					continue
				}
			}
			if err := s.dealtWith(ctx, a.ID, t.ID, now, due.IsZero()); err != nil {
				s.Logger.Warn("automations: a schedule was not moved on", "automation", a.ID, "err", err)
				continue
			}
			if n := sc.Next(now); next.IsZero() || n.Before(next) {
				next = n
			}
		}
	}
	return next
}

// on reports whether automations are on in a's project; one that is gone has none.
func (s *Service) on(ctx context.Context, a *record) (bool, error) {
	pr, err := s.Store.GetProject(ctx, a.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil && Flag.On(s.Config, s.chain(pr)), err
}

// dealtWith records that a schedule's times up to now were looked at.
func (s *Service) dealtWith(ctx context.Context, id, trigger string, now time.Time, late bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Store.Tx(ctx, func(tx store.Tx) error {
		a, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if a.Cron == nil {
			a.Cron = map[string]time.Time{}
		}
		a.Cron[trigger] = now
		if late {
			a.Skipped.Late++
			a.Skipped.Last = &now
		}
		return s.save(ctx, tx, a)
	})
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
