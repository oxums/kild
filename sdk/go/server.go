package sdk

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
	"github.com/lu2000luk/kild/sdk/go/require"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// CrashError is returned by Server.Serve when the component crashed on purpose.
type CrashError struct{ Reason string }

func (e *CrashError) Error() string { return "component crashed: " + e.Reason }

// Server serves one Plugin on a listener. The host uses it directly for
// in-process components; Main wraps it for process mode.
type Server struct {
	plugin     *Plugin
	env        *Env
	http       *http.Server
	configured atomic.Bool
	crashOnce  sync.Once
	crashed    atomic.Pointer[CrashError]
	stopping   atomic.Bool
	closed     chan struct{} // closed once Shutdown has run Plugin.Close
	closeOnce  sync.Once
}

// NewServer builds the plugin through f and prepares its handlers. token, when
// set, is required as "Authorization: Bearer <token>" on every request.
func NewServer(f Factory, env *Env, token string) (*Server, error) {
	s := &Server{env: env, closed: make(chan struct{})}
	env.crash = s.crash
	p, err := f(env)
	if err != nil {
		return nil, err
	}
	if p.Configure == nil || p.Mount == nil {
		return nil, errors.New("sdk: Plugin needs Configure and Mount")
	}
	s.plugin = p
	mux := http.NewServeMux()
	mux.Handle(componentv1connect.NewComponentServiceHandler(&componentService{s: s}))
	mux.Handle(grpchealth.NewHandler(healthChecker{s}))
	p.Mount(mux)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // h2c: bidirectional streams over a unix socket
	s.http = &http.Server{Handler: auth(token, mux), Protocols: &protocols, ReadHeaderTimeout: 10 * time.Second}
	return s, nil
}

// Plugin is the plugin the server runs.
func (s *Server) Plugin() *Plugin { return s.plugin }

// Serve blocks until Shutdown (returns nil), Kill (returns nil) or a crash
// (returns *CrashError).
func (s *Server) Serve(ln net.Listener) error {
	err := s.http.Serve(ln)
	if c := s.crashed.Load(); c != nil {
		return c
	}
	if s.stopping.Load() {
		<-s.closed // the host treats Serve's return as "stopped": Close must have finished
	}
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting calls, waits for in-flight ones until ctx ends, drops what is left, then closes.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopping.Store(true)
	err := s.http.Shutdown(ctx)
	if err != nil {
		s.Kill() // a stream without an end must not keep Close from running
	}
	s.closeOnce.Do(func() {
		if s.plugin.Close != nil {
			s.plugin.Close()
		}
		close(s.closed)
	})
	return err
}

// Kill drops every connection at once.
func (s *Server) Kill() { _ = s.http.Close() }

func (s *Server) crash(reason string) {
	s.crashOnce.Do(func() {
		s.crashed.Store(&CrashError{Reason: reason})
		go s.Kill() // not inline: Crash may be called from a handler the close waits on
	})
}

func auth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "missing or wrong component token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type healthChecker struct{ s *Server }

func (h healthChecker) Check(ctx context.Context, req *grpchealth.CheckRequest) (*grpchealth.CheckResponse, error) {
	if req.Service != "" && req.Service != componentv1connect.ComponentServiceName {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("unknown service %q", req.Service))
	}
	if !h.s.configured.Load() {
		return &grpchealth.CheckResponse{Status: grpchealth.StatusNotServing}, nil
	}
	if f := h.s.plugin.Health; f != nil {
		if err := f(ctx); err != nil {
			h.s.env.Logger.Warn("unhealthy", "err", err)
			return &grpchealth.CheckResponse{Status: grpchealth.StatusNotServing}, nil
		}
	}
	return &grpchealth.CheckResponse{Status: grpchealth.StatusServing}, nil
}

// ---- component.v1 ----

type componentService struct {
	componentv1connect.UnimplementedComponentServiceHandler
	s  *Server
	mu sync.Mutex // serialises Configure
}

func (c *componentService) info() Info { return c.s.plugin.Info }

func (c *componentService) GetInfo(context.Context, *connect.Request[componentv1.GetInfoRequest]) (*connect.Response[componentv1.GetInfoResponse], error) {
	in := c.info()
	contracts := []*componentv1.ContractVersion{{Name: "component", Versions: []string{ComponentContract}}}
	for name, v := range in.Contracts {
		contracts = append(contracts, &componentv1.ContractVersion{Name: name, Versions: v})
	}
	reload := componentv1.ConfigReload_CONFIG_RELOAD_RESTART
	if in.LiveReload {
		reload = componentv1.ConfigReload_CONFIG_RELOAD_LIVE
	}
	return connect.NewResponse(&componentv1.GetInfoResponse{
		Id: in.ID, Kind: in.Kind, Role: in.Role, Version: in.Version, DisplayName: in.DisplayName,
		Description: in.Description, Icon: in.Icon, DocsUrl: in.DocsURL, Contracts: contracts,
		InstanceSchema: in.InstanceSchema, BindingSchema: in.BindingSchema, ConfigVersion: in.ConfigVersion,
		ConfigReload: reload, Provides: in.Provides,
		Stability: in.Stability, Requirements: require.ToProto(in.Requirements),
	}), nil
}

