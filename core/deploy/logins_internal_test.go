package deploy

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

type fakeLogins struct{ asked []string }

func (f *fakeLogins) ForImage(_ context.Context, project, environment, img string) *containerv1.ImageAuth {
	f.asked = append(f.asked, project+" "+environment+" "+img)
	return &containerv1.ImageAuth{Server: "ghcr.io", Username: "me", Password: "secret"}
}

func (f *fakeLogins) ForBuild(context.Context, string) ([]*builderv1.RegistryLogin, []string) {
	return []*builderv1.RegistryLogin{{Server: "ghcr.io", Password: "secret"}}, []string{"one note"}
}

type applied struct {
	containerv1connect.ContainerServiceClient
	req *containerv1.ApplyRequest
}

func (a *applied) Apply(_ context.Context, r *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	a.req = r.Msg
	return connect.NewResponse(&containerv1.ApplyResponse{}), nil
}

// Every workload gets the login of its own project, beside the spec and never in it.
func TestLoginClient(t *testing.T) {
	logins, backend := &fakeLogins{}, &applied{}
	c := loginClient{backend, logins}
	for _, l := range []map[string]string{
		{LabelProject: "prj_1", LabelEnvironment: "env_1"},
		{labelSandboxEnv: "env_2"}, // a sandbox
		nil,                        // a helper of Kild's own
	} {
		spec := &containerv1.WorkloadSpec{Labels: l, Image: &containerv1.Image{Ref: "ghcr.io/acme/x"}}
		if _, err := c.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: spec})); err != nil {
			t.Fatal(err)
		}
		if backend.req.GetImageAuth().GetPassword() != "secret" || strings.Contains(backend.req.GetSpec().String(), "secret") {
			t.Errorf("%v: %v", l, backend.req)
		}
	}
	// A wake starts what is on the machine: nobody is asked for a login.
	wake := &containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{Image: &containerv1.Image{Ref: "ghcr.io/acme/x"}}, ImageAuth: &containerv1.ImageAuth{}}
	if _, err := c.Apply(t.Context(), connect.NewRequest(wake)); err != nil || backend.req.GetImageAuth().GetPassword() != "" {
		t.Errorf("a wake: %v, %v", backend.req, err)
	}
	if got := strings.Join(logins.asked, "|"); got != "prj_1 env_1 ghcr.io/acme/x| env_2 ghcr.io/acme/x|  ghcr.io/acme/x" {
		t.Errorf("asked %q", got)
	}
}

// Code from a fork is built without a login, and the log says so.
func TestBuildLogins(t *testing.T) {
	e := &Engine{logins: &fakeLogins{}}
	for _, fork := range []bool{false, true} {
		var log strings.Builder
		req := &builderv1.BuildRequest{RegistryLogins: []*builderv1.RegistryLogin{{Password: "left over"}}}
		e.giveLogins(t.Context(), build.IsolatedBuild{Project: "prj_1", Untrusted: fork, Log: func(s string) { log.WriteString(s) }}, req)
		if fork && (len(req.RegistryLogins) != 0 || !strings.Contains(log.String(), "comes from a fork")) ||
			!fork && (len(req.RegistryLogins) != 1 || req.RegistryLogins[0].Server != "ghcr.io" || !strings.Contains(log.String(), "one note")) {
			t.Errorf("fork %v: %v, log %q", fork, req.RegistryLogins, log.String())
		}
	}
}
