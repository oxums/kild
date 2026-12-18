package isolate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Plugin builds the component for one runtime: both isolate runners are this
// plus their Runtime and their config schema.
func Plugin(env *sdk.Env, rt *Runtime, info sdk.Info) (*sdk.Plugin, error) {
	var cfg sdk.Config[Config]
	a := New(rt, env.StateDir, env.Logger, cfg.Get)
	s := &service{a: a, rt: rt}
	restored := false
	if len(rt.Requirement.Binaries) > 0 {
		info.Requirements = append(info.Requirements, rt.Requirement)
	}
	return &sdk.Plugin{
		Info: info,
		Configure: func(ctx context.Context, raw json.RawMessage) error {
			if _, err := cfg.Set(raw); err != nil {
				return err
			}
			a.ResetBinary()
			if !restored {
				restored = true
				a.Restore(context.WithoutCancel(ctx), false) // processes start on their first call
			}
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(s, opts...))
		},
		Test: func(context.Context, json.RawMessage) *componentv1.TestConfigResponse {
			a.ResetBinary()
			_, v, err := a.Binary()
			if err != nil {
				return &componentv1.TestConfigResponse{Ok: false, Message: err.Error()}
			}
			return &componentv1.TestConfigResponse{Ok: true, Message: "Found " + v}
		},
		Close: a.Close,
	}, nil
}

type service struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	a  *Adapter
	rt *Runtime
}

func (s *service) caps() *functionv1.Capabilities {
	cfg := s.a.conf()
	c := &functionv1.Capabilities{
		Tier:           functionv1.Tier_TIER_ISOLATE,
		Triggers:       []functionv1.Trigger{functionv1.Trigger_TRIGGER_HTTP, functionv1.Trigger_TRIGGER_SCHEDULE, functionv1.Trigger_TRIGGER_QUEUE},
		MaxTimeoutMs:   uint32(cfg.MaxTimeoutMs),   //nolint:gosec // config range
		MaxBundleBytes: uint64(cfg.MaxBundleBytes), //nolint:gosec // config range
		Concurrency:    "event-loop: calls share one runtime process per function",
		Isolation:      "one runtime process per function; isolates are not a security boundary (run the runner under c/gvisor for one)",
		Permissions:    s.rt.Permissions,
		Languages:      s.rt.Language,
		Available:      true,
		Websocket:      true,
	}
	if _, v, err := s.a.Binary(); err != nil {
		c.Available, c.UnavailableReason = false, err.Error()
	} else {
		c.Runtimes = []string{v}
	}
	return c
}

func (s *service) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: s.caps()}), nil
}

func (s *service) validate(m *functionv1.Manifest) *manifest.Diag {
	cfg := s.a.conf()
	d := manifest.Common(m, true, uint64(max(cfg.MaxBundleBytes, 0))) //nolint:gosec // non-negative
	if len(d.D.Errors) > 0 {
		return d
	}
	if t := m.GetLimits().GetTimeoutMs(); t > uint32(cfg.MaxTimeoutMs) { //nolint:gosec // config range
		d.Error("/limits/timeoutMs", "too_large", "%d ms is over this runner's limit of %d ms: lower it, or raise maxTimeoutMs in the runner's settings", t, cfg.MaxTimeoutMs)
	}
	if !s.rt.Permissions && (len(m.GetPermissions().GetRead()) > 0 || len(m.GetPermissions().GetWrite()) > 0) {
		d.Warn("/permissions", "ignored", "%s has no file system: read and write permissions are ignored", s.rt.Name)
	}
	b, err := BuildWith(m.Files, m.Entry, sortedKeys(m.Env), s.rt.Assets)
	if err != nil {
		d.Error("/files", "build", "%s", err)
		return d
	}
	for _, w := range b.Warnings {
		d.Warn("/files", "build", "%s", w)
	}
	for _, imp := range b.External {
		if strings.HasPrefix(imp, "npm:") && !pinned(strings.TrimPrefix(imp, "npm:")) {
			d.Warn("/files", "unpinned", "%s has no version: pin one (e.g. %s@1.2.3) so every deploy gets the same code", imp, imp)
		}
	}
	if s.rt.Check != nil {
		errs, warns := s.rt.Check(cfg, m, b)
		for _, e := range errs {
			d.Error("/files", "runtime", "%s", e)
		}
		for _, w := range warns {
			d.Warn("/files", "runtime", "%s", w)
		}
	}
	if _, _, err := s.a.Binary(); err != nil {
		d.Warn("", "unavailable", "%s", err)
	}
	return d
}

