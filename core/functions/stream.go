package functions

// Streamed HTTP triggers (D123, D337). A runner with capabilities.http_stream
// serves HTTP itself (sdk/go/fnstream): the request goes to it as it arrives
// and the answer to the client as the function produces it, instead of whole
// messages through Invoke. Everything around it stays the same: which headers
// pass, the sandbox on Kild's origin, one invocation per call. Schedules,
// queue batches and the Test button still use Invoke.
//
// A call is sent a second time only when the runner says that it did not run
// it (its key changed, it lost the function, it was not listening) and all of
// the request body read so far is still here.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
)

var (
	SetStream = config.NewBool("functions.stream.enabled", true, config.GroupOf("Functions"),
		config.Desc("Streamed answers", "Pass HTTP requests and answers of functions on as they come, on runners that can (f/wasm): server-sent events and large downloads reach the client before the function ends. Off: whole requests and answers, up to functions.http.max_body."))
	SetStreamMaxBody = config.NewInt("functions.stream.max_body", 100<<20, config.UnitOf("B"), config.Range(1024, 1<<40), config.GroupOf("Functions"),
		config.Desc("Streamed request body limit", "The largest request body passed to a function that streams. It is not kept in memory. A streamed answer has no limit but the invocation's timeout."))
	setStreamReplay = config.NewInt("functions.stream.replay_bytes", 64<<10, config.UnitOf("B"), config.Range(0, 16<<20), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Replayed request body", "How much of a streamed request body is kept so that a call the runner did not start (it had just restarted) can be sent again. A longer body gets 503 then."))
	setStreamCall = config.NewDuration("functions.stream.runner_timeout", 20*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Runner answer timeout", "How long Kild waits for a runner to say where it serves streams, and for a streamed call's log lines. Keep it over the runner's start timeout (f/wasm: 15 s), so that calls wait while the runner restarts instead of getting 503."))
)

// statusClientGone is nginx's 499: the client left before there was an answer.
const statusClientGone = 499

// streamClient is the client of runner's endpoint. stale is one that turned
// out to be of no use any more (the runner restarted): another is made once,
// whoever asks first.
func (s *Service) streamClient(ctx context.Context, runner string, stale *fnstream.Client) (*fnstream.Client, error) {
	if v, ok := s.streams.Load(runner); ok && v != stale {
		return v.(*fnstream.Client), nil
	}
	asked := s.asking.DoChan(runner, func() (any, error) {
		rc, err := s.Client(runner)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setStreamCall.Get(s.Config, config.Instance)) // not only this caller waits
		defer cancel()
		res, err := rc.GetStreamEndpoint(ctx, connect.NewRequest(&functionv1.GetStreamEndpointRequest{}))
		if err != nil {
			return nil, fmt.Errorf("the runner %s does not take calls: %s", runner, msgOf(err))
		}
		cl := fnstream.New(res.Msg.Endpoint)
		if old, ok := s.streams.Swap(runner, cl); ok {
			old.(*fnstream.Client).Close() // running calls keep their connection
		}
		return cl, nil
	})
	select {
	case a := <-asked:
		if a.Err != nil {
			return nil, a.Err
		}
		return a.Val.(*fnstream.Client), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// streamRunner is the runner that streams the function's calls; "" when they go through Invoke.
func (s *Service) streamRunner(ctx context.Context, sp *Spec, r *domain.Resource) string {
	if sp.Tier != TierIsolate || !SetStream.Get(s.Config, config.Instance) {
		return ""
	}
	runner, err := s.Runner(ctx, nil, nil, r)
	if err != nil {
		return "" // Invoke says why
	}
	if caps, err := s.lastCaps(ctx, runner); err != nil || !caps.GetHttpStream() {
		return ""
	}
	return runner
}

// serveStream is ServeTrigger for a function whose runner streams.
func (s *Service) serveStream(w http.ResponseWriter, r *http.Request, runner string, d *domain.Deployment, snap *deploy.Snapshot, sp *Spec, c HTTPCall) {
	start := time.Now()
	limit := int64(SetStreamMaxBody.Get(s.Config, config.Instance))
	tooLarge := func() {
		WriteProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large",
			fmt.Sprintf("Requests to this function are limited to %d bytes. An admin can raise it: kild config set functions.stream.max_body %d", limit, limit*2))
	}
	if r.ContentLength > limit {
		tooLarge()
		return
	}
	chain := s.chain(snap.ProjectID, d.EnvironmentID)
	timeout := s.callTimeout(Request{}, sp, chain)
	h := triggerHeader(r, c)
	h.Del("Expect") // answered by the server in front of this handler
	trace := s.traceInvocation(snap.ProjectID, d.EnvironmentID, sp, h)
	inv := Invocation{ID: domain.NewID("inv"), FunctionID: d.ResourceID, DeploymentID: d.ID, Trigger: TriggerHTTP, Method: r.Method, Path: c.path(), At: start.UTC()}

	ctx, cancel := context.WithTimeout(r.Context(), timeout+s.maxWait(r.Context(), runner)+5*time.Second) // the runner enforces timeout; this is the backstop
	defer cancel()                                                                                        // stops the function when its answer is not wanted any more
	var body *replayBody
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		body = &replayBody{src: http.MaxBytesReader(w, r.Body, limit), keep: int64(setStreamReplay.Get(s.Config, config.Instance))}
		defer func() { _ = r.Body.Close() }()                // the transport may still be reading it, as in httputil.ReverseProxy
		_ = http.NewResponseController(w).EnableFullDuplex() // or HTTP/1 throws away what the function has yet to read when it begins to answer
	}
	out := r.Clone(ctx)
	out.Header = h
	u := *r.URL
	if u.Path != inv.Path { // under /fn/{id} or the invoke path: the function's own path has no escaped form to keep
		u.Path, u.RawPath = inv.Path, ""
	}
	out.URL = &u
	res, failed := s.streamCall(ctx, runner, d, out, body, fnstream.Call{FunctionID: d.ResourceID, InvocationID: inv.ID, Trigger: TriggerHTTP, Timeout: timeout})
	if body.over() {
		if res != nil {
			_ = res.Body.Close() // its answer is about a cut-off request
		}
		inv.Status, inv.Error = http.StatusRequestEntityTooLarge, fmt.Sprintf("The request body is over %d bytes (functions.stream.max_body)", limit)
		s.recordStream(r.Context(), runner, snap.ProjectID, d.EnvironmentID, &inv, trace, r.URL.RawQuery, start, nil)
		tooLarge()
		return
	}
	if failed != nil {
		if r.Context().Err() != nil {
			failed = &streamFailure{status: statusClientGone, detail: "the client left before the function answered"}
		}
		inv.Status, inv.Error, inv.Detail = failed.status, failed.err, failed.detail
		s.recordStream(r.Context(), runner, snap.ProjectID, d.EnvironmentID, &inv, trace, r.URL.RawQuery, start, failed.how)
		if failed.retry != "" {
			w.Header().Set("Retry-After", failed.retry)
		}
		if failed.err != "" {
			WriteProblem(w, failed.status, failed.code, failed.title, failed.err)
		}
		return
	}

	inv.Status = res.StatusCode
	head := http.Header{}
	for k, vs := range res.Header {
		if !strings.HasPrefix(k, fnstream.Prefix) {
			head[k] = vs
		}
	}
	answer := &Response{Invocation: Invocation{Status: res.StatusCode, DurationMs: time.Since(start).Milliseconds()}, Header: head,
		serverTiming: deploy.SetServerTiming.Get(s.Config, chain)}
	writeHead(w, answer, c, time.Since(start))
	if res.ContentLength >= 0 {
		w.Header()["Content-Length"] = []string{fmt.Sprint(res.ContentLength)}
	}
	w.WriteHeader(res.StatusCode)
	sent, werr, rerr := copyFlush(w, res.Body)
	_ = res.Body.Close()
	how, oerr := fnstream.Outcome(res)
	switch {
	case werr != nil || r.Context().Err() != nil:
		inv.Detail = fmt.Sprintf("the client left after %d bytes of the answer", sent)
	case ctx.Err() != nil:
		inv.Error = timedOut(timeout)
	case rerr != nil || oerr != nil:
		inv.Error = "The runner " + runner + " stopped while the function answered: try again; the component's log says why"
	case how.Error != "":
		inv.Error = how.Error
	}
	trace.answered(r.ContentLength, head, sent)
	broken := inv.Error != "" && sent != res.ContentLength // after a whole one, the client may already use the connection again; decided here, since recording takes inv over
	s.recordStream(r.Context(), runner, snap.ProjectID, d.EnvironmentID, &inv, trace, r.URL.RawQuery, start, how)
	if broken {
		panic(http.ErrAbortHandler) // the status is out: cutting the connection is how the client learns that the answer is not whole
	}
}

func timedOut(timeout time.Duration) string {
	return fmt.Sprintf("Timed out after %s: make it faster or raise its timeout (limits.timeoutMs)", timeout)
}

// streamFailure is why there is no answer of the function.
type streamFailure struct {
	status      int
	code, title string
	err, detail string
	retry       string                     // Retry-After, when the runner had no place for it
	how         *functionv1.InvokeResponse // what the runner says about the call, when it ran
}

// streamCall sends the request until the function took it. The answer's body is the caller's to close.
func (s *Service) streamCall(ctx context.Context, runner string, d *domain.Deployment, req *http.Request, body *replayBody, call fnstream.Call) (*http.Response, *streamFailure) {
	unreachable := func(err error) *streamFailure {
		return &streamFailure{status: http.StatusServiceUnavailable, code: "runner_unreachable", title: "The function's runner does not answer", err: sentence(err.Error())}
	}
	var stale *fnstream.Client
	var refetched, redeployed bool
	for {
		cl, err := s.streamClient(ctx, runner, stale)
		if ctx.Err() != nil {
			return nil, &streamFailure{status: http.StatusGatewayTimeout, code: "timeout", title: "The function took too long", err: timedOut(call.Timeout)}
		} else if err != nil {
			return nil, unreachable(err)
		}
		attempt, ok := body.attempt()
		if !ok {
			return nil, unreachable(fmt.Errorf("the runner %s restarted while the request was being sent, and too much of it was sent to do it again (functions.stream.replay_bytes): send the request again", runner))
		}
		req.Body = attempt
		res, err := cl.Do(ctx, req, call)
		again := false
		var unsendable *fnstream.UnsendableError
		switch {
		case errors.As(err, &unsendable):
			body.done()
			return nil, &streamFailure{status: unsendable.Status, code: "bad_request", title: "The function cannot take this request", err: sentence(unsendable.Why), how: &functionv1.InvokeResponse{}}
		case errors.Is(err, fnstream.ErrUnreachable) && !refetched:
			stale, refetched, again = cl, true, true
		case ctx.Err() != nil:
			body.done()
			return nil, &streamFailure{status: http.StatusGatewayTimeout, code: "timeout", title: "The function took too long", err: timedOut(call.Timeout)}
		case err != nil:
			body.done()
			return nil, unreachable(fmt.Errorf("the runner %s stopped while the function ran, or is not reachable (%w): try again; the component's log says why", runner, err))
		}
		if again {
			body.done()
			continue
		}
		word := fnstream.Refused(res)
		if word == "" {
			return res, nil
		}
		// The runner answered in the function's place.
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20)) // the result comes after it
		how, oerr := fnstream.Outcome(res)
		_ = res.Body.Close()
		body.done()
		why := dataapi.Mask(how.GetError())
		if oerr != nil {
			why = oerr.Error()
		}
		switch {
		case word == fnstream.Unauthorized && !refetched:
			stale, refetched = cl, true // it restarted, with another key
			continue
		case word == fnstream.NotFound && !redeployed:
			redeployed = true
			s.Logs(d.ResourceID, d.ID, "system", "The runner "+runner+" did not have this deployment: deploying it there again")
			if err := s.Redeploy(ctx, d); err != nil {
				return nil, unreachable(fmt.Errorf("the runner %s lost this function and deploying it again failed: %w. Redeploy it from its editor", runner, err))
			}
			continue
		}
		f := &streamFailure{status: res.StatusCode, code: "function_failed", title: "The function did not answer", err: sentence(why), how: how}
		switch word {
		case fnstream.Busy:
			f.code, f.title, f.retry = "too_many", "Too many invocations at once", res.Header.Get("Retry-After")
		case fnstream.Timeout:
			f.code, f.title = "timeout", "The function took too long"
		case fnstream.Unauthorized, fnstream.NotFound:
			f.status, f.code, f.title = http.StatusServiceUnavailable, "runner_unreachable", "The function's runner does not answer"
		}
		return nil, f
	}
}

