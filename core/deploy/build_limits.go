package deploy

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/build"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

// limited runs a build that is in no microVM under its limits (builder.limits.*,
// D393), or as it is when it has none. Every build on this machine comes through
// here or inMicroVM. in needs its Deployment, Chain and Log.
func (e *Engine) limited(ctx context.Context, in build.IsolatedBuild, builder string, b builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, run func() error) error {
	if LayerCache != nil {
		defer LayerCache(ctx, in.Project, in.Environment, in.Service, req)()
	}
	var m build.Machine
	if e.limiter != nil {
		m = e.limiter.Machine()
	}
	limits, err := build.LimitsFor(e.cfg, in.Chain, m, false)
	if err != nil {
		return err
	}
	if !limits.Any() {
		return run()
	}
	component, forge := e.builds(builder)
	if forge != "" {
		in.Log("Note: builder.limits.* does not count for this build. It builds on the machines of " + forge + ", which have limits of their own")
		return run()
	}
	res, err := b.GetCapabilities(ctx, connect.NewRequest(&builderv1.GetCapabilitiesRequest{}))
	if err != nil {
		return connect.NewError(connect.CodeOf(err), fmt.Errorf("ask the builder %s whether it takes limits: %s", component, connectMsg(err)))
	}
	switch c := res.Msg.GetCapabilities(); {
	case !c.GetLimits() && c.GetLimitsProblem() != "":
		return limits.Refuse(c.GetLimitsProblem())
	case !c.GetLimits():
		return limits.Refuse("the builder " + component + " knows no limits. Pick Dockerfile, Railpack or Nixpacks in the service's Build settings")
	case e.limiter == nil:
		return limits.Refuse("this server has nothing to do it with")
	case e.limiter.Problem() != "":
		return limits.Refuse(e.limiter.Problem())
	}
	in.Log("This build may use " + limits.String())
	for _, n := range limits.Notes {
		in.Log("Note: " + n)
	}
	id, resources := req.BuildId, proto.CloneOf(req.Resources)
	h := e.limiter.Start(req, in.Deployment, limits)
	defer func() { req.BuildId, req.Resources = id, resources }() // somebody may change the limit before the next try
	err = run()
	if err != nil { // it may still wait for its limits, and hold a place in the queue
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.limiter.StopTimeout())
		_, _ = b.Cancel(cctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: req.BuildId}))
		cancel()
	}
	used, err := h.End(ctx, err)
	if used != "" {
		in.Log(used)
	}
	return err
}

// Hold answers the event of a build that waits to be put under its limits.
// Everything that reads a builder's events calls it.
func (e *Engine) Hold(ctx context.Context, req *builderv1.BuildRequest, h *builderv1.Hold) error {
	if e.limiter == nil {
		return nil
	}
	return e.limiter.Hold(ctx, req.BuildId, h.GetPid())
}

// builds is the component of a builder, and whose machines it builds on: GitHub
// Actions, GitLab CI or Forgejo Actions, "" for this one.
func (e *Engine) builds(builder string) (component, forge string) {
	component = builder
	for _, s := range e.comps.List() {
		if s.ID == builder {
			component = s.Component
		}
	}
	for _, ci := range ciBuilders {
		if ci.component == component {
			return component, ci.title
		}
	}
	return component, ""
}
