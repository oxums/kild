package envs

import (
	"fmt"
	"time"
)

// Environment lifetimes (docs/17 "Environment lifetimes"): an environment
// expires after a fixed number of days, or after days without activity, and
// then sleeps or is deleted (optionally after a final backup).
//
// Designs followed:
//   - Heroku review apps: "destroy stale review apps automatically", stale =
//     the pull request not updated for N days (1-30), set per pipeline
//     (devcenter.heroku.com/changelog-items/1305).
//   - Render preview environments: previews.expireAfterDays, the clock reset
//     by every push (render.com/docs/preview-environments).
//   - GitHub's warning before a token expires and Vercel/Railway trial
//     notices: one warning ahead of time, with the action to keep it.
//   - Protected environments cannot expire (the spec, and the same reason
//     GitHub refuses to auto-delete protected branches).

// RecordLifetime is the store record kind holding one environment's lifetime (ID = environment id).
const RecordLifetime = "envs.lifetime"

// Lifetime modes and actions.
const (
	LifetimeFixed = "fixed" // expires at ExpiresAt
	LifetimeIdle  = "idle"  // expires after Days without deploys, traffic or an extension

	ExpireSleep  = "sleep"
	ExpireDelete = "delete"
)

// Lifetime states.
const (
	LifeActive    = ""           // counting down
	LifeExpired   = "expired"    // the action ran (sleep); extend to start again
	LifeBackingUp = "backing_up" // delete: waiting for the final backups
	LifeDeleting  = "deleting"   // delete: services torn down, the environment goes after the grace period
	LifeBlocked   = "blocked"    // delete stopped (a final backup failed); Note says why
)

// Lifetime is an environment's lifetime and where its expiry stands.
type Lifetime struct {
	EnvironmentID string     `json:"environmentId"`
	ProjectID     string     `json:"projectId"`
	Mode          string     `json:"mode" enum:"fixed,idle" doc:"fixed: expires at expiresAt. idle: expires after days without deploys, service-to-service traffic or an extension."`
	Days          int        `json:"days" minimum:"1" maximum:"3650"`
	Action        string     `json:"action" enum:"sleep,delete" doc:"What happens on expiry. sleep keeps everything and can be undone; delete removes the environment."`
	FinalBackup   bool       `json:"finalBackup" doc:"delete: back up every database and backed-up volume first; a failed backup stops the deletion."`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty" doc:"fixed: when it expires. idle: the last computed deadline."`
	ExtendedAt    *time.Time `json:"extendedAt,omitempty" doc:"idle: an extension counts as activity."`
	WarnedAt      *time.Time `json:"warnedAt,omitempty" readOnly:"true"`
	ExpiredAt     *time.Time `json:"expiredAt,omitempty" readOnly:"true" doc:"When it expired (the action started)."`
	// Off keeps an environment that would get the project's PR environment default from ever expiring.
	Off     bool     `json:"off,omitempty" doc:"Never expires, even as a PR environment with a project default."`
	State   string   `json:"state" enum:",expired,backing_up,deleting,blocked" readOnly:"true"`
	Backups []string `json:"backups,omitempty" readOnly:"true" doc:"delete: the final backups."`
	Note    string   `json:"note,omitempty" readOnly:"true" doc:"The last thing that happened, in one sentence."`
	// Default marks a lifetime that comes from the project's PR environment default rather than one set here.
	Default bool   `json:"default,omitempty" readOnly:"true"`
	SetBy   string `json:"setBy,omitempty" readOnly:"true"`
}

// Validate checks a lifetime as set by a person.
func (l *Lifetime) Validate() error {
	if l.Off {
		return nil
	}
	if l.Mode != LifetimeFixed && l.Mode != LifetimeIdle {
		return fmt.Errorf("mode must be fixed (delete after N days) or idle (after N days without activity)")
	}
	if l.Days < 1 {
		return fmt.Errorf("days must be at least 1")
	}
	if l.Action != ExpireSleep && l.Action != ExpireDelete {
		return fmt.Errorf("action must be sleep (keeps everything) or delete")
	}
	return nil
}

// Deadline is when the lifetime runs out, given the newest activity
// (deploys, traffic) for idle lifetimes.
func (l *Lifetime) Deadline(lastActivity time.Time) time.Time {
	day := 24 * time.Hour
	if l.Mode == LifetimeFixed {
		if l.ExpiresAt != nil {
			return *l.ExpiresAt
		}
		return lastActivity.Add(time.Duration(l.Days) * day)
	}
	from := lastActivity
	if l.ExtendedAt != nil && l.ExtendedAt.After(from) {
		from = *l.ExtendedAt
	}
	return from.Add(time.Duration(l.Days) * day)
}

// Step is what the lifetime reconciler should do now.
type Step int

const (
	StepNone Step = iota
	StepWarn
	StepExpire
)

// Due decides the next step at now: expire past the deadline, warn once
// within warnBefore of it.
func (l *Lifetime) Due(deadline, now time.Time, warnBefore time.Duration) Step {
	if l.State != LifeActive || l.Off {
		return StepNone
	}
	if !now.Before(deadline) {
		return StepExpire
	}
	if now.After(deadline.Add(-warnBefore)) && (l.WarnedAt == nil || l.WarnedAt.Before(deadline.Add(-warnBefore))) {
		return StepWarn
	}
	return StepNone
}

// Extend pushes the deadline by days from now (or from the current deadline
// if that is later) and starts counting again.
func (l *Lifetime) Extend(days int, now, deadline time.Time) {
	from := now
	if deadline.After(now) {
		from = deadline
	}
	if l.Mode == LifetimeFixed {
		t := from.Add(time.Duration(days) * 24 * time.Hour)
		l.ExpiresAt = &t
	} else {
		// idle: the deadline is activity + Days; move the activity mark so it lands days later.
		t := from.Add(time.Duration(days-l.Days) * 24 * time.Hour)
		l.ExtendedAt = &t
	}
	l.WarnedAt, l.ExpiredAt, l.State, l.Backups, l.Off = nil, nil, LifeActive, nil, false
}
