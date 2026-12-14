package envs

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Sleep schedules (docs/17 "Sleep schedules"): whole environments sleep and
// wake on a schedule.
//
// Designs followed:
//   - kube-downscaler / GoKubeDownscaler "uptime" windows
//     ("Mon-Fri 08:00-20:00 Europe/Berlin", github.com/hjacobs/kube-downscaler,
//     caas-team.github.io/GoKubeDownscaler/docs/downscaler/types/timespans):
//     the schedule lists when the environment is awake, in one IANA time zone,
//     and is evaluated level-triggered on every tick, so a missed tick or a
//     restart never leaves it in the wrong state. Unlike py-kube-downscaler,
//     a window may cross midnight (22:00-06:00).
//   - Wall-clock times in the zone (time.In), so 08:00 stays 08:00 across a
//     DST change; a wall time that a spring-forward skips simply never
//     matches, and the window starts at the first minute that exists.
//   - Okteto's sleep mode and Kild's own serverless sleep: a sleeping service
//     keeps its volumes and can be woken by a request (per service, opt in),
//     and "Wake now for N hours" overrides the schedule once.

// RecordSleep is the store record kind holding one environment's schedule (ID = environment id).
const RecordSleep = "envs.sleep"

// Weekdays are the day names a window uses, Sunday first (time.Weekday order).
var Weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// Window is one awake period: on the listed days the environment wakes at
// Wake and sleeps at Sleep (local time in the schedule's zone). Sleep before
// Wake crosses midnight; Wake equal to Sleep is awake all day.
type Window struct {
	Days  []string `json:"days" minItems:"1" maxItems:"7" doc:"Days the window starts on: sun, mon, tue, wed, thu, fri, sat."`
	Wake  string   `json:"wake" pattern:"^([01][0-9]|2[0-3]):[0-5][0-9]$" doc:"HH:MM, 24-hour, in the schedule's time zone."`
	Sleep string   `json:"sleep" pattern:"^([01][0-9]|2[0-3]):[0-5][0-9]$" doc:"HH:MM. Earlier than wake: the window ends the next day."`
}

// SleepSchedule is an environment's schedule and the state the reconciler keeps.
type SleepSchedule struct {
	EnvironmentID string   `json:"environmentId"`
	ProjectID     string   `json:"projectId"`
	Enabled       bool     `json:"enabled"`
	TimeZone      string   `json:"timeZone" doc:"IANA name, e.g. Europe/Rome. Daylight saving is followed."`
	Windows       []Window `json:"windows" doc:"When the environment is awake; outside every window it sleeps."`
	// Per service.
	Exclude       []string `json:"exclude" doc:"Resource ids the schedule never puts to sleep."`
	WakeOnRequest []string `json:"wakeOnRequest" doc:"Resource ids a request may wake during sleep hours. Others stay asleep and answer 503 until the schedule or Wake now wakes them."`
	// WakeUntil keeps the environment awake until then ("Wake now for N hours").
	WakeUntil *time.Time `json:"wakeUntil,omitempty"`

	// Reconciler state (read-only through the API).
	Asleep    bool       `json:"asleep" readOnly:"true" doc:"The schedule has put the environment to sleep."`
	Slept     []string   `json:"slept,omitempty" readOnly:"true" doc:"Deployments the schedule put to sleep in this sleep period; only these are woken again."`
	ChangedAt *time.Time `json:"changedAt,omitempty" readOnly:"true"`
	LastError string     `json:"lastError,omitempty" readOnly:"true" doc:"Why the last sleep or wake did not fully happen, and what to do."`
}

// ParseClock reads HH:MM as minutes after midnight.
func ParseClock(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not a time: write HH:MM in 24-hour form, e.g. 08:00 or 19:30", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Location resolves the schedule's zone ("" = UTC).
func (s *SleepSchedule) Location() (*time.Location, error) {
	if s.TimeZone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(s.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q: use an IANA name such as Europe/Rome, America/New_York or UTC", s.TimeZone)
	}
	return loc, nil
}

// Validate checks the schedule; the error says what to change.
func (s *SleepSchedule) Validate() error {
	if _, err := s.Location(); err != nil {
		return err
	}
	if s.Enabled && len(s.Windows) == 0 {
		return fmt.Errorf("an enabled schedule needs at least one awake window, e.g. mon-fri 08:00-20:00; without one the environment would never wake")
	}
	for i, w := range s.Windows {
		if len(w.Days) == 0 {
			return fmt.Errorf("window %d has no days: pick at least one of sun, mon, tue, wed, thu, fri, sat", i+1)
		}
		for _, d := range w.Days {
			if !slices.Contains(Weekdays, strings.ToLower(d)) {
				return fmt.Errorf("window %d: %q is not a day; use sun, mon, tue, wed, thu, fri or sat", i+1, d)
			}
		}
		if _, err := ParseClock(w.Wake); err != nil {
			return fmt.Errorf("window %d wake: %w", i+1, err)
		}
		if _, err := ParseClock(w.Sleep); err != nil {
			return fmt.Errorf("window %d sleep: %w", i+1, err)
		}
	}
	return nil
}

// Awake reports whether the schedule wants the environment awake at t
// (WakeUntil included). A disabled schedule is always awake.
func (s *SleepSchedule) Awake(t time.Time) bool {
	loc, err := s.Location()
	if err != nil {
		return true // never sleep on a broken schedule; Validate reports it
	}
	return s.awakeIn(t, loc)
}

func (s *SleepSchedule) awakeIn(t time.Time, loc *time.Location) bool {
	if !s.Enabled || (s.WakeUntil != nil && t.Before(*s.WakeUntil)) {
		return true
	}
	lt := t.In(loc)
	hm := lt.Hour()*60 + lt.Minute()
	day, prev := Weekdays[lt.Weekday()], Weekdays[(lt.Weekday()+6)%7]
	for _, w := range s.Windows {
		wake, err1 := ParseClock(w.Wake)
		sleep, err2 := ParseClock(w.Sleep)
		if err1 != nil || err2 != nil {
			continue
		}
		on := func(d string) bool {
			return slices.ContainsFunc(w.Days, func(x string) bool { return strings.EqualFold(x, d) })
		}
		switch {
		case wake == sleep:
			if on(day) {
				return true
			}
		case wake < sleep:
			if on(day) && hm >= wake && hm < sleep {
				return true
			}
		default: // crosses midnight
			if (on(day) && hm >= wake) || (on(prev) && hm < sleep) {
				return true
			}
		}
	}
	return false
}

// NextChange is the first minute after t at which Awake changes, within
// horizon (zero time: no change in it). For the UI's "sleeps at 20:00".
func (s *SleepSchedule) NextChange(t time.Time, horizon time.Duration) time.Time {
	loc, err := s.Location()
	if err != nil {
		return time.Time{}
	}
	now := s.awakeIn(t, loc)
	start := t.Truncate(time.Minute).Add(time.Minute)
	for m := start; m.Sub(t) <= horizon; m = m.Add(time.Minute) {
		if s.awakeIn(m, loc) != now {
			return m
		}
	}
	return time.Time{}
}
