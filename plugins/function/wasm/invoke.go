package wasm

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
)

// answerGrace is how much longer than the call's timeout Kild waits for the
// runner, which enforces the timeout itself. It is less than the core's own
// grace (5 s), so that the message is the runner's.
const answerGrace = 3 * time.Second

func unavailable(format string, a ...any) error {
	return connect.NewError(connect.CodeUnavailable, fmt.Errorf(format, a...))
}

func notDeployed(id string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner: deploy it first", id))
}

const quarantined = "the runner process stopped while it loaded this version of the function, so the version is not loaded again, to keep the other functions running. " +
	"Deploy the function again to try once more; if it stops the runner again, build the component with a current toolchain, update f-wasm, and report it with the .wasm file"

// process is the one that takes calls, waited for up to startTimeoutMs. When
// the last start failed it has another one tried at once.
func (r *Runner) process(ctx context.Context) (*proc, error) {
	limit := ms(r.settings().StartTimeoutMs)
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r.mu.Lock()
	before := r.attempts
	if r.cur == nil && r.startErr != nil {
		r.wake()
	}
	r.mu.Unlock()
	var p *proc
	var why error
	err := r.until(wctx, func() bool {
		p = r.cur
		if p == nil && r.attempts > before {
			why = r.startErr
		}
		return p != nil || why != nil
	})
	switch {
	case p != nil:
		return p, nil
	case why != nil:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the function runner does not run: %w", why))
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	return nil, r.slow(err, limit)
}

func (r *Runner) slow(err error, limit time.Duration) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	return unavailable("the function runner is starting and was not ready within %s (startTimeoutMs in the runner's settings): try again shortly; the component's log says what it is doing", limit)
}

// take is the process that runs function id, held until release. not is one
// that turned out not to listen any more.
func (r *Runner) take(ctx context.Context, id string, not *proc) (p *proc, timeout time.Duration, err error) {
	limit := ms(r.settings().StartTimeoutMs)
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	werr := r.until(wctx, func() bool {
		f, cur := r.fns[id], r.cur
		switch {
		case f == nil:
			err = notDeployed(id)
		case cur == nil && r.startErr != nil:
			err = unavailable("the function runner does not run: %w", r.startErr)
		case cur == nil || cur == not:
			return false
		case cur.loaded[id] != "":
			s, _ := r.spec(f.m)
			p, timeout = cur, ms(s.TimeoutMs)
			p.calls++
		case f.bad == codeOf(f.m):
			err = unavailable("%s", quarantined)
		case cur.failed[id].why != "":
			err = unavailable("the function does not load: %s", cur.failed[id].why)
		default:
			return false // its turn comes
		}
		return true
	})
	if werr != nil && ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if werr != nil {
		return nil, 0, r.slow(werr, limit)
	}
	return p, timeout, err
}

// invoke makes a buffered call.
func (r *Runner) invoke(ctx context.Context, req *functionv1.InvokeRequest, newID func() string) (*functionv1.InvokeResponse, error) {
	call := fnstream.Call{FunctionID: req.FunctionId, InvocationID: cmp.Or(req.InvocationId, newID()), Trigger: triggers[req.Trigger]}
	r1, err := request(req)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var not *proc
	for came := time.Now(); ; {
		p, timeout, err := r.take(ctx, req.FunctionId, not)
		if err != nil {
			return nil, err
		}
		if wait := ms(req.WaitMs); wait > 0 && time.Since(came) > wait {
			r.release(p)
			return nil, unavailable("the function was not ready within %s: try again", wait)
		}
		if t := ms(req.TimeoutMs); t > 0 {
			timeout = min(timeout, t)
		}
		call.Timeout = timeout
		res, err := r.callOn(ctx, p, r1, call)
		r.release(p)
		if errors.Is(err, fnstream.ErrUnreachable) && ctx.Err() == nil {
			not = p // it stopped or was replaced; nothing was sent
			continue
		}
		return res, err
	}
}

var triggers = map[functionv1.Trigger]string{
	functionv1.Trigger_TRIGGER_UNSPECIFIED: "http", functionv1.Trigger_TRIGGER_HTTP: "http",
	functionv1.Trigger_TRIGGER_SCHEDULE: "schedule", functionv1.Trigger_TRIGGER_QUEUE: "queue",
}

// connectionHeaders belong to the client's connection; HTTP/2 refuses them.
var connectionHeaders = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Transfer-Encoding", "Upgrade", "Te", "Content-Length"}

func request(req *functionv1.InvokeRequest) (*http.Request, error) {
	hr := req.GetRequest()
	p := hr.GetPath()
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if hr.GetQuery() != "" {
		p += "?" + hr.GetQuery()
	}
	out, err := http.NewRequest(cmp.Or(hr.GetMethod(), http.MethodGet), "http://function"+p, bytes.NewReader(hr.GetBody()))
	if err != nil {
		return nil, fmt.Errorf("the request cannot be sent: %w. Check its method and path", err)
	}
	out.Host = ""
	for _, h := range hr.GetHeaders() {
		if strings.EqualFold(h.Name, "host") {
			out.Host = h.Value
			continue
		}
		out.Header.Add(h.Name, h.Value)
	}
	for _, h := range connectionHeaders {
		out.Header.Del(h)
	}
	if req.Traceparent != "" {
		out.Header.Set("Traceparent", req.Traceparent)
	}
	return out, nil
}