func (c *componentService) validate(ctx context.Context, cfg []byte, binding bool) (*componentv1.Diagnostics, error) {
	raw := c.info().InstanceSchema
	if binding {
		raw = c.info().BindingSchema
	}
	sch, err := schema.Compile(raw)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	d := &componentv1.Diagnostics{Errors: sch.Validate(cfg)}
	if len(d.Errors) == 0 && c.s.plugin.Validate != nil {
		if extra := c.s.plugin.Validate(ctx, cfg, binding); extra != nil {
			d.Errors, d.Warnings, d.Ignored = extra.Errors, extra.Warnings, extra.Ignored
		}
	}
	return d, nil
}

func (c *componentService) ValidateConfig(ctx context.Context, req *connect.Request[componentv1.ValidateConfigRequest]) (*connect.Response[componentv1.ValidateConfigResponse], error) {
	d, err := c.validate(ctx, req.Msg.Config, req.Msg.Binding)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&componentv1.ValidateConfigResponse{Diagnostics: d}), nil
}

func (c *componentService) Configure(ctx context.Context, req *connect.Request[componentv1.ConfigureRequest]) (*connect.Response[componentv1.ConfigureResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v := req.Msg.ConfigVersion; v != 0 && v != c.info().ConfigVersion {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("config version %d, want %d: migrate first", v, c.info().ConfigVersion))
	}
	d, err := c.validate(ctx, req.Msg.Config, false)
	if err != nil {
		return nil, err
	}
	if len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(formatErrors(d.Errors)))
	}
	if err := c.s.plugin.Configure(ctx, req.Msg.Config); err != nil {
		var down *connect.Error
		if errors.As(err, &down) && down.Code() == connect.CodeUnavailable {
			return nil, down // what it needs is not up yet: the host asks again within seconds
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if c.s.plugin.CheckOnConfigure && c.s.plugin.Test != nil {
		// Unavailable, not FailedPrecondition: the host retries with backoff, so a backend that was only down comes back by itself.
		if res := c.s.plugin.Test(ctx, req.Msg.Config); res == nil || !res.Ok {
			msg := "its connection check failed"
			if res != nil && res.Message != "" {
				msg = res.Message
			}
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("started, but the connection check failed: %s. Fix the settings and save (Test shows each step), or wait for the retry", msg))
		}
	}
	c.s.configured.Store(true)
	return connect.NewResponse(&componentv1.ConfigureResponse{}), nil
}

func (c *componentService) TestConfig(ctx context.Context, req *connect.Request[componentv1.TestConfigRequest]) (*connect.Response[componentv1.TestConfigResponse], error) {
	start := time.Now()
	d, err := c.validate(ctx, req.Msg.Config, false)
	if err != nil {
		return nil, err
	}
	step := &componentv1.TestStep{Name: "Config is valid", Ok: len(d.Errors) == 0, DurationMs: time.Since(start).Milliseconds()}
	if !step.Ok {
		step.Message = formatErrors(d.Errors)
		return connect.NewResponse(&componentv1.TestConfigResponse{Ok: false, Message: step.Message, Steps: []*componentv1.TestStep{step}}), nil
	}
	if c.s.plugin.Test == nil {
		return connect.NewResponse(&componentv1.TestConfigResponse{Ok: true, Message: "Config is valid", Steps: []*componentv1.TestStep{step}}), nil
	}
	res := c.s.plugin.Test(ctx, req.Msg.Config)
	res.Steps = append([]*componentv1.TestStep{step}, res.Steps...)
	return connect.NewResponse(res), nil
}

func (c *componentService) ResolveOptions(ctx context.Context, req *connect.Request[componentv1.ResolveOptionsRequest]) (*connect.Response[componentv1.ResolveOptionsResponse], error) {
	if c.s.plugin.ResolveOptions == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this component has no dynamic options"))
	}
	opts, err := c.s.plugin.ResolveOptions(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&componentv1.ResolveOptionsResponse{Options: opts}), nil
}

func (c *componentService) MigrateConfig(ctx context.Context, req *connect.Request[componentv1.MigrateConfigRequest]) (*connect.Response[componentv1.MigrateConfigResponse], error) {
	cur := c.info().ConfigVersion
	switch {
	case req.Msg.FromVersion == cur:
		return connect.NewResponse(&componentv1.MigrateConfigResponse{Config: req.Msg.Config, ConfigVersion: cur}), nil
	case req.Msg.FromVersion > cur:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("config version %d is newer than this component (%d)", req.Msg.FromVersion, cur))
	case c.s.plugin.Migrate == nil:
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("cannot migrate config from version %d", req.Msg.FromVersion))
	}
	out, notes, err := c.s.plugin.Migrate(ctx, req.Msg.FromVersion, req.Msg.Config)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&componentv1.MigrateConfigResponse{Config: out, ConfigVersion: cur, Notes: notes}), nil
}

func (c *componentService) Reconcile(ctx context.Context, req *connect.Request[componentv1.ReconcileRequest]) (*connect.Response[componentv1.ReconcileResponse], error) {
	if c.s.plugin.Reconcile == nil {
		return connect.NewResponse(&componentv1.ReconcileResponse{}), nil
	}
	actions, err := c.s.plugin.Reconcile(ctx, json.RawMessage(req.Msg.Desired))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&componentv1.ReconcileResponse{Actions: actions}), nil
}

func formatErrors(errs []*componentv1.FieldError) string {
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = strings.TrimSpace(e.Path + " " + e.Message)
	}
	return strings.Join(parts, "; ")
}