// recordStream records a streamed call, and inv is its own from then on. Its log lines are fetched after the
// client has its answer.
func (s *Service) recordStream(ctx context.Context, runner, projectID, envID string, inv *Invocation, trace *invSpan, query string, start time.Time, how *functionv1.InvokeResponse) {
	inv.DurationMs, inv.Fuel = time.Since(start).Milliseconds(), how.GetUsage().GetFuel()
	if inv.Error == "" && inv.Status >= 500 {
		inv.Error = fmt.Sprintf("The function answered %d %s; its logs say why", inv.Status, http.StatusText(inv.Status))
	}
	s.endInvocation(trace, projectID, envID, inv.DeploymentID, inv, query)
	ctx = context.WithoutCancel(ctx)
	lines := int(how.GetUsage().GetLogLines())
	gone := how == nil && inv.Status != http.StatusRequestEntityTooLarge // cut short: it may have printed something
	if lines == 0 && !gone {
		s.finish(ctx, envID, inv)
		return
	}
	s.late.Go(func() {
		s.streamLogs(ctx, runner, inv, lines)
		s.finish(ctx, envID, inv)
	})
}

func (s *Service) streamLogs(ctx context.Context, runner string, inv *Invocation, lines int) {
	c, err := s.Client(runner)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, setStreamCall.Get(s.Config, config.Instance))
	defer cancel()
	res, err := c.Logs(ctx, connect.NewRequest(&functionv1.LogsRequest{FunctionId: inv.FunctionID, InvocationId: inv.ID, Limit: uint32(lines)})) //nolint:gosec // the runner's own count
	if err != nil {
		s.Log.Warn("read a streamed invocation's log lines", "runner", runner, "function", inv.FunctionID, "err", err)
		return
	}
	inv.addLogs(res.Msg.Lines)
}

