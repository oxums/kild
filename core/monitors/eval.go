package monitors

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/config"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	setTick = config.NewDuration("monitors.tick", 5*time.Second,
		config.Desc("Monitor scheduler tick", "How often the scheduler looks for monitors that are due."),
		config.UnitOf("ms"), config.Range(500, 60_000), config.IsAdvanced())
	setWorkers = config.NewInt("monitors.workers", 4,
		config.Desc("Monitor workers", "Monitors evaluated at the same time."), config.Range(1, 256), config.IsAdvanced())
	setEvalTimeout = config.NewDuration("monitors.eval_timeout", 30*time.Second,
		config.Desc("Monitor evaluation timeout", "How long one evaluation (a query or an HTTP check) may take; past it the evaluation fails and the state is kept."),
		config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced())
	setUptimeTimeout = config.NewDuration("monitors.uptime.timeout", 10*time.Second,
		config.Desc("Uptime check timeout", "Default time an uptime check waits for the response."),
		config.UnitOf("ms"), config.Range(500, 120_000))
	setUptimeLocal = config.NewBool("monitors.uptime.allow_local", false,
		config.Desc("Uptime checks of local addresses", "Allow uptime checks of loopback and link-local addresses (127.0.0.1, 169.254.169.254, ::1). Off so a project member cannot probe this server or a cloud metadata service. Private networks (10/8, 192.168/16…) are always allowed."),
		config.IsAdvanced())
	setUptimeBody = config.NewInt("monitors.uptime.max_body", 1<<20,
		config.Desc("Uptime body read", "Bytes of a response body read when looking for the keyword."),
		config.UnitOf("bytes"), config.Range(1024, 64<<20), config.IsAdvanced())
)

func dur(sec int, def time.Duration) time.Duration {
	if sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return def
}

func (s *Service) interval(m *Monitor) time.Duration {
	return max(dur(m.IntervalSeconds, setDefInterval.Get(s.Config, config.Instance)), setMinInterval.Get(s.Config, config.Instance))
}