// callOn makes the call on p. Its error is fnstream.ErrUnreachable when
// nothing was sent.
func (r *Runner) callOn(ctx context.Context, p *proc, req *http.Request, call fnstream.Call) (*functionv1.InvokeResponse, error) {
	cfg := r.settings()
	cctx, cancel := context.WithTimeout(ctx, call.Timeout+ms(cfg.PoolWaitMs)+answerGrace)
	defer cancel() // stops the function when its answer is not wanted any more
	start := time.Now()
	res, body, err := send(cctx, p, req, call, cfg.MaxResponseBytes)
	out := &functionv1.InvokeResponse{DurationMs: uint32(min(time.Since(start).Milliseconds(), 1<<31))} //nolint:gosec // bounded
	fail := func(status uint32, format string, a ...any) {
		out.Status, out.Error = status, fmt.Sprintf(format, a...)
	}
	var unsendable *fnstream.UnsendableError
	switch {
	case errors.As(err, &unsendable):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, fnstream.ErrUnreachable):
		return nil, err
	case err != nil && ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && cctx.Err() != nil:
		fail(http.StatusGatewayTimeout, "the function did not answer within %s: make it faster or raise its timeout (limits.timeoutMs, up to the runner's maxTimeoutMs)", call.Timeout)
	case err != nil:
		select { // the connection broke: most likely because the process did
		case <-p.done:
			fail(http.StatusBadGateway, "the runner process stopped while the function ran (%s): it is started again, so try again; if it happens with this function each time, report it with its .wasm file", p.exit)
		case <-time.After(time.Second):
			fail(http.StatusBadGateway, "the runner did not answer: %v. Try again; the component's log may say more", err)
		}
	case int64(len(body)) > cfg.MaxResponseBytes:
		fail(http.StatusBadGateway, "the response is over %d bytes (maxResponseBytes): stream big results to a bucket instead", cfg.MaxResponseBytes)
	default:
		how, oerr := fnstream.Outcome(res)
		word := fnstream.Refused(res)
		switch {
		case oerr != nil:
			fail(http.StatusBadGateway, "%s: try again; the component's log may say more", oerr)
		case word == fnstream.NotFound:
			if !r.forget(p, call.FunctionID) {
				return nil, notDeployed(call.FunctionID)
			}
			return nil, unavailable("the runner lost this function and is loading it again: try again in a moment")
		case word == fnstream.Unauthorized:
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the runner refused the call: %s. Give every call its own invocation id, and raise signatureMaxAgeMs in the runner's settings if it was too old", how.Error))
		default:
			out = how
			out.Status = uint32(res.StatusCode) //nolint:gosec // HTTP status codes fit
			if out.Error != "" {
				if word == fnstream.Busy { // it did not run, so the same call may come again
					after, _ := strconv.ParseUint(res.Header.Get("Retry-After"), 10, 16)
					out.RetryAfterMs = uint32(max(after, 1)) * 1000 //nolint:gosec // 16 bits
				}
				if word == "" { // it had begun to answer: what came is not the answer
					out.Status = http.StatusBadGateway
				}
				break
			}
			out.Body = body
			for k, vs := range res.Header {
				if strings.HasPrefix(k, fnstream.Prefix) {
					continue
				}
				for _, v := range vs {
					out.Headers = append(out.Headers, &functionv1.Header{Name: strings.ToLower(k), Value: v})
				}
			}
		}
	}
	r.mu.Lock()
	f := r.fns[call.FunctionID]
	r.mu.Unlock()
	if f != nil {
		settle, cancel := context.WithTimeout(ctx, ms(cfg.LogSettleMs))
		defer cancel()
		out.Logs = f.logs.call(settle, call.InvocationID, min(int(out.GetUsage().GetLogLines()), cfg.LogLines))
	}
	return out, nil
}

// send returns the answer with its body, read up to limit+1 bytes.
func send(ctx context.Context, p *proc, req *http.Request, call fnstream.Call, limit int64) (*http.Response, []byte, error) {
	if req.GetBody != nil { // it may be sent a second time
		b, err := req.GetBody()
		if err != nil {
			return nil, nil, err
		}
		req.Body = b
	}
	res, err := p.client.Do(ctx, req, call)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	return res, body, err
}

// forget has a function loaded again that p says it does not have. false: it
// was removed while the call was on its way.
func (r *Runner) forget(p *proc, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fns[id] == nil {
		return false
	}
	delete(p.loaded, id)
	r.wake()
	return true
}
