package monitors

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
)

// Cron monitors (kind "cron", docs/17 "Cron monitoring"): the alert side of
// core/cronmon. A cron monitor watches either a Kild cron service (its run
// history) or a job running anywhere else that pings a heartbeat URL. The
// check itself lives in core/cronmon (Service.Cron); everything else —
// pending/firing, acks, silences, repeats, notifications, history — is the
// normal alert pipeline of this package.

// CronSpec configures a cron monitor.
type CronSpec struct {
	Source            string   `json:"source" enum:"service,heartbeat" doc:"service: a Kild cron service (serviceId), watched through its runs. heartbeat: a job anywhere else that calls the ping URL."`
	Schedule          string   `json:"schedule,omitempty" doc:"heartbeat: when the job runs, five cron fields or @daily…; prefix CRON_TZ=Europe/Rome for a time zone (default UTC). Or set periodSeconds."`
	PeriodSeconds     int      `json:"periodSeconds,omitempty" minimum:"0" doc:"heartbeat: the job runs every this many seconds (instead of a schedule)."`
	GraceSeconds      int      `json:"graceSeconds,omitempty" minimum:"0" doc:"How long after its time a run may start before it counts as late or missed. 0: cronmon.default_grace."`
	MaxRuntimeSeconds int      `json:"maxRuntimeSeconds,omitempty" minimum:"0" doc:"A run taking longer than this is too long. 0: heartbeat: no limit; service: its run timeout (a timed-out run)."`
	UnusualFactor     float64  `json:"unusualFactor,omitempty" minimum:"0" doc:"A successful run taking more than this many times the median of recent runs is unusual. 0: cronmon.unusual_factor."`
	AlertOn           []string `json:"alertOn,omitempty" doc:"Which problems alert: missed, late, failed, overrun, unusual. Empty: all of them."`
	PingToken         string   `json:"pingToken,omitempty" readOnly:"true" doc:"heartbeat: the secret part of the ping URL /v1/ping/{monitorId}/{pingToken}."`
}

// CronProblems are the problems a cron monitor can alert on.
var CronProblems = []string{"missed", "late", "failed", "overrun", "unusual"}

// CronChecker evaluates cron monitors (core/cronmon implements it).
type CronChecker interface {
	CheckCron(ctx context.Context, m *Monitor, firing bool) (CheckResult, error)
	// ValidSchedule reports why a heartbeat schedule does not parse ("" when it does).
	ValidSchedule(expr string) string
}

// NewPingToken returns a random URL-safe ping token.
func NewPingToken() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Service) normalizeCron(m *Monitor) error {
	c := m.Cron
	if c == nil {
		return invalid("a cron monitor needs cron settings: source service (with serviceId) or heartbeat (with a schedule or periodSeconds)")
	}
	if c.Source == "" {
		c.Source = "heartbeat"
		if m.ServiceID != "" {
			c.Source = "service"
		}
	}
	for _, p := range c.AlertOn {
		if !slices.Contains(CronProblems, p) {
			return invalid("alertOn %q: use any of %s", p, strings.Join(CronProblems, ", "))
		}
	}
	if c.GraceSeconds < 0 || c.MaxRuntimeSeconds < 0 || c.PeriodSeconds < 0 || c.UnusualFactor < 0 {
		return invalid("grace, max runtime, period and unusual factor cannot be negative")
	}
	if c.UnusualFactor != 0 && c.UnusualFactor < 1 {
		return invalid("unusualFactor %g: use a factor above 1 (e.g. 2 for twice the usual time), or 0 for the default", c.UnusualFactor)
	}
	switch c.Source {
	case "service":
		if m.ServiceID == "" {
			return invalid("a cron monitor of a Kild cron service needs serviceId (the cron service to watch)")
		}
		c.Schedule, c.PeriodSeconds, c.PingToken = "", 0, ""
	case "heartbeat":
		c.Schedule = strings.TrimSpace(c.Schedule)
		if (c.Schedule == "") == (c.PeriodSeconds == 0) {
			return invalid("a heartbeat monitor needs exactly one of schedule (e.g. \"0 3 * * *\") or periodSeconds (e.g. 3600)")
		}
		if c.Schedule != "" && s.Cron != nil {
			if why := s.Cron.ValidSchedule(c.Schedule); why != "" {
				return invalid("schedule %q: %s. Use five fields (minute hour day month weekday), e.g. \"0 3 * * *\", or @daily", c.Schedule, why)
			}
		}
		if c.PeriodSeconds != 0 && c.PeriodSeconds < 60 {
			return invalid("periodSeconds %d: the shortest period is 60 seconds", c.PeriodSeconds)
		}
		if c.PingToken == "" {
			c.PingToken = NewPingToken()
		}
	default:
		return invalid("cron source %q: use service or heartbeat", c.Source)
	}
	return nil
}

// carryCron keeps a cron monitor's ping URL across updates (the token is read-only).
func carryCron(old, m *Monitor) {
	if m.Kind == "cron" && m.Cron != nil && m.Cron.PingToken == "" && old.Cron != nil {
		m.Cron.PingToken = old.Cron.PingToken
	}
}

// RotatePingToken gives a heartbeat monitor a new ping URL; the old one stops working at once.
func (s *Service) RotatePingToken(ctx context.Context, m *Monitor) error {
	if m.Kind != "cron" || m.Cron == nil || m.Cron.Source != "heartbeat" {
		return invalid("only a heartbeat cron monitor has a ping URL")
	}
	m.Cron.PingToken = NewPingToken()
	m.State = nil
	if _, err := s.put(ctx, KindMonitor, m.ID, "project", m.ProjectID, m); err != nil {
		return err
	}
	m.State, _ = s.state(ctx, m)
	s.emit(ctx, m.ProjectID, "monitor.updated", m.ID, m)
	return nil
}

func (s *Service) checkCron(ctx context.Context, m *Monitor, firing bool) (CheckResult, error) {
	if s.Cron == nil {
		return CheckResult{}, errors.New("cron monitoring is not running on this server (core/cronmon is not wired); restart Kild")
	}
	return s.Cron.CheckCron(ctx, m, firing)
}