// Run evaluates due monitors until ctx ends, and prunes old history hourly.
func (s *Service) Run(ctx context.Context) {
	s.once.Do(func() { s.wake = make(chan struct{}, 1) })
	last := map[string]time.Time{} // monitor → last evaluation started
	var mu sync.Mutex
	sem := make(chan struct{}, setWorkers.Get(s.Config, config.Instance))
	var wg sync.WaitGroup
	defer wg.Wait()
	nextPrune := time.Now()
	for {
		if time.Now().After(nextPrune) {
			nextPrune = time.Now().Add(time.Hour)
			if n, err := s.Records.PruneRecords(ctx, KindEvent, time.Now().Add(-setHistory.Get(s.Config, config.Instance))); err == nil && n > 0 {
				s.log().Info("pruned alert history", "events", n)
			}
		}
		if mons, err := s.List(ctx, ""); err != nil {
			if ctx.Err() == nil {
				s.log().Warn("listing monitors failed; retrying next tick", "err", err)
			}
		} else {
			now := time.Now()
			for _, m := range mons {
				mu.Lock()
				due := m.Enabled && now.Sub(last[m.ID]) >= s.interval(m)
				if due {
					last[m.ID] = now
				}
				mu.Unlock()
				if !due {
					continue
				}
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				wg.Add(1)
				go func() {
					defer func() { <-sem; wg.Done() }()
					s.Evaluate(ctx, m)
				}()
			}
		}
		t := time.NewTimer(setTick.Get(s.Config, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-s.wake:
			t.Stop()
		}
	}
}

// CheckResult is one evaluation.
type CheckResult struct {
	Breach   bool    `json:"breach" doc:"The condition is met (using the recovery threshold while firing)."`
	Value    float64 `json:"value"`
	HasValue bool    `json:"hasValue"`
	Message  string  `json:"message"`
	Error    string  `json:"error,omitempty"`
}

// Check evaluates a monitor once without changing its state (the editor's "Test").
func (s *Service) Check(ctx context.Context, m *Monitor, firing bool) CheckResult {
	ctx, cancel := context.WithTimeout(ctx, setEvalTimeout.Get(s.Config, config.Instance))
	defer cancel()
	r, err := s.check(ctx, m, firing)
	if err != nil {
		r.Error = err.Error()
	}
	return r
}

// Evaluate checks a monitor and moves its alert state.
func (s *Service) Evaluate(ctx context.Context, m *Monitor) {
	r := s.Check(ctx, m, m.State != nil && (m.State.State == StateFiring || m.State.State == StateResolving))
	defer s.lock(m.ID)()
	st, err := s.state(ctx, m)
	if err != nil {
		s.log().Warn("reading a monitor's state failed", "monitor", m.ID, "err", err)
		return
	}
	if !m.Enabled {
		return
	}
	now := time.Now().UTC()
	from := st.State
	st.LastEval = now
	if r.Error != "" {
		st.Error = r.Error // keep the state: a failing query must not resolve or fire an alert
		s.save(ctx, m, st)
		return
	}
	st.Error, st.Value, st.HasValue, st.Message = "", r.Value, r.HasValue, r.Message
	if st.State == "" || st.State == StatePaused {
		st.State, st.Since = StateOK, now
	}
	if st.State == StateResolving && r.Breach {
		// still the same incident: back to firing without a new notification
		st.State, st.Since = StateFiring, st.FiredAt
	}
	next, notify := transition(st.State, r.Breach, now.Sub(st.Since), dur(m.ForSeconds, 0), dur(m.KeepFiringForSeconds, 0))
	if next != st.State {
		st.State, st.Since = next, now
	}
	switch notify {
	case "alert.firing":
		st.FiredAt, st.AckBy, st.AckAt = now, "", time.Time{}
	case "alert.resolved":
		st.AckBy, st.AckAt = "", time.Time{}
	}
	if notify == "" && st.State == StateFiring && st.AckBy == "" {
		if rep := s.repeat(m); rep > 0 && now.Sub(st.LastNotified) >= rep {
			notify = "alert.repeat"
		}
	}
	silenced := now.Before(st.SilencedUntil)
	// Firing and resolving are always recorded; a repeat only when it is sent.
	if deliver := !silenced && m.Notify; notify != "" && s.Notifier != nil && (deliver || notify != "alert.repeat") {
		n := s.notification(m, st, notify)
		n.Deliver = deliver
		s.Notifier.Notify(ctx, n)
	}
	if notify != "" {
		st.LastNotified = now // a silenced repeat counts too: no burst when the silence ends
	}
	s.save(ctx, m, st)
	if st.State != from {
		s.record(ctx, &AlertEvent{MonitorID: m.ID, Kind: "state", From: from, To: st.State, Value: r.Value, Message: r.Message, ActorID: "system"})
	}
}

func (s *Service) repeat(m *Monitor) time.Duration {
	switch {
	case m.RepeatSeconds < 0:
		return 0
	case m.RepeatSeconds > 0:
		return time.Duration(m.RepeatSeconds) * time.Second
	}
	return setDefRepeat.Get(s.Config, config.Instance)
}

func (s *Service) save(ctx context.Context, m *Monitor, st *AlertState) {
	if _, err := s.put(ctx, KindState, m.ID, "project", m.ProjectID, st); err != nil {
		s.log().Warn("saving a monitor's state failed", "monitor", m.ID, "err", err)
		return
	}
	s.emit(ctx, m.ProjectID, "monitor.state", m.ID, map[string]any{"id": m.ID, "state": st})
}

// transition is the alert state machine (Prometheus alerting rules:
// prometheus.io/docs/prometheus/latest/configuration/alerting_rules/):
//
//	ok ──breach──▶ pending ──held for `forD`──▶ firing ──clear──▶ resolving ──clear for `keep`──▶ ok
//	   ◀──clear───         (forD 0: straight to firing)       ◀─breach──  (keep 0: straight to ok)
//
// held is how long the current state has lasted. notify is "alert.firing",
// "alert.resolved" or "".
func transition(state string, breach bool, held, forD, keep time.Duration) (next, notify string) {
	switch state {
	case StateOK:
		if !breach {
			return StateOK, ""
		}
		if forD <= 0 {
			return StateFiring, "alert.firing"
		}
		return StatePending, ""
	case StatePending:
		if !breach {
			return StateOK, ""
		}
		if held >= forD {
			return StateFiring, "alert.firing"
		}
		return StatePending, ""
	case StateFiring:
		if breach {
			return StateFiring, ""
		}
		if keep <= 0 {
			return StateOK, "alert.resolved"
		}
		return StateResolving, ""
	case StateResolving:
		if breach {
			return StateFiring, ""
		}
		if held >= keep {
			return StateOK, "alert.resolved"
		}
		return StateResolving, ""
	}
	return StateOK, ""
}

func (s *Service) notification(m *Monitor, st *AlertState, event string) Notification {
	word := map[string]string{"alert.firing": "Firing", "alert.resolved": "Resolved", "alert.repeat": "Still firing"}[event]
	text := st.Message
	if event == "alert.resolved" && !st.FiredAt.IsZero() {
		text += fmt.Sprintf(" (fired %s ago)", time.Since(st.FiredAt).Round(time.Second))
	}
	return Notification{Event: event, ProjectID: m.ProjectID, EnvironmentID: m.EnvironmentID, ServiceID: m.ServiceID, MonitorID: m.ID, Monitor: m.Name,
		Severity: m.Severity, Title: word + ": " + m.Name, Text: text, Value: st.Value, Link: "/p/" + m.ProjectID + "/monitors?monitor=" + m.ID}
}

// scope adds the monitor's project, environment and service to a query.
func scope(m *Monitor, q string) string {
	q = strings.TrimSpace(q) + " project=" + m.ProjectID
	if m.EnvironmentID != "" {
		q += " environment=" + m.EnvironmentID
	}
	if m.ServiceID != "" {
		q += " service=" + m.ServiceID
	}
	return strings.TrimSpace(q)
}

func fmtNum(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'g', 4, 64)
}