// pinned reports an npm specifier with a version: "hono@4", "@scope/pkg@1.2/sub".
func pinned(spec string) bool {
	if strings.HasPrefix(spec, "@") {
		_, rest, ok := strings.Cut(spec[1:], "/")
		return ok && strings.Contains(rest, "@")
	}
	name, _, _ := strings.Cut(spec, "/")
	return strings.Contains(name, "@")
}

func (s *service) Validate(_ context.Context, req *connect.Request[functionv1.ValidateRequest]) (*connect.Response[functionv1.ValidateResponse], error) {
	return connect.NewResponse(&functionv1.ValidateResponse{Diagnostics: s.validate(req.Msg.Manifest).D}), nil
}

func (s *service) Deploy(ctx context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	m := req.Msg.Manifest
	d := s.validate(m)
	if err := d.Err(); err != nil {
		return nil, err
	}
	dep, err := s.a.Deploy(ctx, m)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&functionv1.DeployResponse{Deployment: dep}), nil
}

func (s *service) Invoke(ctx context.Context, req *connect.Request[functionv1.InvokeRequest]) (*connect.Response[functionv1.InvokeResponse], error) {
	res, err := s.a.Invoke(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (s *service) Socket(ctx context.Context, st *connect.BidiStream[functionv1.SocketRequest, functionv1.SocketResponse]) error {
	first, err := st.Receive()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("a socket's first message must be open"))
	}
	return s.a.Socket(ctx, open, st.Receive, st.Send)
}

func (s *service) Remove(_ context.Context, req *connect.Request[functionv1.RemoveRequest]) (*connect.Response[functionv1.RemoveResponse], error) {
	if req.Msg.FunctionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/functionId: required"))
	}
	s.a.Remove(req.Msg.FunctionId)
	return connect.NewResponse(&functionv1.RemoveResponse{}), nil
}

func (s *service) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	return connect.NewResponse(&functionv1.ListResponse{Deployments: s.a.List()}), nil
}

func (s *service) Logs(_ context.Context, req *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	lines, next, err := s.a.Logs(req.Msg.FunctionId, req.Msg.AfterSeq, int(req.Msg.Limit))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&functionv1.LogsResponse{Lines: lines, NextSeq: next}), nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// NetFlags turns a function's allowed hosts into the hosts its runtime may
// reach: under a project allow-list (egress_allow), the function's own list
// narrowed to it; otherwise the function's own list, else the runner
// default. all means the internet.
func NetFlags(m *functionv1.Manifest, cfg *Config) (all bool, hosts []string) {
	perm, ceiling := m.GetPermissions().GetNet(), m.GetEgressAllow()
	// The project's allow-list (D89) is a ceiling: the function's own list only narrows it.
	if len(ceiling) > 0 && !slices.Contains(ceiling, "*") {
		if slices.Equal(ceiling, []string{NoEgress}) {
			return false, nil
		}
		if len(perm) == 0 || slices.Contains(perm, "*") {
			return false, ceiling
		}
		for _, h := range perm {
			if slices.Contains(ceiling, h) || slices.Contains(ceiling, hostOf(h)) {
				hosts = append(hosts, h)
			}
		}
		return false, hosts
	}
	for _, list := range [][]string{perm, cfg.EgressDefault} {
		if len(list) == 0 {
			continue
		}
		if slices.Contains(list, "*") {
			return true, nil
		}
		return false, list
	}
	return false, nil
}

// NoEgress as the whole egress_allow is a project allow-list that allows nothing.
const NoEgress = "-"

func hostOf(hostPort string) string {
	if i := strings.LastIndexByte(hostPort, ':'); i > 0 && !strings.Contains(hostPort[i:], "]") {
		return hostPort[:i]
	}
	return hostPort
}
