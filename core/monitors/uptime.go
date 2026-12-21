package monitors

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/monitors/checks"
)

// Uptime monitors run one check of core/monitors/checks: HTTP, TCP, DNS or a
// certificate's expiry (D218, D283). External probes (kild probe run) post
// results for the same monitors; probe.quorum decides how they combine with
// the instance's own (D285).

// Flag turns on the TCP, DNS and certificate checks, status page
// subscriptions, publishing and probes (features.uptime). HTTP checks and
// the status page itself predate it and stay.
var Flag = flags.Define("uptime", true, flags.Beta, "Uptime checks, subscriptions and probes",
	"TCP, DNS and certificate checks, status page subscriptions by email and webhook, a published static copy of the status page, and kild probe.")

var (
	setCertWithin = config.NewDuration("monitors.cert.expires_within", 14*24*time.Hour, config.GroupOf("monitors.uptime"),
		config.Desc("Certificate warning", "A certificate check is down when the certificate expires within this, unless the monitor sets its own number of days."),
		config.UnitOf("ms"), config.Range(86_400_000, 365*86_400_000))
	setDNSTimeout = config.NewDuration("monitors.dns.timeout", 5*time.Second, config.GroupOf("monitors.uptime"),
		config.Desc("DNS check timeout", "How long a DNS check waits for the resolver, per attempt."),
		config.UnitOf("ms"), config.Range(200, 60_000))
	setRetries = config.NewInt("monitors.uptime.retries", 1,
		config.Desc("Retries before down", "An uptime check that fails is tried again this many times before it counts as down, so one dropped packet does not alert. A monitor may set its own."),
		config.Range(0, 10))
	setRetryDelay = config.NewDuration("monitors.uptime.retry_delay", 2*time.Second,
		config.Desc("Retry after", "The wait between attempts of a failing uptime check."),
		config.UnitOf("ms"), config.Range(0, 60_000), config.IsAdvanced())
	setJitter = config.NewDuration("monitors.jitter", 30*time.Second, config.GroupOf("monitors.uptime"),
		config.Desc("Spread checks", "Monitors start at a fixed offset of up to this (or their interval, if shorter), so checks do not all run at the same moment after a restart."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setQuorum = config.NewEnum("probe.quorum", "any", []string{"any", "majority", "all"}, config.GroupOf("monitors.uptime"),
		config.Desc("Down when", "How the instance's own check and probes' results combine: any (one source down is down), majority (more than half), or all."))
	// SetProbePoll is how often a probe asks for its checks.
	SetProbePoll = config.NewDuration("probe.poll.interval", 30*time.Second, config.GroupOf("monitors.uptime"),
		config.Desc("Probe poll interval", "How often kild probe run asks this instance for its checks and posts results."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000))
	// SetProbeDownAfter is the grace period before a probe posts its fallback.
	SetProbeDownAfter = config.NewDuration("probe.down_after", 5*time.Minute, config.GroupOf("monitors.uptime"),
		config.Desc("Instance silent for", "When this instance has not answered a probe for this long, the probe posts to its fallback webhooks by itself, once per outage."),
		config.UnitOf("ms"), config.Range(30_000, 86_400_000))
	setProbeStale = config.NewInt("probe.stale_intervals", 3, config.GroupOf("monitors.uptime"),
		config.Desc("Probe result lifetime", "A probe's result counts for this many check intervals; older ones are shown as not reporting and never count as down."),
		config.Range(1, 100), config.IsAdvanced())
)

// CheckTypes are the values of Monitor.CheckType.
var CheckTypes = []string{checks.HTTP, checks.TCP, checks.DNS, checks.Cert}

// Spec is the check a monitor runs, with the instance's defaults filled.
func (s *Service) Spec(m *Monitor) checks.Spec {
	sp := checks.Spec{Type: m.CheckType, URL: m.URL, Method: m.Method, ExpectStatus: m.ExpectStatus, Keyword: m.Keyword,
		Host: m.Host, Port: m.Port, Send: m.Send, Expect: m.Expect, Record: m.Record, Resolver: m.Resolver,
		ExpiresWithinDays: m.ExpiresWithinDays, TimeoutMs: m.TimeoutMs, MaxMs: m.Threshold,
		Retries: setRetries.Get(s.Config, config.Instance), RetryDelayMs: int(setRetryDelay.Get(s.Config, config.Instance) / time.Millisecond)}
	if sp.Type == "" {
		sp.Type = checks.HTTP
	}
	if m.Retries != nil {
		sp.Retries = *m.Retries
	}
	if sp.Type == checks.Cert && sp.ExpiresWithinDays == 0 {
		sp.ExpiresWithinDays = int(setCertWithin.Get(s.Config, config.Instance) / (24 * time.Hour))
	}
	if sp.Type != checks.HTTP {
		sp.MaxMs = 0
	}
	return sp
}

// Interval is how often a monitor is evaluated.
func (s *Service) Interval(m *Monitor) time.Duration { return s.interval(m) }

// CheckOptions are the runner's limits from the settings.
func (s *Service) CheckOptions() checks.Options {
	return checks.Options{AllowLocal: setUptimeLocal.Get(s.Config, config.Instance), Timeout: setUptimeTimeout.Get(s.Config, config.Instance),
		DNSTimeout: setDNSTimeout.Get(s.Config, config.Instance), MaxBody: int64(setUptimeBody.Get(s.Config, config.Instance)), UserAgent: "kild-uptime"}
}

func (s *Service) normalizeUptime(m *Monitor) error {
	if m.CheckType == "" {
		m.CheckType = checks.HTTP
	}
	if m.CheckType != checks.HTTP && !Flag.OnFor(s.Config, m.ProjectID) {
		return invalid("%s checks are off on this instance (flags.uptime): turn the flag on in Settings › Features, or use an HTTP check", strings.ToUpper(m.CheckType))
	}
	if m.Retries != nil && (*m.Retries < 0 || *m.Retries > 10) {
		return invalid("retries %d: use 0 to 10", *m.Retries)
	}
	sp := s.Spec(m)
	if err := checks.Normalize(&sp); err != nil {
		return invalid("%v", err)
	}
	m.CheckType, m.Method, m.ExpectStatus, m.Port, m.Record = sp.Type, sp.Method, sp.ExpectStatus, sp.Port, sp.Record
	if m.CheckType != checks.HTTP {
		m.URL, m.Method, m.ExpectStatus, m.Keyword = "", "", "", ""
	}
	m.Host = strings.TrimSpace(m.Host)
	return nil
}

// ProbeResult is what one probe last saw for a monitor (core/api, ops_probe.go).
type ProbeResult struct {
	ProbeID   string    `json:"probeId"`
	ProbeName string    `json:"probeName"`
	Up        bool      `json:"up"`
	Value     float64   `json:"value"`
	Message   string    `json:"message"`
	At        time.Time `json:"at"`
}

// uptime runs the check, combines it with fresh probe results and records
// the instance's own result as metrics.
func (s *Service) uptime(ctx context.Context, m *Monitor) (CheckResult, error) {
	r := checks.Run(ctx, s.Spec(m), s.CheckOptions())
	up := 0.0
	if r.Up {
		up = 1
	}
	s.uptimePoint(m, up, r.Value)
	var probes []ProbeResult
	if s.ProbeResults != nil {
		probes = s.ProbeResults(ctx, m)
	}
	return combine(m, r, probes, s.interval(m)*time.Duration(setProbeStale.Get(s.Config, config.Instance)), setQuorum.Get(s.Config, config.Instance), time.Now()), nil
}

// combine is the verdict over the instance and its probes (D285). A probe
// whose result is older than stale is not reporting: shown, never counted.
func combine(m *Monitor, own checks.Result, probes []ProbeResult, stale time.Duration, quorum string, now time.Time) CheckResult {
	out := CheckResult{Breach: !own.Up, Value: own.Value, HasValue: true, Message: own.Message}
	if len(probes) == 0 {
		return out
	}
	down, total := 0, 1
	if !own.Up {
		down++
	}
	parts := []string{"Kild: " + own.Message}
	for _, p := range probes {
		if now.Sub(p.At) > stale {
			parts = append(parts, fmt.Sprintf("probe %s: not reporting since %s", p.ProbeName, p.At.UTC().Format(time.RFC3339)))
			continue
		}
		total++
		if !p.Up {
			down++
		}
		parts = append(parts, "probe "+p.ProbeName+": "+p.Message)
	}
	switch quorum {
	case "all":
		out.Breach = down == total
	case "majority":
		out.Breach = down*2 > total
	default:
		out.Breach = down > 0
	}
	if total > 1 {
		out.Message = fmt.Sprintf("%d of %d sources say down. %s", down, total, strings.Join(parts, " · "))
	} else {
		out.Message = strings.Join(parts, " · ")
	}
	return out
}

// firstDue spreads monitors' first checks: a stable offset per id, up to
// the jitter setting or the interval, whichever is shorter.
func firstDue(id string, now time.Time, interval, jitter time.Duration) time.Time {
	span := min(interval, jitter)
	if span <= 0 {
		return now.Add(-interval) // due at once
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	off := time.Duration(h.Sum64() % uint64(span))
	return now.Add(-interval + off)
}
