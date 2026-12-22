package functions

// The development copy (D122): the function editor (VS Code for the Web,
// core/fneditor) tests the code a user is still editing, not the deployed
// version. Either way the copy runs under DevID(id) and its invocations are
// recorded on the real function as tests (detail "development version").
//
//   - Isolate runners (f/deno, f/workerd): each test deploys that code on the
//     runner next to the real one, with the serving deployment's variables,
//     and invokes it there. The reconciler leaves it on the runner for
//     functions.editor.dev_idle after its last test, then removes it like
//     any function nothing deploys.
//   - Process runners (f/source, f/oci) build a container per version, so a
//     test cannot start one on the spot: DevStart (devproc.go) deploys the
//     working copy through the deploy engine as the resource DevID(id), which
//     is not in the document; the client follows its build (DevStatus, its
//     logs under DevID(id)) and tests it once it runs. The reconciler gives
//     it no schedules or queue consumers, aborts it when it is not running
//     after functions.editor.dev_start_timeout and tears it down after
//     functions.editor.dev_idle without a test or a watcher.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// SetDevIdle is how long a development copy stays on its runner after its last test.
var SetDevIdle = config.NewDuration("functions.editor.dev_idle", 10*time.Minute, config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.GroupOf("Functions"),
	config.Desc("Development copy lifetime", "Testing a function's unsaved code in the editor runs it as a development copy on the runner, next to the deployed one. It is removed this long after its last test (the next test starts it again, cold)."))

// devSuffix marks a development copy's function id on a runner (runners keep [A-Za-z0-9_-] in ids).
const devSuffix = "-dev"

// DevID is the runner function id of resID's development copy.
func DevID(resID string) string { return resID + devSuffix }

var devSeen sync.Map // runner function id → time.Time of its last test

// keepDev: fid is a development copy tested within functions.editor.dev_idle (the reconciler keeps it).
func (s *Service) keepDev(fid string) bool {
	at, ok := devSeen.Load(fid)
	return ok && time.Since(at.(time.Time)) < SetDevIdle.Get(s.Config, config.Instance)
}

// devVersion names what a development copy runs: its spec and variables, so a change of either redeploys it.
func devVersion(r *domain.Resource, env map[string]string) string {
	h := sha256.New()
	b, _ := json.Marshal(Of(r))
	h.Write(b)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "\x00%s=%s", k, env[k]) // hash writes never fail
	}
	return "dev-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// DevInvoke runs r (the function resID with its spec replaced by the code
