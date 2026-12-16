// Package process is what the process-tier runners (f/oci, f/source) share:
// Deploy returns a ProcessPlan and starts nothing. The core runs the plan as
// a container through kild.container.v1 (building it first through the
// builders when it is an inline Dockerfile), behind the router and the
// activator, and calls it over HTTP itself; so Invoke answers
// FAILED_PRECONDITION and Logs come from the container backend.
package process

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
)

// Planner turns a manifest into a plan, adding its own diagnostics.
type Planner interface {
	Capabilities() *functionv1.Capabilities
	Check(m *functionv1.Manifest) *manifest.Diag
	Plan(m *functionv1.Manifest) (*functionv1.ProcessPlan, error)
}

// Service serves kild.function.v1 for a Planner.
type Service struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	P  Planner
	ID string
}

func (s *Service) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	c := s.P.Capabilities()
	c.Tier, c.Available = functionv1.Tier_TIER_PROCESS, true
	c.Triggers = []functionv1.Trigger{functionv1.Trigger_TRIGGER_HTTP, functionv1.Trigger_TRIGGER_SCHEDULE, functionv1.Trigger_TRIGGER_QUEUE}
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: c}), nil
}

func (s *Service) Validate(_ context.Context, req *connect.Request[functionv1.ValidateRequest]) (*connect.Response[functionv1.ValidateResponse], error) {
	return connect.NewResponse(&functionv1.ValidateResponse{Diagnostics: s.P.Check(req.Msg.Manifest).D}), nil
}

func (s *Service) Deploy(_ context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	m := req.Msg.Manifest
	if err := s.P.Check(m).Err(); err != nil {
		return nil, err
	}
	plan, err := s.P.Plan(m)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&functionv1.DeployResponse{Plan: plan, Deployment: &functionv1.Deployment{FunctionId: m.FunctionId, Version: m.Version, State: "planned",
		Message: "the core runs this plan on the container backend"}}), nil
}

var errProcess = errors.New("process-tier functions run as containers: the core calls them over HTTP, not through the runner")

func (s *Service) Invoke(context.Context, *connect.Request[functionv1.InvokeRequest]) (*connect.Response[functionv1.InvokeResponse], error) {
	return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: %w", s.ID, errProcess))
}

// Remove is a no-op: the container backend owns the workloads.
func (s *Service) Remove(context.Context, *connect.Request[functionv1.RemoveRequest]) (*connect.Response[functionv1.RemoveResponse], error) {
	return connect.NewResponse(&functionv1.RemoveResponse{}), nil
}

func (s *Service) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	return connect.NewResponse(&functionv1.ListResponse{}), nil
}

func (s *Service) Logs(context.Context, *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s: process-tier functions log through the container backend: read the resource's runtime logs", s.ID))
}
