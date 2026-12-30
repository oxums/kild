package functions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Triggers as they appear in records, events and the x-kild-trigger header.
const (
	TriggerHTTP     = "http"
	TriggerSchedule = "schedule"
	TriggerQueue    = "queue"
	TriggerTest     = "test"     // the editor's Test button: an HTTP request, always recorded
	TriggerWorkflow = "workflow" // a step of a workflow (workflow.go)
)

// RecordKind is the store record kind of invocations (scope "resource").
const RecordKind = "function.invocation"

// EventInvocation is the ephemeral event of each invocation on env.<id>.
const EventInvocation = "function.invocation"

// Request is one invocation.
type Request struct {
	Trigger string
	Method  string
	Path    string // starts with /
	Query   string
	Header  http.Header
	Body    []byte
	Timeout time.Duration // 0: the function's limit, else functions.invoke.timeout
	Detail  string        // recorded: the schedule, or the queue and batch size

	// For workflow.go. wait: it begins within this time after the runner has it, or never.
	open func(ctx context.Context, r *functionv1.HttpRequest, wait time.Duration) (context.Context, error)
	wait time.Duration
}

// Invocation is a finished invocation, as recorded and published.
type Invocation struct {
	ID           string    `json:"id"`
	FunctionID   string    `json:"functionId"`
	DeploymentID string    `json:"deploymentId,omitempty"`
	Trigger      string    `json:"trigger" enum:"http,schedule,queue,test,workflow"`
	Method       string    `json:"method,omitempty"`
	Path         string    `json:"path,omitempty"`
	Status       int       `json:"status" doc:"HTTP status the function answered; 0 when it could not be reached."`
	DurationMs   int64     `json:"durationMs"`
	Error        string    `json:"error,omitempty" doc:"Why it failed, and what to do."`
	Logs         []string  `json:"logs,omitempty" doc:"Its first log lines (functions.invocations.log_lines)."`
	Detail       string    `json:"detail,omitempty" doc:"Schedule: the cron expression; queue: the queue and message count; WebSocket: its messages and close."`
	TraceID      string    `json:"traceId,omitempty" doc:"Its trace (W3C trace id, 32 hex) when it was traced (functions.telemetry.*): open it in Traces."`
	SpanID       string    `json:"spanId,omitempty" doc:"Kild's span of the invocation in that trace."`
	Fuel         uint64    `json:"fuel,omitempty" doc:"WebAssembly instructions it ran, when the function counts them (limits.fuel)."`
	At           time.Time `json:"at"`
	// WebSocket is set for a WebSocket session (status 101): one invocation from handshake to close.
	WebSocket *SocketStats `json:"websocket,omitempty"`

	lines []LogLine // Logs with each line's level, trace and attributes, when the runner tagged them
}

// LogLine is one line a function printed, with what its tag said (D130).
type LogLine struct {
	Text, Level     string
	TraceID, SpanID string
	Attrs           map[string]string
}

// Response is what the function answered.
type Response struct {
	Invocation
	Header http.Header
	Body   []byte

	// RetryAfter is set only when the runner had no place for the call and never ran it: it may be made again.
	RetryAfter time.Duration

	serverTiming bool // the answer carries Server-Timing kild-fn and kild-gw (net.server_timing)
}

func (s *Service) chain(projectID, envID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}}
}

// Serving is the function's serving deployment and its spec, shared and
// read-only: kept for functions.gateway.serving_cache_ttl (D168).
func (s *Service) Serving(ctx context.Context, envID, resID string) (*domain.Deployment, *deploy.Snapshot, error) {
	ttl := SetServingCacheTTL.Get(s.Config, config.Instance)
	key := envID + "/" + resID
	var gen uint64
	if ttl > 0 {
		e, g, ok := s.srv.get(key, ttl)
		if ok {
			return e.d, e.snap, nil
		}
		gen = g
	}
	serving, err := s.Store.ServingDeployments(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	d := serving[resID]
	if d == nil {
		if p, err := s.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, States: []domain.DeploymentState{domain.DeployPaused}}, store.Page{Limit: 1}); err == nil && len(p.Items) > 0 {
			return nil, nil, fmt.Errorf("%w: %v", store.ErrConflict, ErrPaused)
		}
		return nil, nil, fmt.Errorf("%w: %v", store.ErrConflict, ErrNotDeployed)
	}
	snap := deploy.ReadSnapshot(d)
	if snap.Resource == nil || snap.Resource.Kind != domain.KindFunction {
		return nil, nil, fmt.Errorf("%w: resource %s is not a function", store.ErrInvalid, resID)
	}
	if ttl > 0 {
		s.srv.put(key, gen, servingEntry{d: d, snap: &snap, at: time.Now()}, ttl)
	}
	return d, &snap, nil
}