// being edited, runner binding set) once as its development copy on runner,
// with the variables of the serving deployment (none when it never deployed),
// records the invocation as a test of resID and publishes it. On a process
// runner it invokes the running development copy of r (DevStart), or answers
// a *DevNotReady when there is none of this version.
func (s *Service) DevInvoke(ctx context.Context, projectID, envID, resID, runner string, r *domain.Resource, req Request) (*Response, error) {
	sp := Of(r)
	if sp.Tier != TierIsolate {
		return s.devInvokeProcess(ctx, projectID, envID, resID, r, req)
	}
	var env map[string]string
	if d, _, err := s.Serving(ctx, envID, resID); err == nil {
		if env, err = s.Engine.RunEnv(ctx, d); err != nil {
			return nil, fmt.Errorf("read the deployed function's variables for the development copy: %w", err)
		}
	}
	devID := DevID(resID)
	caps, err := s.Capabilities(ctx, runner)
	if err != nil {
		return nil, err
	}
	if err := checkRunner(caps, sp); err != nil {
		return nil, err
	}
	if r, err = s.compiledCopy(ctx, caps, projectID, envID, resID, r); err != nil {
		return nil, err
	}
	sp = Of(r)
	version := devVersion(r, env)
	if !caps.GetArtifacts() {
		env = s.telemetryEnv(projectID, envID, resID, "", r.Name, sp, env) // under the function's own identity: its traces and logs
	}
	m, path, err := s.manifest(ctx, caps, projectID, envID, devID, version, r, env)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	m.Name += " (development)"
	m.TriggerToken = s.Token(envID, resID) // the function checks the same token as when deployed
	c, err := s.Client(runner)
	if err != nil {
		return nil, err
	}
	deployIt := func() error {
		_, err := s.deployOn(ctx, runner, m, sp.Artifact, path)
		if err == nil || errors.Is(err, store.ErrInvalid) {
			return err
		}
		return explain(runner, err)
	}
	devSeen.Store(devID, time.Now())
	if err := deployIt(); err != nil {
		return nil, err
	}
	timeout := s.devTimeout(projectID, envID, sp, req)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	trig := functionv1.Trigger_TRIGGER_HTTP
	if req.Trigger == TriggerSchedule || req.Trigger == TriggerQueue {
		req.Header.Set("x-kild-trigger", req.Trigger)
		req.Header.Set("x-kild-trigger-token", m.TriggerToken)
		trig = map[string]functionv1.Trigger{TriggerSchedule: functionv1.Trigger_TRIGGER_SCHEDULE, TriggerQueue: functionv1.Trigger_TRIGGER_QUEUE}[req.Trigger]
	}
	hr := &functionv1.HttpRequest{Method: req.Method, Path: req.Path, Query: req.Query, Body: req.Body}
	for k, vs := range req.Header {
		for _, v := range vs {
			hr.Headers = append(hr.Headers, &functionv1.Header{Name: k, Value: v})
		}
	}
	trace := s.traceInvocation(projectID, envID, sp, req.Header)
	in := &functionv1.InvokeRequest{FunctionId: devID, InvocationId: domain.NewID("inv"), Trigger: trig, Request: hr,
		TimeoutMs: uint32(timeout.Milliseconds()), Traceparent: req.Header.Get("traceparent")} //nolint:gosec // bounded by max_timeout
	limit := timeout + s.maxWait(ctx, runner) + 5*time.Second
	call := func() (*connect.Response[functionv1.InvokeResponse], error) {
		cctx, cancel := context.WithTimeout(ctx, limit) // the runner enforces timeout; this is the backstop
		defer cancel()
		return c.Invoke(cctx, connect.NewRequest(in))
	}
	start := time.Now()
	out, err := call()
	if connect.CodeOf(err) == connect.CodeNotFound { // removed between deploy and call (a reconcile): once more
		if err = deployIt(); err == nil {
			out, err = call()
		}
	}
	res := &Response{Header: http.Header{}}
	switch {
	case connect.CodeOf(err) == connect.CodeResourceExhausted:
		res.Status, res.Error = http.StatusTooManyRequests, "Too many invocations at once: "+msgOf(err)+". Raise limits.concurrency, or retry later"
	case connect.CodeOf(err) == connect.CodeDeadlineExceeded:
		res.Status, res.Error = http.StatusGatewayTimeout, fmt.Sprintf("Timed out after %s: make it faster or raise its timeout (limits.timeoutMs)", timeout)
	case err != nil:
		res.Error = fmt.Sprintf("the runner %s could not run the development copy: %v", runner, err)
	default:
		res.Status, res.DurationMs, res.Error, res.Body = int(out.Msg.Status), int64(out.Msg.DurationMs), out.Msg.Error, out.Msg.Body
		for _, h := range out.Msg.Headers {
			res.Header.Add(h.Name, h.Value)
		}
		res.addLogs(out.Msg.Logs)
	}
	s.devRecord(ctx, projectID, envID, resID, req, res, start, trace)
	return res, nil
}

// devTimeout is how long a development copy's invocation may run.
func (s *Service) devTimeout(projectID, envID string, sp *Spec, req Request) time.Duration {
	timeout := req.Timeout
	if timeout <= 0 && sp.Limits.TimeoutMs > 0 {
		timeout = time.Duration(sp.Limits.TimeoutMs) * time.Millisecond
	}
	if timeout <= 0 {
		timeout = SetTimeout.Get(s.Config, s.chain(projectID, envID))
	}
	return min(timeout, SetMaxTimeout.Get(s.Config, config.Instance))
}

// devRecord records and publishes a development copy's invocation as a test of resID.
func (s *Service) devRecord(ctx context.Context, projectID, envID, resID string, req Request, res *Response, start time.Time, trace *invSpan) {
	detail := "development version"
	if req.Detail != "" {
		detail += ": " + req.Detail
	}
	res.ID, res.FunctionID, res.Trigger, res.Method, res.Path, res.At, res.Detail = domain.NewID("inv"), resID, TriggerTest, req.Method, req.Path, start.UTC(), detail
	if res.DurationMs == 0 {
		res.DurationMs = time.Since(start).Milliseconds()
	}
	if res.Error == "" && res.Status >= 500 {
		res.Error = fmt.Sprintf("The function answered %d %s; its logs say why", res.Status, http.StatusText(res.Status))
	}
	s.endInvocation(trace, projectID, envID, "", &res.Invocation, req.Query)
	s.finish(ctx, envID, &res.Invocation)
	res.maskAnswer()
}

// DevLogs is the runner's own log of resID's development copy (empty when it has none).
func (s *Service) DevLogs(ctx context.Context, runner, resID string, after uint64) ([]*functionv1.LogLine, uint64, error) {
	c, err := s.Client(runner)
	if err != nil {
		return nil, after, err
	}
	res, err := c.Logs(ctx, connect.NewRequest(&functionv1.LogsRequest{FunctionId: DevID(resID), AfterSeq: after}))
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeFailedPrecondition:
		return []*functionv1.LogLine{}, after, nil
	}
	if err != nil {
		return nil, after, explain(runner, err)
	}
	return res.Msg.Lines, res.Msg.NextSeq, nil
}