// compare applies the op, using the recovery threshold while firing (hysteresis).
func compare(m *Monitor, v float64, firing bool) bool {
	th := m.Threshold
	if firing && m.Recover != nil {
		// Still breaching until the value crosses the recovery threshold.
		if m.Op[0] == '>' {
			return v > *m.Recover || (m.Op == ">=" && v == *m.Recover)
		}
		return v < *m.Recover || (m.Op == "<=" && v == *m.Recover)
	}
	return ops[m.Op](v, th)
}

func (s *Service) check(ctx context.Context, m *Monitor, firing bool) (CheckResult, error) {
	if m.Kind == "cron" {
		return s.checkCron(ctx, m, firing)
	}
	if s.Telemetry == nil && m.Kind != "uptime" {
		return CheckResult{}, errors.New("no telemetry store is running: add or start an o/* component in Settings → Components")
	}
	now := time.Now()
	window := dur(m.WindowSeconds, setDefWindow.Get(s.Config, config.Instance))
	switch m.Kind {
	case "metric":
		series, err := s.Telemetry.QueryMetrics(ctx, scope(m, m.Query), now.Add(-window), now, stepFor(window))
		if err != nil {
			return CheckResult{}, err
		}
		v, labels, ok := reduce(series, m.Aggregate, m.Across, m.Op)
		if !ok {
			return CheckResult{Message: fmt.Sprintf("No data for %s in the last %s.", m.Query, window)}, nil
		}
		breach := compare(m, v, firing)
		where := ""
		if labels != "" {
			where = " on " + labels
		}
		return CheckResult{Breach: breach, Value: v, HasValue: true,
			Message: fmt.Sprintf("%s %s is %s%s (alert when %s %s) over the last %s.", m.Aggregate, m.Query, fmtNum(v), where, m.Op, fmtNum(m.Threshold), window)}, nil
	case "query":
		series, unit, err := s.Telemetry.Query(ctx, m, now.Add(-window), now)
		if err != nil {
			return CheckResult{}, err
		}
		v, labels, ok := reduce(series, "last", m.Across, m.Op)
		if !ok {
			return CheckResult{Message: fmt.Sprintf("No data for %s in the last %s.", m.Query, window)}, nil
		}
		where := ""
		if labels != "" {
			where = " on " + labels
		}
		if unit != "" && unit != "1" {
			unit = " " + unit
		} else {
			unit = ""
		}
		return CheckResult{Breach: compare(m, v, firing), Value: v, HasValue: true,
			Message: fmt.Sprintf("%s is %s%s%s (alert when %s %s) over the last %s.", m.Query, fmtNum(v), unit, where, m.Op, fmtNum(m.Threshold), window)}, nil
	case "logs":
		n, err := s.Telemetry.CountLogs(ctx, scope(m, m.Query), now.Add(-window), now)
		if err != nil {
			return CheckResult{}, err
		}
		v := float64(n)
		return CheckResult{Breach: compare(m, v, firing), Value: v, HasValue: true,
			Message: fmt.Sprintf("%s log lines matched %q in the last %s (alert when %s %s).", fmtNum(v), m.Query, window, m.Op, fmtNum(m.Threshold))}, nil
	case "absence":
		var n float64
		if m.Signal == "logs" {
			c, err := s.Telemetry.CountLogs(ctx, scope(m, m.Query), now.Add(-window), now)
			if err != nil {
				return CheckResult{}, err
			}
			n = float64(c)
		} else {
			series, err := s.Telemetry.QueryMetrics(ctx, scope(m, m.Query), now.Add(-window), now, stepFor(window))
			if err != nil {
				return CheckResult{}, err
			}
			for _, sr := range series {
				n += float64(len(sr.Points))
			}
		}
		if n == 0 {
			return CheckResult{Breach: true, Value: 0, HasValue: true, Message: fmt.Sprintf("No %s matched %q in the last %s.", m.Signal, m.Query, window)}, nil
		}
		return CheckResult{Value: n, HasValue: true, Message: fmt.Sprintf("%s %s data points matched %q in the last %s.", fmtNum(n), m.Signal, m.Query, window)}, nil
	case "uptime":
		return s.uptime(ctx, m)
	}
	return CheckResult{}, fmt.Errorf("unknown monitor kind %q", m.Kind)
}

