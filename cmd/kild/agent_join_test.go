//go:build !usercli

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// A machine with a server on it does not hand itself to another Kild; a node may join again.
func TestJoinRefusesServerMachine(t *testing.T) {
	server := instanceMarker{Name: "kild", Path: "/etc/kild/instances/kild.json"}
	node := instanceMarker{Name: "kild", Path: "/etc/kild/instances/kild.json", Node: true}
	for name, c := range map[string]struct {
		facts modeFacts
		ok    bool
	}{
		"nothing installed":     {modeFacts{}, true},
		"a node":                {modeFacts{Markers: []instanceMarker{node}}, true},
		"a server":              {modeFacts{Markers: []instanceMarker{server}}, false},
		"a node and a server":   {modeFacts{Markers: []instanceMarker{node, server}}, false},
		"a server's unit alone": {modeFacts{Unit: "/etc/systemd/system/kild.service"}, false},
	} {
		err := noServerHere(c.facts)
		var e *cliError
		if c.ok != (err == nil) || err != nil && (!errors.As(err, &e) || e.Code != "server_here" || !strings.Contains(e.Why, "/etc/")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

type leaveAgent struct {
	agentv1connect.UnimplementedAgentServiceHandler
	containerv1connect.UnimplementedContainerServiceHandler
}

func (leaveAgent) ListComponents(context.Context, *connect.Request[agentv1.ListComponentsRequest]) (*connect.Response[agentv1.ListComponentsResponse], error) {
	return connect.NewResponse(&agentv1.ListComponentsResponse{Components: []*agentv1.ComponentInstance{{Name: "gvisor", Component: "c/gvisor"}, {Name: "bridge", Component: "net/bridge"}}}), nil
}

func (leaveAgent) List(context.Context, *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	w := func(handle string, labels map[string]string) *containerv1.Workload {
		return &containerv1.Workload{Handle: handle, State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, Spec: &containerv1.WorkloadSpec{WorkloadId: handle, Labels: labels}}
	}
	return connect.NewResponse(&containerv1.ListResponse{Workloads: []*containerv1.Workload{
		w("k-mine", map[string]string{sandbox.LabelSandbox: "sandbox_1\x1b[2J"}), w("k-api", map[string]string{deploy.LabelManaged: "1", deploy.LabelResource: "res_1"}), w("k-database", map[string]string{"app": "db"}), w("k-plain", nil),
	}}), nil
}

// toServer sends every call to a test server, whatever host it names.
type toServer struct{ u *url.URL }

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = s.u.Scheme, s.u.Host
	return http.DefaultTransport.RoundTrip(r)
}

// leave deletes what it lists, so it lists what the other Kild runs, services too, and nothing else.
func TestLeaveListsOnlyWhatKildRuns(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(agentv1connect.NewAgentServiceHandler(leaveAgent{}))
	path, h := containerv1connect.NewContainerServiceHandler(leaveAgent{})
	mux.Handle("/components/gvisor"+path, http.StripPrefix("/components/gvisor", h))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	work, err := leftHere(t.Context(), agent.Over(&http.Client{Transport: toServer{u}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(work) != 2 || work[0].handle != "k-mine" || strings.ContainsRune(work[0].name, '\x1b') || work[1].handle != "k-api" || work[1].name != "res_1" || work[1].kind != "service" {
		t.Fatalf("%+v", work)
	}
}
