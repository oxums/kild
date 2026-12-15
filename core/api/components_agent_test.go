package api_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/component"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// fakeAgent stands in for *agent.Client: one container backend, reconfigurable.
type fakeAgent struct {
	down bool
	cfg  []byte
}

func (a *fakeAgent) Conn(string) component.Conn {
	return component.Conn{HTTPClient: http.DefaultClient, BaseURL: "http://127.0.0.1:1"} // nothing listens: the collector's calls fail fast
}

func (a *fakeAgent) Components(context.Context) ([]*agentv1.ComponentInstance, error) {
	if a.down {
		return nil, errors.New("the kild agent is not reachable")
	}
	return []*agentv1.ComponentInstance{{Name: "container", Component: "c/container", Kind: "c", State: "serving", Healthy: true, Config: a.cfg}}, nil
}

func (a *fakeAgent) PutComponent(_ context.Context, _, _ string, cfg []byte) (*agentv1.ComponentInstance, error) {
	a.cfg = cfg
	return nil, nil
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

	ag.down = true
	owner.ok("GET", "/v1/components", nil, &list)
	for _, v := range list {
		if v.Agent && (v.State != "degraded" || v.ConfigNote == "") {
			t.Errorf("unreachable agent row %+v", v)
		}
	}
}