func stepFor(window time.Duration) time.Duration {
	return max(window/60, time.Second)
}

// reduce collapses series over time by agg, then across series: each takes
// the worst series for the op (largest for > and >=, smallest otherwise).
func reduce(series []*telemetryv1.Series, agg, across, op string) (float64, string, bool) {
	type sv struct {
		v      float64
		labels string
	}
	var vals []sv
	for _, sr := range series {
		if len(sr.Points) == 0 {
			continue
		}
		pts := append([]*telemetryv1.Point(nil), sr.Points...)
		sort.Slice(pts, func(i, j int) bool { return pts[i].TimeMs < pts[j].TimeMs })
		var v float64
		switch agg {
		case "max":
			v = math.Inf(-1)
			for _, p := range pts {
				v = max(v, p.Value)
			}
		case "min":
			v = math.Inf(1)
			for _, p := range pts {
				v = min(v, p.Value)
			}
		case "sum":
			for _, p := range pts {
				v += p.Value
			}
		case "last":
			v = pts[len(pts)-1].Value
		default:
			for _, p := range pts {
				v += p.Value
			}
			v /= float64(len(pts))
		}
		var lb []string
		for _, k := range []string{"service", "replica"} {
			if x := sr.Labels[k]; x != "" {
				lb = append(lb, k+"="+x)
			}
		}
		vals = append(vals, sv{v, strings.Join(lb, " ")})
	}
	if len(vals) == 0 {
		return 0, "", false
	}
	switch across {
	case "sum", "avg":
		var t float64
		for _, x := range vals {
			t += x.v
		}
		if across == "avg" {
			t /= float64(len(vals))
		}
		return t, "", true
	}
	worst := vals[0]
	for _, x := range vals[1:] {
		if (op == "<" || op == "<=") == (x.v < worst.v) {
			worst = x
		}
	}
	if len(vals) == 1 {
		worst.labels = ""
	}
	return worst.v, worst.labels, true
}

