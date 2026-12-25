package api_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/api"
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

// Components that need root are created under the agent, named by their short id, and deleted through it; the defaults are kept.
func TestHostSideComponentsCreatedOnAgent(t *testing.T) {
	ag := &fakeAgent{}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	var v struct{ ID, Component string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/gvisor", "name": "gVisor sandboxes"}, &v)
	if v.ID != "agent:gvisor" || v.Component != "c/gvisor" {
		t.Fatalf("created %+v, want agent:gvisor", v)
	}
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/gvisor"}, &v)
	if v.ID != "agent:gvisor-2" {
		t.Fatalf("second: %+v, want agent:gvisor-2", v)
	}
	owner.fails(428, "confirmation_required", "DELETE", "/v1/components/agent:gvisor", nil)
	owner.ok("DELETE", "/v1/components/agent:gvisor?confirm=gvisor", nil, nil)
	if len(ag.added) != 1 || ag.added[0].Name != "gvisor-2" {
		t.Fatalf("after delete: %+v", ag.added)
	}
	owner.fails(409, "agent_managed", "DELETE", "/v1/components/agent:container?confirm=container", nil)
}

// The components the agent runs are listed with the server's own, configurable through the agent, and refuse lifecycle actions.
func TestAgentComponentsListed(t *testing.T) {
	ag := &fakeAgent{cfg: []byte(`{"namespace":"kild"}`)}
	h := newHarness(t, func(o *api.Options) { o.Agent = ag })
	owner := h.setupOwner()
	type view struct {
		ID, Component, State, ConfigNote string
		Agent, IsDefault                 bool
		Config                           map[string]any
	}
	var list []view
	owner.ok("GET", "/v1/components", nil, &list)
	var got *view
	for i := range list {
		if list[i].ID == "agent:container" {
			got = &list[i]
		}
	}
	if got == nil || !got.Agent || !got.IsDefault || got.State != "serving" || got.Config["namespace"] != "kild" || got.ConfigNote != "" {
		t.Fatalf("agent:container: %+v in %+v", got, list)
	}
	var one struct{ Instance view }
	owner.ok("GET", "/v1/components/agent:container", nil, &one)
	if one.Instance.Component != "c/container" {
		t.Fatalf("get: %+v", one)
	}
	owner.ok("PUT", "/v1/components/agent:container/config", map[string]any{"config": map[string]any{"namespace": "other"}}, nil)
	if string(ag.cfg) != `{"namespace":"other"}` {
		t.Fatalf("not sent to the agent: %s", ag.cfg)
	}
	owner.fails(409, "agent_managed", "POST", "/v1/components/agent:container/restart", nil)
	var test struct {
		OK      bool
		Message string
		Steps   []struct{ What, Why, State string }
	}
	owner.ok("POST", "/v1/components/agent:container/test", map[string]any{"config": map[string]any{"namespace": "x"}}, &test)
	if test.OK || test.Message != `container {"namespace":"x"}` || len(test.Steps) != 1 || test.Steps[0].State != "error" || test.Steps[0].Why != "it hangs" {
		t.Errorf("test connection through the agent: %+v", test)
	}

	ag.down = true
	owner.ok("GET", "/v1/components", nil, &list)
	for _, v := range list {
		if v.Agent && (v.State != "degraded" || v.ConfigNote == "") {
			t.Errorf("unreachable agent row %+v", v)
		}
	}
}