// copyFlush copies src to w and sends every piece at once.
func copyFlush(w http.ResponseWriter, src io.Reader) (n int64, werr, rerr error) {
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err, nil
	}
	buf := make([]byte, 32<<10)
	for {
		k, err := src.Read(buf)
		if k > 0 {
			m, werr := w.Write(buf[:k])
			n += int64(m)
			if werr == nil {
				if werr = rc.Flush(); errors.Is(werr, http.ErrNotSupported) {
					werr = nil
				}
			}
			if werr != nil {
				return n, werr, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return n, nil, nil
		}
		if err != nil {
			return n, nil, err
		}
	}
}

// replayBody is a request body that can be sent again as long as no more than
// keep bytes of it were read. A nil one is no body.
type replayBody struct {
	mu     sync.Mutex // held while src is read
	src    io.Reader
	keep   int64
	buf    []byte // all that was read of src, until it is more than keep
	read   int64  // how much was read of src
	err    error  // how src ended
	lost   atomic.Bool
	tooBig atomic.Bool
	cur    *bodyAttempt
}

// bodyAttempt is the body for one try. The transport may still be reading for
// an older one when the next begins: what that reads is kept for the next.
type bodyAttempt struct {
	b    *replayBody
	pos  int64
	over atomic.Bool
}

