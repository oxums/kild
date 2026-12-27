package agent

import (
	"context"
	"errors"
	"net"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// Limits for builds (builder.limits.*, D393). BuildKit runs as the server's
// user, which may not make cgroups, so this process does.

var setBuildStop = config.NewDuration("agent.builds.stop_timeout", 10*time.Second, config.UnitOf("ms"), config.Range(100, 600_000), config.IsAdvanced(),
	config.Desc("Ending a build with limits", "How long the agent waits for the processes of a build to be gone after it ended them. What is left is tried again before the next build with limits."))

func (s *service) LimitBuild(ctx context.Context, req *connect.Request[agentv1.LimitBuildRequest]) (*connect.Response[agentv1.LimitBuildResponse], error) {
	r := req.Msg
	uid, ok := ctx.Value(peerKey{}).(int)
	if !ok || uid == 0 { // its builds run as its own user: never another one's processes, and never the system's
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("the agent only limits builds of a server on this machine that does not run as root"))
	}
	err := s.a.builds.Limit(cgroup.Build{ID: r.Id, PID: int(r.Pid), Owner: uid, CPUMillis: r.CpuMillis, MemoryBytes: r.MemoryBytes, Pids: r.Pids, Live: r.Live}, setBuildStop.Get(s.a.cfg, config.Instance))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&agentv1.LimitBuildResponse{}), nil
}

func (s *service) EndBuild(_ context.Context, req *connect.Request[agentv1.EndBuildRequest]) (*connect.Response[agentv1.EndBuildResponse], error) {
	if err := s.a.builds.End(req.Msg.Id, setBuildStop.Get(s.a.cfg, config.Instance)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&agentv1.EndBuildResponse{}), nil
}

// peerKey is the context's user at the other end of the agent's socket.
type peerKey struct{}

func withPeer(ctx context.Context, c net.Conn) context.Context {
	if uid, ok := peerUser(c); ok {
		return context.WithValue(ctx, peerKey{}, uid)
	}
	return ctx
}

// LimitBuild puts a build of this machine under its limits (build.Holder).
func (c *Client) LimitBuild(ctx context.Context, b cgroup.Build) error {
	_, err := c.Agent.LimitBuild(ctx, connect.NewRequest(&agentv1.LimitBuildRequest{Id: b.ID, Pid: uint32(b.PID), CpuMillis: b.CPUMillis, MemoryBytes: b.MemoryBytes, Pids: b.Pids, Live: b.Live})) //nolint:gosec // a pid
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the kild agent on this machine is older than this server and knows no limits for builds. Update it (install the same version of Kild again) and restart it: "+initsys.Host().Restart("kild-agent")))
	}
	return err
}

// EndBuild ends what is left of a build and removes its cgroup.
func (c *Client) EndBuild(ctx context.Context, id string) error {
	_, err := c.Agent.EndBuild(ctx, connect.NewRequest(&agentv1.EndBuildRequest{Id: id}))
	return err
}
