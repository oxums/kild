package deploy

import (
	"cmp"
	"context"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Logins answers which registry logins a workload and a build get (core/reglogin, D372).
type Logins interface {
	// ForImage is the login for an image of a project, found by its environment
	// when only that is known; nil: none. It logs what it could not find out:
	// an image that is on the machine already starts without a login.
	ForImage(ctx context.Context, project, environment, image string) *containerv1.ImageAuth
	// ForBuild are the logins for a build's base images; notes go into its log.
	ForBuild(ctx context.Context, project string) (logins []*builderv1.RegistryLogin, notes []string)
}

// labelSandboxEnv is core/sandbox.LabelEnv: a sandbox's labels name no project.
const labelSandboxEnv = "kild.sandbox.environment"

// loginClient gives every workload the login its image needs, here and nowhere
// else, so that no caller can forget it. The login travels beside the spec: it
// is not part of what a backend compares, keeps or shows.
//
// A request with an empty login gets none: a wake asks first without (wake.go).
type loginClient struct {
	containerv1connect.ContainerServiceClient
	logins Logins
}

func (c loginClient) auth(ctx context.Context, s *containerv1.WorkloadSpec) *containerv1.ImageAuth {
	ref := s.GetImage().GetRef()
	if ref == "" {
		return nil
	}
	l := s.GetLabels()
	env := l[LabelEnvironment]
	if env == "" {
		env = l[labelSandboxEnv]
	}
	// Helpers of backups and upgrades carry no such label: their context says whose they are.
	return c.logins.ForImage(ctx, cmp.Or(l[LabelProject], registry.Project(ctx)), env, ref)
}

func (c loginClient) Apply(ctx context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	if req.Msg.ImageAuth == nil {
		req.Msg.ImageAuth = c.auth(ctx, req.Msg.GetSpec())
	}
	return c.ContainerServiceClient.Apply(ctx, req)
}

func (c loginClient) Validate(ctx context.Context, req *connect.Request[containerv1.ValidateRequest]) (*connect.Response[containerv1.ValidateResponse], error) {
	if req.Msg.ImageAuth == nil {
		req.Msg.ImageAuth = c.auth(ctx, req.Msg.GetSpec())
	}
	return c.ContainerServiceClient.Validate(ctx, req)
}

// giveLogins sets a build's registry logins. The code of a fork gets none: its
// Dockerfile could send them anywhere.
func (e *Engine) giveLogins(ctx context.Context, in build.IsolatedBuild, req *builderv1.BuildRequest) {
	req.RegistryLogins = nil
	if e.logins == nil {
		return
	}
	logins, notes := e.logins.ForBuild(ctx, in.Project)
	if in.Untrusted {
		if len(logins) > 0 {
			in.Log("Note: this code comes from a fork, so its build gets no registry logins. A private base image can only come from the pull-through cache, which uses the logins for all of Kild")
		}
		return
	}
	for _, n := range notes {
		in.Log("Note: " + n)
	}
	req.RegistryLogins = logins
}