// Invoke runs the function once, records the invocation and publishes it.
// The error is for the caller's own trouble (not deployed); a function that
// fails or cannot be reached answers a Response with Error set.
func (s *Service) Invoke(ctx context.Context, envID, resID string, req Request) (*Response, error) {
	d, snap, err := s.Serving(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	res, _ := s.invokeOn(ctx, d, snap, req, nil) // the error is in res
	return res, nil
}

// invokeOn runs deployment d once. own sends the request to a function that has a container of its own; nil: as usual.
func (s *Service) invokeOn(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, req Request, own func(ctx context.Context, h http.Header) (*Response, error)) (*Response, error) {
	envID, resID := d.EnvironmentID, d.ResourceID
	sp := Of(snap.Resource)
	timeout := s.callTimeout(req, sp, s.chain(snap.ProjectID, envID))
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if req.Trigger == TriggerSchedule || req.Trigger == TriggerQueue {
		req.Header.Set("x-kild-trigger", req.Trigger)
		req.Header.Set("x-kild-trigger-token", s.Token(envID, resID))
	}
	trace := s.traceInvocation(snap.ProjectID, envID, sp, req.Header)
	start := time.Now()
	var res *Response
	var err error
	switch {
	case sp.Tier == TierIsolate:
		res, err = s.invokeIsolate(ctx, d, snap, req, timeout)
	case own != nil:
		res, err = own(ctx, req.Header)
	default:
		res, err = s.invokeProcess(ctx, d, snap, req, timeout)
	}
	if errors.As(err, new(unmade)) { // nothing was sent, so there was no invocation
		return nil, err
	}
	if err != nil {
		res = &Response{Invocation: Invocation{Error: err.Error()}}
	}
	res.ID, res.FunctionID, res.DeploymentID, res.Trigger = domain.NewID("inv"), resID, d.ID, req.Trigger
	res.Method, res.Path, res.At, res.Detail = req.Method, req.Path, start.UTC(), req.Detail
	if res.DurationMs == 0 {
		res.DurationMs = time.Since(start).Milliseconds()
	}
	if res.Error == "" && res.Status >= 500 {
		res.Error = fmt.Sprintf("The function answered %d %s; its logs say why", res.Status, http.StatusText(res.Status))
	}
	trace.answered(int64(len(req.Body)), res.Header, int64(len(res.Body)))
	s.endInvocation(trace, snap.ProjectID, envID, d.ID, &res.Invocation, req.Query)
	s.finish(ctx, envID, &res.Invocation)
	if req.Trigger == TriggerTest {
		res.maskAnswer()
	}
	res.serverTiming = deploy.SetServerTiming.Get(s.Config, s.chain(snap.ProjectID, envID))
	return res, err
}

// callTimeout is one call's limit: the request's, the function's, else functions.invoke.timeout, up to functions.invoke.max_timeout.
func (s *Service) callTimeout(req Request, sp *Spec, chain config.Chain) time.Duration {
	timeout := req.Timeout
	if timeout <= 0 && sp.Limits.TimeoutMs > 0 {
		timeout = time.Duration(sp.Limits.TimeoutMs) * time.Millisecond
	}
	if timeout <= 0 {
		timeout = SetTimeout.Get(s.Config, chain)
	}
	return min(timeout, SetMaxTimeout.Get(s.Config, config.Instance))
}

// runnerHeaders are a call's headers for a runner, with the Host the function is to see: the name
// it was called at, else (a test, a schedule, a queue) its first domain.
func runnerHeaders(h http.Header, r *domain.Resource) []*functionv1.Header {
	host := h.Get("X-Forwarded-Host")
	for _, d := range deploy.FunctionHosts(&deploy.Snapshot{Resource: r}) {
		if host == "" && !strings.Contains(d, "*") {
			host = d
		}
	}
	out := []*functionv1.Header{{Name: "Host", Value: cmp.Or(host, "localhost")}}
	for k, vs := range h {
		if k == "Host" {
			continue
		}
		for _, v := range vs {
			out = append(out, &functionv1.Header{Name: k, Value: v})
		}
	}
	return out
}

func (s *Service) invokeIsolate(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, req Request, timeout time.Duration) (*Response, error) {
	runner, err := s.Runner(ctx, nil, nil, snap.Resource)
	if err != nil {
		return nil, err
	}
	c, err := s.Client(runner)
	if err != nil {
		return nil, err
	}
	hr := &functionv1.HttpRequest{Method: req.Method, Path: req.Path, Query: req.Query, Body: req.Body, Headers: runnerHeaders(req.Header, snap.Resource)}
	trig := map[string]functionv1.Trigger{TriggerSchedule: functionv1.Trigger_TRIGGER_SCHEDULE, TriggerQueue: functionv1.Trigger_TRIGGER_QUEUE}[req.Trigger]
	if trig == functionv1.Trigger_TRIGGER_UNSPECIFIED {
		trig = functionv1.Trigger_TRIGGER_HTTP
	}
	in := &functionv1.InvokeRequest{FunctionId: runnerID(d), InvocationId: domain.NewID("inv"), Trigger: trig, Request: hr,
		TimeoutMs: uint32(timeout.Milliseconds()), WaitMs: uint32(req.wait.Milliseconds()), Traceparent: req.Header.Get("traceparent")} //nolint:gosec // bounded by max_timeout, and minutes
	wait := req.wait + s.maxWait(ctx, runner)
	limit := timeout + wait + 5*time.Second
	call := func() (*connect.Response[functionv1.InvokeResponse], error) {
		cctx, end := context.WithCancel(ctx)
		defer end()
		if req.open != nil { // it may have to wait, which is not the function's time
			var err error
			if cctx, err = req.open(cctx, hr, wait); err != nil {
				return nil, err
			}
		}
		cctx, cancel := context.WithTimeout(cctx, limit) // the runner enforces timeout; this is the backstop
		defer cancel()
		return c.Invoke(cctx, connect.NewRequest(in))
	}
	out, err := call()
	if connect.CodeOf(err) == connect.CodeNotFound { // the runner lost it: put the serving deployment back, once
		s.Logs(d.ResourceID, d.ID, "system", "The runner "+runner+" did not have this deployment: deploying it there again")
		if rerr := s.Redeploy(ctx, d); rerr != nil {
			return nil, fmt.Errorf("the runner %s lost this function and deploying it again failed: %v. Redeploy it from its editor", runner, rerr)
		}
		out, err = call()
	}
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeResourceExhausted:
			return &Response{Invocation: Invocation{Status: http.StatusTooManyRequests, Error: "Too many invocations at once: " + msgOf(err) + ". Raise limits.concurrency, or retry later"}}, nil
		case connect.CodeDeadlineExceeded:
			return &Response{Invocation: Invocation{Status: http.StatusGatewayTimeout, Error: fmt.Sprintf("Timed out after %s: make it faster or raise its timeout (limits.timeoutMs)", timeout)}}, nil
		}
		return nil, fmt.Errorf("the runner %s could not run it: %w", runner, err)
	}
	m := out.Msg
	res := &Response{Invocation: Invocation{Status: int(m.Status), DurationMs: int64(m.DurationMs), Error: m.Error, Fuel: m.GetUsage().GetFuel()}, Header: http.Header{}, Body: m.Body,
		RetryAfter: time.Duration(m.RetryAfterMs) * time.Millisecond}
	if res.RetryAfter > 0 {
		res.Header.Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
	}
	for _, h := range m.Headers {
		res.Header.Add(h.Name, h.Value)
	}
	res.addLogs(m.Logs)
	return res, nil
}

