// Package probe is `kild probe run` (D218, D285): a probe outside the
// instance pulls its project's uptime checks with a probe token, runs them
// with core/monitors/checks and posts the results. While the instance
// answers it also keeps the fallback targets on disk (mode 0600, they are
// webhook URLs with secrets in them); when the instance stops answering for
// the grace period the probe posts to those targets itself, once per outage,
// and once more when it answers again. A silent probe is "not reporting" on
// the instance, never "down".
//
// Standard library and checks only: the slim CLI links it. The server's
// side is core/api/ops_probe.go; these are its wire types.
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/monitors/checks"
)

// TokenHeader carries the probe token (not Authorization: the API reads
// that as a user token).
const TokenHeader = "X-Kild-Probe-Token"

// Paths of the probe API.
const (
	PathChecks  = "/v1/probe/checks"
	PathResults = "/v1/probe/results"
)

// Check is one monitor the probe runs.
type Check struct {
	MonitorID       string      `json:"monitorId"`
	Name            string      `json:"name"`
	IntervalSeconds int         `json:"intervalSeconds"`
	Spec            checks.Spec `json:"spec"`
}

// Plan is what GET /v1/probe/checks answers.
type Plan struct {
	ProbeID          string   `json:"probeId"`
	ProbeName        string   `json:"probeName"`
	PollSeconds      int      `json:"pollSeconds" doc:"How often to ask for checks (probe.poll.interval)."`
	DownAfterSeconds int      `json:"downAfterSeconds" doc:"How long the instance may stay silent before the probe posts to the fallback targets (probe.down_after)."`
	Checks           []Check  `json:"checks"`
	Fallback         []string `json:"fallback" doc:"Webhook URLs the probe posts to by itself when this instance stops answering."`
}

// Result is one check's outcome as a probe posts it.
type Result struct {
	MonitorID string    `json:"monitorId" minLength:"1"`
	Up        bool      `json:"up"`
	Value     float64   `json:"value" required:"false" doc:"ms for http, tcp and dns; days left for cert; -1 when none."`
	Message   string    `json:"message" maxLength:"1000"`
	Reason    string    `json:"reason,omitempty" maxLength:"40"`
	At        time.Time `json:"at"`
}

// Results is what POST /v1/probe/results takes.
type Results struct {
	Results []Result `json:"results" maxItems:"500"`
}

// RevokedError: the instance refused the token. The probe stops.
type RevokedError struct{ Detail string }

func (e *RevokedError) Error() string {
	return "the instance refused this probe's token: " + e.Detail
}

// state is what the probe keeps on disk.
type state struct {
	Plan       Plan      `json:"plan"`
	LastOK     time.Time `json:"lastOk"`
	NotifiedAt time.Time `json:"notifiedAt,omitzero"` // the fallback was posted for the current outage
}

// FileName is the state file in the probe's directory.
const FileName = "probe.json"

