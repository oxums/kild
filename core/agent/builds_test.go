package agent

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
)

type olderAgent struct {
	agentv1connect.AgentServiceClient
}

func (olderAgent) LimitBuild(context.Context, *connect.Request[agentv1.LimitBuildRequest]) (*connect.Response[agentv1.LimitBuildResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, nil)
}

// An agent from before the limits: the build fails for good and says what to update.
func TestOlderAgent(t *testing.T) {
	err := (&Client{Agent: olderAgent{}}).LimitBuild(t.Context(), cgroup.Build{ID: "a.b", PID: 42})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "older than this server") {
		t.Fatal(err)
	}
}
