package api_test

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/lu2000luk/kild/core/component"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// fakeAgent stands in for *agent.Client: one container backend, reconfigurable.
type fakeAgent struct {
	down  bool
	cfg   []byte
	added []*agentv1.ComponentInstance // instances created through the API (c/gvisor…)
}

func (a *fakeAgent) Conn(string) component.Conn {
	return component.Conn{HTTPClient: http.DefaultClient, BaseURL: "http://127.0.0.1:1"} // nothing listens: the collector's calls fail fast
}

func (a *fakeAgent) Components(context.Context) ([]*agentv1.ComponentInstance, error) {
	if a.down {
		return nil, errors.New("the kild agent is not reachable")
	}
	return append([]*agentv1.ComponentInstance{{Name: "container", Component: "c/container", Kind: "c", State: "serving", Healthy: true, Config: a.cfg}}, a.added...), nil
}

func (a *fakeAgent) PutComponent(_ context.Context, name, comp string, cfg []byte) (*agentv1.ComponentInstance, error) {
	if name == "container" {
		a.cfg = cfg
		return nil, nil
	}
	ci := &agentv1.ComponentInstance{Name: name, Component: comp, Kind: "c", State: "serving", Healthy: true, Config: cfg}
	a.added = append(a.added, ci)
	return ci, nil
}

func (a *fakeAgent) TestComponent(_ context.Context, name string, cfg []byte) (*componentv1.TestConfigResponse, error) {
	return &componentv1.TestConfigResponse{Message: name + " " + string(cfg), Steps: []*componentv1.TestStep{{Name: "Reach it", Message: "it hangs"}}}, nil
}

func (a *fakeAgent) DeleteComponent(_ context.Context, name string) error {
	a.added = slices.DeleteFunc(a.added, func(ci *agentv1.ComponentInstance) bool { return ci.Name == name })
	return nil
}