// uptimeClient refuses loopback and link-local destinations unless allowed,
// checked at connect time so DNS cannot point a name at them afterwards.
func (s *Service) uptimeClient(timeout time.Duration) *http.Client {
	allowLocal := setUptimeLocal.Get(s.Config, config.Instance)
	d := &net.Dialer{Timeout: timeout, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, _ := net.SplitHostPort(address)
		ip := net.ParseIP(host)
		if !allowLocal && ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast()) {
			return fmt.Errorf("%s is a local address; uptime checks of local addresses are off (setting monitors.uptime.allow_local)", ip)
		}
		return nil
	}}
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DisableKeepAlives: true}
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("more than 5 redirects")
		}
		return nil
	}}
}

func (s *Service) uptime(ctx context.Context, m *Monitor) (CheckResult, error) {
	timeout := setUptimeTimeout.Get(s.Config, config.Instance)
	if m.TimeoutMs > 0 {
		timeout = time.Duration(m.TimeoutMs) * time.Millisecond
	}
	req, err := http.NewRequestWithContext(ctx, m.Method, m.URL, nil)
	if err != nil {
		return CheckResult{}, err
	}
	req.Header.Set("User-Agent", "kild-uptime")
	start := time.Now()
	res, err := s.uptimeClient(timeout).Do(req)
	elapsed := time.Since(start)
	ms := float64(elapsed.Milliseconds())
	up := 0.0
	defer func() { s.uptimePoint(m, up, ms) }()
	if err != nil {
		return CheckResult{Breach: true, Value: -1, HasValue: true, Message: fmt.Sprintf("%s %s failed after %s: %v", m.Method, m.URL, elapsed.Round(time.Millisecond), err)}, nil
	}
	defer func() { _ = res.Body.Close() }() // read side
	ranges, _ := parseStatus(m.ExpectStatus)
	okStatus := false
	for _, r := range ranges {
		okStatus = okStatus || (res.StatusCode >= r[0] && res.StatusCode <= r[1])
	}
	if !okStatus {
		return CheckResult{Breach: true, Value: ms, HasValue: true, Message: fmt.Sprintf("%s answered %s in %s; expected %s.", m.URL, res.Status, elapsed.Round(time.Millisecond), m.ExpectStatus)}, nil
	}
	if m.Keyword != "" {
		body, _ := io.ReadAll(io.LimitReader(res.Body, int64(setUptimeBody.Get(s.Config, config.Instance))))
		if !strings.Contains(string(body), m.Keyword) {
			return CheckResult{Breach: true, Value: ms, HasValue: true, Message: fmt.Sprintf("%s answered %s but the body does not contain %q.", m.URL, res.Status, m.Keyword)}, nil
		}
	}
	if m.Threshold > 0 && ms > m.Threshold {
		return CheckResult{Breach: true, Value: ms, HasValue: true, Message: fmt.Sprintf("%s answered %s in %s, slower than %sms.", m.URL, res.Status, elapsed.Round(time.Millisecond), fmtNum(m.Threshold))}, nil
	}
	up = 1
	return CheckResult{Value: ms, HasValue: true, Message: fmt.Sprintf("%s answered %s in %s.", m.URL, res.Status, elapsed.Round(time.Millisecond))}, nil
}

// uptimePoint stores an uptime result as metrics, so dashboards can chart it.
func (s *Service) uptimePoint(m *Monitor, up, ms float64) {
	if s.Points == nil {
		return
	}
	lb := map[string]string{"project": m.ProjectID, "monitor": m.ID}
	if m.EnvironmentID != "" {
		lb["environment"] = m.EnvironmentID
	}
	if m.ServiceID != "" {
		lb["service"] = m.ServiceID
	}
	t := time.Now().UnixMilli()
	s.Points(&telemetryv1.MetricPoint{Name: "uptime_up", Labels: lb, TimeMs: t, Value: up},
		&telemetryv1.MetricPoint{Name: "uptime_latency_ms", Labels: lb, TimeMs: t, Value: ms})
}
