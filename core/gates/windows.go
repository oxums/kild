package gates

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/deploy"
)

// Window kinds (Argo CD sync windows).
const (
	WindowDeny  = "deny"  // a freeze: no deploys while it is open
	WindowAllow = "allow" // a deploy window: with any, deploys happen only inside one
)

// Window is a freeze (deny) or a deploy window (allow): either recurring
// (a cron schedule for its start, open for Minutes, in TimeZone) or one-off
// (From to Until).
type Window struct {
	ID       string     `json:"id,omitempty" doc:"Stable id; filled in when empty."`
	Name     string     `json:"name" maxLength:"120" doc:"Shown in the waiting reason, e.g. Weekend freeze."`
	Kind     string     `json:"kind" enum:"deny,allow"`
	Schedule string     `json:"schedule,omitempty" doc:"Recurring: when it opens, five cron fields (minute hour day month weekday), e.g. \"0 16 * * 5\" for Fridays at 16:00."`
	Minutes  int        `json:"minutes,omitempty" minimum:"0" maximum:"527040" doc:"Recurring: how long it stays open, e.g. 3840 for Friday 16:00 to Monday 08:00."`
	From     *time.Time `json:"from,omitempty" doc:"One-off: opens at this time."`
	Until    *time.Time `json:"until,omitempty" doc:"One-off: closes at this time."`
	TimeZone string     `json:"timeZone,omitempty" doc:"IANA name such as Europe/Rome; empty: UTC."`
	Exempt   []string   `json:"exempt,omitempty" doc:"Triggers it does not hold back, e.g. rollback during a freeze (Argo CD's manualSync)."`
	Disabled bool       `json:"disabled,omitempty"`
	// Workspace marks a window that comes from the workspace's policy (read only here).
	Workspace bool `json:"workspace,omitempty" readOnly:"true"`
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func location(tz string) (*time.Location, error) {
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("time zone %q is unknown: use an IANA name such as Europe/Rome, America/New_York or UTC", tz)
	}
	return loc, nil
}

// Validate says what is wrong with a window and how to fix it.
func (w *Window) Validate() error {
	name := w.Name
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("a window needs a name (it is shown to people whose deploys wait)")
	}
	if w.Kind != WindowDeny && w.Kind != WindowAllow {
		return fmt.Errorf("window %q: kind must be deny (a freeze) or allow (a deploy window)", name)
	}
	if _, err := location(w.TimeZone); err != nil {
		return fmt.Errorf("window %q: %v", name, err)
	}
	for _, t := range w.Exempt {
		if !slices.Contains(deploy.Triggers, t) {
			return fmt.Errorf("window %q: exempt trigger %q is not one of %s", name, t, strings.Join(deploy.Triggers, ", "))
		}
	}
	switch {
	case w.Schedule != "" && (w.From != nil || w.Until != nil):
		return fmt.Errorf("window %q: set either a schedule and minutes (recurring) or from and until (one-off), not both", name)
	case w.Schedule != "":
		if _, err := cronParser.Parse(w.Schedule); err != nil {
			return fmt.Errorf("window %q: the schedule %q is not valid (%v). Use five fields (minute hour day month weekday), e.g. \"0 16 * * 5\" for Fridays at 16:00", name, w.Schedule, err)
		}
		if w.Minutes <= 0 {
			return fmt.Errorf("window %q: a recurring window needs minutes > 0 (how long it stays open)", name)
		}
	case w.From != nil && w.Until != nil:
		if !w.Until.After(*w.From) {
			return fmt.Errorf("window %q: until must be after from", name)
		}
	default:
		return fmt.Errorf("window %q: set a schedule and minutes (recurring) or from and until (one-off)", name)
	}
	return nil
}

// applies reports whether the window holds back deployments started by trigger.
func (w *Window) applies(trigger string) bool {
	return !w.Disabled && !slices.Contains(w.Exempt, trigger)
}

// Open reports whether the window is open at now and, if so, when it closes.
func (w *Window) Open(now time.Time) (bool, time.Time) {
	if w.From != nil && w.Until != nil {
		return !now.Before(*w.From) && now.Before(*w.Until), *w.Until
	}
	sc, err := cronParser.Parse(w.Schedule)
	loc, lerr := location(w.TimeZone)
	if err != nil || lerr != nil || w.Minutes <= 0 {
		return false, time.Time{}
	}
	d := time.Duration(w.Minutes) * time.Minute
	// The first start after now-d is the only one that can cover now.
	start := sc.Next(now.Add(-d).In(loc))
	if start.After(now) {
		return false, time.Time{}
	}
	return true, start.Add(d).UTC()
}

// NextOpen is when the window next opens after now (zero: never again).
func (w *Window) NextOpen(now time.Time) time.Time {
	if w.From != nil {
		if w.From.After(now) {
			return *w.From
		}
		return time.Time{}
	}
	sc, err := cronParser.Parse(w.Schedule)
	loc, lerr := location(w.TimeZone)
	if err != nil || lerr != nil {
		return time.Time{}
	}
	return sc.Next(now.In(loc)).UTC()
}

// WindowState is what windows say about a trigger at a moment.
type WindowState struct {
	Blocked bool      `json:"blocked"`
	Reason  string    `json:"reason,omitempty"`
	Until   time.Time `json:"until,omitzero" doc:"When deploys may go again (a freeze ends, a deploy window opens)."`
	Window  string    `json:"window,omitempty" doc:"The window holding deploys back."`
}

// Evaluate applies windows to a deployment started by trigger at now. A
// freeze wins over a deploy window (Argo CD's rule).
func Evaluate(ws []Window, trigger string, now time.Time) WindowState {
	var st WindowState
	for i := range ws {
		w := &ws[i]
		if w.Kind != WindowDeny || !w.applies(trigger) {
			continue
		}
		if open, end := w.Open(now); open && end.After(st.Until) {
			st = WindowState{Blocked: true, Until: end, Window: w.Name,
				Reason: fmt.Sprintf("The freeze “%s” holds deploys until %s", w.Name, when(end, w.TimeZone))}
		}
	}
	if st.Blocked {
		return st
	}
	var allows []*Window
	for i := range ws {
		if w := &ws[i]; w.Kind == WindowAllow && w.applies(trigger) {
			if open, _ := w.Open(now); open {
				return WindowState{}
			}
			allows = append(allows, w)
		}
	}
	for _, w := range allows {
		if next := w.NextOpen(now); !next.IsZero() && (st.Until.IsZero() || next.Before(st.Until)) {
			st = WindowState{Blocked: true, Until: next, Window: w.Name,
				Reason: fmt.Sprintf("Deploys happen only inside the window “%s”, which opens %s", w.Name, when(next, w.TimeZone))}
		}
	}
	if len(allows) > 0 && !st.Blocked {
		st = WindowState{Blocked: true, Window: allows[0].Name,
			Reason: fmt.Sprintf("Deploys happen only inside the window “%s”, which never opens again; edit the environment's deploy windows", allows[0].Name)}
	}
	return st
}

// when formats t in the window's zone, e.g. "Mon 8 Dec 08:00 (Europe/Rome)".
func when(t time.Time, tz string) string {
	loc, err := location(tz)
	if err != nil {
		loc = time.UTC
	}
	return t.In(loc).Format("Mon 2 Jan 15:04") + " (" + loc.String() + ")"
}