// addLogs keeps a runner's output lines with their tags.
func (inv *Invocation) addLogs(ls []*functionv1.LogLine) {
	maskLines(ls)
	for _, l := range ls {
		inv.Logs = append(inv.Logs, l.Text)
		inv.lines = append(inv.lines, LogLine{Text: l.Text, Level: l.Level, TraceID: l.TraceId, SpanID: l.SpanId, Attrs: l.Attrs})
	}
}

func (s *Service) invokeProcess(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, req Request, timeout time.Duration) (*Response, error) {
	if d.State == domain.DeploySleeping {
		woke, err := s.Engine.WakeResource(ctx, d.EnvironmentID, d.ResourceID)
		if err != nil {
			return nil, fmt.Errorf("could not wake the function: %v", err)
		}
		d = woke
	}
	ep, err := s.Engine.Endpoint(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("the function's container is not reachable: %v", err)
	}
	port := snap.Port
	if port == 0 {
		port = 8080
	}
	u := url.URL{Scheme: "http", Host: ep.IP + ":" + strconv.Itoa(port), Path: req.Path, RawQuery: req.Query}
	target, err := ep.Reach(u.String())
	if err != nil {
		return nil, fmt.Errorf("the function's container is not reachable: %v", err)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	method := req.Method
	if method == "" {
		method = http.MethodPost
	}
	hr, err := http.NewRequestWithContext(cctx, method, target, bytes.NewReader(req.Body))
	if err != nil {
		return nil, err
	}
	hr.Header = req.Header.Clone()
	start := time.Now()
	timedOut := &Response{Invocation: Invocation{Status: http.StatusGatewayTimeout, Error: fmt.Sprintf("Timed out after %s: make it faster or raise its timeout (limits.timeoutMs)", timeout)}}
	resp, err := s.HTTP.Do(hr)
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return timedOut, nil
		}
		return nil, fmt.Errorf("the function did not answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readLimited(resp.Body, SetMaxBody.Get(s.Config, config.Instance))
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return timedOut, nil
		}
		return &Response{Invocation: Invocation{Status: http.StatusBadGateway, Error: "The function's response is " + err.Error()}}, nil
	}
	return &Response{Invocation: Invocation{Status: resp.StatusCode, DurationMs: time.Since(start).Milliseconds()}, Header: resp.Header, Body: body}, nil
}

