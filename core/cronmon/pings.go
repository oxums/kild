package cronmon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/store"
)

// KindPing is the record kind of heartbeat pings (scope "monitor").
const KindPing = "cronmon.ping"

// EventPing is the live event of a received ping (project topic).
const EventPing = "cronmon.ping"

// Ping is one heartbeat call.
type Ping struct {
	ID        string    `json:"id"`
	MonitorID string    `json:"monitorId"`
	Kind      string    `json:"kind" enum:"start,success,fail,log" doc:"start: the job began. success and fail: it ended. log: a message, no state change."`
	ExitCode  *int32    `json:"exitCode,omitempty" doc:"From /{exit-status}: 0 is success, anything else fail."`
	RunID     string    `json:"runId,omitempty" doc:"The ?rid= value: pairs the start and end pings of overlapping runs."`
	Body      string    `json:"body,omitempty" doc:"The request body, up to cronmon.ping.max_body bytes."`
	Source    string    `json:"source,omitempty" doc:"The caller's address."`
	Time      time.Time `json:"time"`
}

// ErrBadToken is returned for an unknown monitor or a wrong token (the API answers 404 either way).
var ErrBadToken = errors.New("no heartbeat monitor with this ping URL")

// ErrRateLimited is returned when a monitor pings faster than cronmon.ping.max_per_minute.
var ErrRateLimited = errors.New("too many pings")

// ParseSignal reads the last segment of a ping URL: "" or "success", "start",
// "fail", "log", or an exit status 0-255.
func ParseSignal(sig string) (kind string, code *int32, err error) {
	switch sig {
	case "", "success":
		return "success", nil, nil
	case "start", "fail", "log":
		return sig, nil, nil
	}
	n, err := strconv.Atoi(sig)
	if err != nil || n < 0 || n > 255 {
		return "", nil, fmt.Errorf("%q is not a ping signal: end the URL with nothing (success), /start, /fail, /log or an exit status 0-255", sig)
	}
	c := int32(n)
	if n == 0 {
		return "success", &c, nil
	}
	return "fail", &c, nil
}

// Ping records a heartbeat for a monitor after checking its token, and
// evaluates the monitor at once so a failure alerts without waiting.
func (s *Service) Ping(ctx context.Context, monitorID, token, sig, runID, body, source string) (*Ping, error) {
	m, err := s.Monitors.Get(ctx, monitorID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrBadToken
	}
	if err != nil {
		return nil, err
	}
	if m.Kind != "cron" || m.Cron == nil || m.Cron.Source != "heartbeat" || m.Cron.PingToken == "" ||
		subtle.ConstantTimeCompare([]byte(m.Cron.PingToken), []byte(token)) != 1 {
		return nil, ErrBadToken
	}
	kind, code, err := ParseSignal(sig)
	if err != nil {
		return nil, err
	}
	if !s.rate.allow(monitorID, setPingRate.Get(s.Config, config.Instance)) {
		return nil, ErrRateLimited
	}
	if max := setPingBody.Get(s.Config, config.Instance); len(body) > max {
		body = body[len(body)-max:] // the end of a log matters most
	}
	body = strings.ToValidUTF8(body, "\uFFFD")
	if len(runID) > 64 {
		runID = runID[:64]
	}
	p := &Ping{ID: domain.NewID("png"), MonitorID: m.ID, Kind: kind, ExitCode: code, RunID: runID, Body: body, Source: source, Time: time.Now().UTC()}
	b, _ := json.Marshal(p)
	if err := s.Records.PutRecord(ctx, &store.Record{Kind: KindPing, ID: p.ID, Scope: "monitor", ScopeID: m.ID, Data: b}); err != nil {
		return nil, err
	}
	if s.Publish != nil {
		if err := s.Publish(ctx, store.NewEvent(ctx, domain.TopicProject(m.ProjectID), EventPing, p.ID, p)); err != nil {
			s.log().Warn("publishing a ping event failed", "monitor", m.ID, "err", err)
		}
	}
	if m.Enabled && kind != "log" {
		go s.Monitors.Evaluate(context.WithoutCancel(ctx), m)
	}
	return p, nil
}

// pings returns a monitor's newest pings, oldest first.
func (s *Service) pings(ctx context.Context, monitorID string, limit int) ([]Ping, error) {
	l, err := s.Records.ListRecords(ctx, store.RecordFilter{Kind: KindPing, Scope: "monitor", ScopeIDs: []string{monitorID}, Newest: true}, store.Page{Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]Ping, 0, len(l.Items))
	for _, r := range l.Items {
		var p Ping
		if json.Unmarshal(r.Data, &p) == nil {
			out = append(out, p)
		}
	}
	slices.Reverse(out)
	return out, nil
}

// runsFromPings pairs pings into runs (newest first): a start opens a run,
// the next success or fail with the same run id (or, without ids, the
// newest open run) closes it; an end without a start is a run of its own.
func runsFromPings(pings []Ping) []Run {
	var runs []*Run
	open := map[string]*Run{} // run id ("" for pings without one) → open run
	for _, p := range pings {
		t := p.Time
		switch p.Kind {
		case "start":
			r := &Run{ID: p.ID, Trigger: "ping", StartedAt: &t, Status: "running"}
			runs = append(runs, r)
			if prev := open[p.RunID]; prev != nil && p.RunID == "" {
				prev.Status, prev.Message = "failed", "Started again before this run reported its end (no success or fail ping)"
			}
			open[p.RunID] = r
		case "success", "fail":
			r := open[p.RunID]
			if r == nil {
				r = &Run{ID: p.ID, Trigger: "ping", StartedAt: &t}
				runs = append(runs, r)
			} else {
				delete(open, p.RunID)
				r.DurationMs = t.Sub(*r.StartedAt).Milliseconds()
			}
			r.FinishedAt, r.ExitCode, r.Output = &t, p.ExitCode, p.Body
			r.Status = "succeeded"
			if p.Kind == "fail" {
				r.Status = "failed"
				if p.ExitCode != nil {
					r.Message = fmt.Sprintf("Exited with status %d", *p.ExitCode)
				} else {
					r.Message = "Reported failure"
				}
			}
		case "log":
			if r := open[p.RunID]; r != nil {
				r.Output = p.Body
			}
		}
	}
	out := make([]Run, len(runs))
	for i, r := range runs {
		out[len(runs)-1-i] = *r
	}
	return out
}

// rateLimit counts pings per monitor per minute.
type rateLimit struct {
	mu     sync.Mutex
	minute int64
	n      map[string]int
}

func (r *rateLimit) allow(id string, max int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := time.Now().Unix() / 60; m != r.minute || r.n == nil {
		r.minute, r.n = m, map[string]int{}
	}
	r.n[id]++
	return r.n[id] <= max
}

// Monitor returns a monitor and checks it is a cron monitor.
func (s *Service) Monitor(ctx context.Context, id string) (*monitors.Monitor, error) {
	m, err := s.Monitors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.Kind != "cron" || m.Cron == nil {
		return nil, fmt.Errorf("%w: monitor %s is a %s monitor, not a cron monitor", store.ErrInvalid, id, m.Kind)
	}
	return m, nil
}