// Runner runs a probe. Fill the fields, then Run (or Step in tests).
type Runner struct {
	Server string // https://kild.example.com
	Token  string
	Dir    string // state: the plan and fallback targets, mode 0600; empty: kept in memory only
	Client *http.Client
	// Trim, when set, changes every plan before it is used: another instance's Kild runs plans it
	// does not trust (core/peers).
	Trim func(*Plan)
	// MaxAnswer is how much of an answer is read; 0: 8 MiB.
	MaxAnswer int64
	Options   checks.Options
	Logf      func(format string, a ...any)
	Now       func() time.Time

	st      state
	loaded  bool
	nextRun map[string]time.Time
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logf(format string, a ...any) {
	if r.Logf != nil {
		r.Logf(format, a...)
	}
}

func (r *Runner) client() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Run steps until ctx ends or the token is refused.
func (r *Runner) Run(ctx context.Context) error {
	for {
		wait, err := r.Step(ctx)
		if err != nil {
			return err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// Step polls once, runs the due checks, posts their results, and handles
// the fallback. It answers how long to wait before the next step.
func (r *Runner) Step(ctx context.Context) (time.Duration, error) {
	if !r.loaded {
		r.load()
	}
	now := r.now()
	plan, err := r.fetch(ctx)
	var rev *RevokedError
	switch {
	case errors.As(err, &rev):
		return 0, err
	case err == nil:
		if r.Trim != nil {
			r.Trim(plan)
		}
		r.st.Plan, r.st.LastOK = *plan, now
		if !r.st.NotifiedAt.IsZero() {
			r.fallback(ctx, "kild.reachable", fmt.Sprintf("Kild at %s answers probe %s again (it was silent since %s).", r.Server, r.name(), r.st.NotifiedAt.UTC().Format(time.RFC3339)))
			r.st.NotifiedAt = time.Time{}
		}
		if err := r.save(); err != nil {
			r.logf("saving %s failed: %v", r.path(), err)
		}
	default:
		r.logf("%v", err)
		down := time.Duration(max(r.st.Plan.DownAfterSeconds, 1)) * time.Second
		if r.st.NotifiedAt.IsZero() && now.Sub(r.st.LastOK) >= down {
			r.fallback(ctx, "kild.unreachable", fmt.Sprintf("Kild at %s has not answered probe %s for %s (since %s): its own alerts may not go out. Last error: %v",
				r.Server, r.name(), now.Sub(r.st.LastOK).Round(time.Second), r.st.LastOK.UTC().Format(time.RFC3339), err))
			r.st.NotifiedAt = now
			if err := r.save(); err != nil {
				r.logf("saving %s failed: %v", r.path(), err)
			}
		}
	}
	results := r.runDue(ctx, now)
	if len(results) > 0 && err == nil {
		if perr := r.post(ctx, results); perr != nil {
			if errors.As(perr, &rev) {
				return 0, perr
			}
			r.logf("posting %d results failed: %v", len(results), perr)
		}
	}
	return time.Duration(max(r.st.Plan.PollSeconds, 5)) * time.Second, nil
}

func (r *Runner) name() string {
	if r.st.Plan.ProbeName != "" {
		return r.st.Plan.ProbeName
	}
	return "(unnamed)"
}

func (r *Runner) runDue(ctx context.Context, now time.Time) []Result {
	if r.nextRun == nil {
		r.nextRun = map[string]time.Time{}
	}
	planned := map[string]bool{}
	for _, c := range r.st.Plan.Checks {
		planned[c.MonitorID] = true
	}
	maps.DeleteFunc(r.nextRun, func(id string, _ time.Time) bool { return !planned[id] })
	var due []Check
	for _, c := range r.st.Plan.Checks {
		if !now.Before(r.nextRun[c.MonitorID]) {
			due = append(due, c)
			r.nextRun[c.MonitorID] = now.Add(time.Duration(max(c.IntervalSeconds, 1)) * time.Second)
		}
	}
	out := make([]Result, len(due))
	sem := make(chan struct{}, 8) // a probe is small: a few checks at a time
	var wg sync.WaitGroup
	for i, c := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			res := checks.Run(ctx, c.Spec, r.Options)
			out[i] = Result{MonitorID: c.MonitorID, Up: res.Up, Value: res.Value, Message: res.Message, Reason: res.Reason, At: r.now().UTC()}
		}()
	}
	wg.Wait()
	return out
}

// problem is the API's error body.
type problem struct {
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func (r *Runner) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.Server, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set(TokenHeader, r.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kild-probe")
	res, err := r.client().Do(req)
	if err != nil {
		return fmt.Errorf("the instance did not answer: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	most := r.MaxAnswer
	if most <= 0 {
		most = 8 << 20
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, most))
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		var p problem
		_ = json.Unmarshal(b, &p)
		return &RevokedError{Detail: strings.TrimSpace(p.Title + ". " + p.Detail)}
	}
	if res.StatusCode >= 300 {
		var p problem
		_ = json.Unmarshal(b, &p)
		return fmt.Errorf("the instance answered %s: %s %s", res.Status, p.Title, p.Detail)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("the instance's answer is not readable: %w", err)
		}
	}
	return nil
}

func (r *Runner) fetch(ctx context.Context) (*Plan, error) {
	var p Plan
	if err := r.do(ctx, http.MethodGet, PathChecks, nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Runner) post(ctx context.Context, rs []Result) error {
	return r.do(ctx, http.MethodPost, PathResults, Results{Results: rs}, nil)
}

// fallback posts to every target. The body suits Slack (text), Discord
// (content) and anything that reads JSON.
func (r *Runner) fallback(ctx context.Context, event, text string) {
	if len(r.st.Plan.Fallback) == 0 {
		r.logf("%s (no fallback targets set)", text)
		return
	}
	body, _ := json.Marshal(map[string]any{"event": event, "text": text, "content": text, "server": r.Server, "probe": r.name(), "at": r.now().UTC()})
	for _, u := range r.st.Plan.Fallback {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "kild-probe")
		res, err := r.client().Do(req)
		if err != nil {
			if ue := (*url.Error)(nil); errors.As(err, &ue) {
				err = ue.Err // its text has the whole URL, and the path is a secret
			}
			r.logf("posting the fallback to %s failed: %v", redact(u), err)
			continue
		}
		_ = res.Body.Close()
		if res.StatusCode >= 300 {
			r.logf("the fallback target %s answered %s", redact(u), res.Status)
		}
	}
	r.logf("%s", text)
}

// redact keeps a URL's host only: the path of a webhook URL is its secret.
func redact(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			return u[:i+3+j] + "/…"
		}
	}
	return u
}

func (r *Runner) path() string { return filepath.Join(r.Dir, FileName) }

func (r *Runner) load() {
	r.loaded = true
	r.st.LastOK = r.now() // never seen: the grace period starts now
	if r.Dir == "" {
		return
	}
	b, err := os.ReadFile(r.path())
	if err != nil {
		return
	}
	var st state
	if json.Unmarshal(b, &st) == nil {
		r.st = st
		if r.st.LastOK.IsZero() {
			r.st.LastOK = r.now()
		}
	}
}

// save writes the state with mode 0600 through a temporary file and a
// rename, so a crash never leaves half a file.
func (r *Runner) save() error {
	if r.Dir == "" {
		return nil
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r.st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.Dir, ".probe-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), r.path())
}
