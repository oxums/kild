package functions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/workflows"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// runnerID is what a runner knows deployment d under. An old version that is
// kept for its workflow runs (deploy.Kept) has an id of its own there, beside
// the version that serves.
func runnerID(d *domain.Deployment) string {
	if deploy.Kept(d) {
		return d.ResourceID + "-" + d.ID
	}
	return d.ResourceID
}

// unversioned is the id without what runnerID adds.
func unversioned(id string) string {
	id, _, _ = strings.Cut(id, "-"+domain.PrefixDeployment+"_")
	return id
}

// keptOn reports whether what a runner has is an old version that runs now. It
// is read anew: it may have been started since the reconciler listed them.
func (s *Service) keptOn(ctx context.Context, dep *functionv1.Deployment) bool {
	if unversioned(dep.FunctionId) == dep.FunctionId {
		return false
	}
	d, err := s.Store.GetDeployment(ctx, dep.Version)
	return err == nil && deploy.Awake(d) || err != nil && !errors.Is(err, store.ErrNotFound)
}

// notRun are the answers of a runner that did not start the function.
var notRun = []connect.Code{connect.CodeUnavailable, connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodeInvalidArgument}

// unmade is the error of a request that could not be made, before anything was sent.
type unmade struct{ error }

// Workflow sends a request of a workflow (core/workflows) to exactly
// deployment d and records it like every other invocation. own sends it to a
// function that has a container of its own. An *workflows.Unreached means that
// the function cannot have got it.
func (s *Service) Workflow(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, p workflows.Post, own func(ctx context.Context, p workflows.Post) (*workflows.Raw, error)) (*workflows.Raw, error) {
	open := p.Open
	p.Open = func() (http.Header, *workflows.Body, error) {
		h, b, err := open()
		if err != nil {
			err = unmade{err}
		}
		return h, b, err
	}
	req := Request{Trigger: TriggerWorkflow, Method: http.MethodPost, Path: workflows.Path, Header: p.Header, Detail: p.What, Timeout: p.Timeout,
		wait: workflows.SetConnect.Get(s.Config, config.Instance)}
	var known []*functionv1.Header
	req.open = func(ctx context.Context, r *functionv1.HttpRequest, wait time.Duration) (context.Context, error) {
		h, body, err := p.Open()
		if err != nil {
			return nil, err
		}
		if known == nil {
			known = slices.Clip(r.Headers)
		}
		r.Headers, r.Body = known, body.Bytes()
		for k, vs := range h {
			for _, v := range vs {
				r.Headers = append(r.Headers, &functionv1.Header{Name: k, Value: v})
			}
		}
		// The runner answers when the function is done. A call that it has, and has not sent back by then, runs.
		return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
			body.Sent()
			runs := time.AfterFunc(wait+time.Second, func() { body.Arrived(); p.Begun() })
			context.AfterFunc(ctx, func() { runs.Stop() })
		}}), nil
	}
	res, err := s.invokeOn(ctx, d, snap, req, func(ctx context.Context, h http.Header) (*Response, error) {
		p.Header = h
		raw, err := own(ctx, p)
		if err != nil {
			return nil, err
		}
		return &Response{Invocation: Invocation{Status: raw.Status}, Header: raw.Header, Body: raw.Body}, nil
	})
	if no := (unmade{}); errors.As(err, &no) {
		return nil, no.error
	}
	if err != nil {
		var call *connect.Error
		var op *net.OpError
		if Of(snap.Resource).Tier == TierIsolate &&
			(!errors.As(err, &call) || errors.As(err, &op) && op.Op == "dial" || connect.IsWireError(err) && slices.Contains(notRun, call.Code())) {
			err = &workflows.Unreached{Reason: err.Error()}
		}
		return nil, err
	}
	if len(res.Body) == 0 && res.Error != "" { // the runner's words, not the function's
		switch res.Status {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			res.Body = []byte(res.Error) // no place for it: workflows asks again
		case http.StatusGatewayTimeout:
			return nil, fmt.Errorf("%s. Whatever time the code asks for, a step of a function ends after the longest time its runner allows. For more, raise maxTimeoutMs in the runner's settings (and functions.invoke.max_timeout, if that is lower), or make the function a service", res.Error)
		default:
			return nil, errors.New(res.Error)
		}
	}
	return &workflows.Raw{Status: res.Status, Header: res.Header, Body: res.Body}, nil
}