var errNotKept = errors.New("the request body cannot be sent again")

// attempt is the body from its start; ok is false when that is gone.
func (b *replayBody) attempt() (_ io.ReadCloser, ok bool) {
	if b == nil {
		return http.NoBody, true
	}
	if b.lost.Load() {
		return nil, false
	}
	b.cur = &bodyAttempt{b: b}
	return b.cur, true
}

// done ends the current try.
func (b *replayBody) done() {
	if b != nil && b.cur != nil {
		b.cur.over.Store(true)
	}
}

// over reports a body over its limit (http.MaxBytesReader).
func (b *replayBody) over() bool { return b != nil && b.tooBig.Load() }

// Close ends the try; the client's body is not closed with it.
func (a *bodyAttempt) Close() error {
	a.over.Store(true)
	return nil
}

func (a *bodyAttempt) Read(p []byte) (int, error) {
	b := a.b
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case a.over.Load():
		return 0, http.ErrBodyReadAfterClose
	case a.pos < int64(len(b.buf)):
		n := copy(p, b.buf[a.pos:])
		a.pos += int64(n)
		return n, nil
	case a.pos != b.read: // an older try read on, past what is kept
		return 0, errNotKept
	case b.err != nil:
		return 0, b.err
	}
	n, err := b.src.Read(p)
	b.read, a.pos, b.err = b.read+int64(n), a.pos+int64(n), err
	if b.read > b.keep {
		b.lost.Store(true)
		b.buf = nil
	} else {
		b.buf = append(b.buf, p[:n]...)
	}
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		b.tooBig.Store(true)
	}
	return n, err
}
