// Package none is bc/none: no build cache at all. Resolve returns disabled
// descriptors, so builders build with --no-cache and import or export
// nothing. For reproducibility checks and untrusted builds (fork pull
// requests build with bc/none, D15).
package none

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "bc/none"

func init() { sdk.Register(ID, New) }

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "No build cache",
  "properties": {}
}`)

// New is the Factory.
func New(*sdk.Env) (*sdk.Plugin, error) {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "buildcache", Version: "0.1.0", DisplayName: "No build cache", Icon: "ban",
			Description:    "Builds from scratch every time, without reading or writing any cache. For reproducibility checks and untrusted builds.",
			DocsURL:        "docs/07-build-and-source.md#build-cache-bc",
			Contracts:      map[string][]string{"buildcache": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(context.Context, json.RawMessage) error { return nil },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(buildcachev1connect.NewBuildCacheServiceHandler(none{}, opts...))
		},
	}, nil
}

type none struct {
	buildcachev1connect.UnimplementedBuildCacheServiceHandler
}

func (none) GetCapabilities(context.Context, *connect.Request[buildcachev1.GetCapabilitiesRequest]) (*connect.Response[buildcachev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&buildcachev1.GetCapabilitiesResponse{Capabilities: &buildcachev1.Capabilities{None: true}}), nil
}

func diagnose(s *buildcachev1.Scope) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if s.GetWorkspaceId() == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/workspaceId", Code: "required", Message: "the workspace id is required, as for every build cache"})
	}
	return d
}

func (none) Validate(_ context.Context, req *connect.Request[buildcachev1.ValidateRequest]) (*connect.Response[buildcachev1.ValidateResponse], error) {
	return connect.NewResponse(&buildcachev1.ValidateResponse{Diagnostics: diagnose(req.Msg.Scope)}), nil
}

func (none) Resolve(_ context.Context, req *connect.Request[buildcachev1.ResolveRequest]) (*connect.Response[buildcachev1.ResolveResponse], error) {
	if d := diagnose(req.Msg.Scope); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	return connect.NewResponse(&buildcachev1.ResolveResponse{Descriptors: &buildcachev1.CacheDescriptors{Disabled: true}}), nil
}

func (none) Usage(context.Context, *connect.Request[buildcachev1.UsageRequest]) (*connect.Response[buildcachev1.UsageResponse], error) {
	return connect.NewResponse(&buildcachev1.UsageResponse{}), nil
}

func (none) Prune(context.Context, *connect.Request[buildcachev1.PruneRequest]) (*connect.Response[buildcachev1.PruneResponse], error) {
	return connect.NewResponse(&buildcachev1.PruneResponse{}), nil
}

func (none) Purge(context.Context, *connect.Request[buildcachev1.PurgeRequest]) (*connect.Response[buildcachev1.PurgeResponse], error) {
	return connect.NewResponse(&buildcachev1.PurgeResponse{}), nil
}