// finish keeps the invocation (rate-limited for plain HTTP), publishes it and logs it.
func (s *Service) finish(ctx context.Context, envID string, inv *Invocation) {
	inv.Error = dataapi.Mask(inv.Error)
	if n := SetLogLines.Get(s.Config, config.Instance); len(inv.Logs) > n {
		inv.Logs = inv.Logs[:n]
		inv.lines = inv.lines[:min(n, len(inv.lines))]
	}
	line := fmt.Sprintf("%s %s %s → %d in %d ms", strings.ToUpper(inv.Trigger), inv.Method, inv.Path, inv.Status, inv.DurationMs)
	if inv.Trigger != TriggerHTTP && inv.Trigger != TriggerTest {
		line = fmt.Sprintf("%s %s → %d in %d ms", inv.Trigger, inv.Detail, inv.Status, inv.DurationMs)
	} else if inv.WebSocket != nil {
		line += " (" + inv.Detail + ")"
	}
	if inv.Error != "" {
		line += ": " + inv.Error
	}
	stream := "function"
	if inv.Error != "" {
		stream = "stderr"
	}
	if s.LogLines != nil {
		lines := inv.lines
		if len(lines) != len(inv.Logs) { // untagged (a process runner): the texts as they are
			lines = make([]LogLine, len(inv.Logs))
			for i, t := range inv.Logs {
				lines[i] = LogLine{Text: t}
			}
		}
		level := ""
		if inv.Error != "" {
			level = "error"
		}
		s.LogLines(inv.FunctionID, inv.DeploymentID, stream, append(lines, LogLine{Text: line, Level: level, TraceID: inv.TraceID, SpanID: inv.SpanID}))
	} else {
		s.Logs(inv.FunctionID, inv.DeploymentID, stream, append(inv.Logs, line)...)
	}
	if inv.Trigger != TriggerTest {
		s.count(inv.FunctionID, envID, inv.Error != "" || inv.Status >= 500, inv.Trigger == TriggerHTTP)
	}
	s.Publish(domain.Event{Topic: domain.TopicEnv(envID), Kind: EventInvocation, SubjectID: inv.FunctionID, Time: inv.At, Data: inv})
	if inv.Trigger == TriggerHTTP && inv.Error == "" && !s.allow(inv.FunctionID) {
		return
	}
	data, _ := json.Marshal(inv)
	// After the answer (D168); a test run before it, as the editor lists it right away.
	s.keep(ctx, &store.Record{Kind: RecordKind, ID: inv.ID, Scope: "resource", ScopeID: inv.FunctionID, Data: data}, inv.Trigger == TriggerTest)
}

// allow is the per-function rate limit of recorded HTTP invocations.
func (s *Service) allow(fid string) bool {
	limit := SetRecordRate.Get(s.Config, config.Instance)
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.rate[fid]
	if w == nil || w.sec != now {
		if len(s.rate) > 10_000 {
			clear(s.rate)
		}
		w = &window{sec: now}
		s.rate[fid] = w
	}
	w.n++
	return w.n <= limit
}

// Invocations lists a function's recorded invocations, newest first.
func (s *Service) Invocations(ctx context.Context, resID string, p store.Page) (store.List[*Invocation], error) {
	l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Scope: "resource", ScopeIDs: []string{resID}, Newest: true}, p)
	if err != nil {
		return store.List[*Invocation]{}, err
	}
	out := store.List[*Invocation]{Next: l.Next, Items: make([]*Invocation, 0, len(l.Items))}
	for _, r := range l.Items {
		var inv Invocation
		if json.Unmarshal(r.Data, &inv) == nil {
			out.Items = append(out.Items, &inv)
		}
	}
	return out, nil
}

// StripTriggerHeaders removes the headers only Kild may send, from a request
// that came from outside.
func StripTriggerHeaders(h http.Header) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-kild-") {
			delete(h, k)
		}
	}
}

// cloudEvent sets the CloudEvents binary-mode headers of a delivery.
func cloudEvent(h http.Header, typ, source, id string, at time.Time) {
	h.Set("ce-specversion", "1.0")
	h.Set("ce-type", typ)
	h.Set("ce-source", source)
	h.Set("ce-id", id)
	h.Set("ce-time", at.UTC().Format(time.RFC3339Nano))
	h.Set("content-type", "application/json")
}
