package api

import (
	"context"
	"errors"

	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/doctor"
)

// SetDoctorProbe replaces the host the server inspects (tests in package api_test); the returned func restores it.
func SetDoctorProbe(p *doctor.Probe) func() {
	old := doctorProbe
	doctorProbe = func() *doctor.Probe { return p }
	return func() { doctorProbe = old }
}

// CannotRun says why image is refused for arch, "" when it is not.
func (s *Server) CannotRun(ctx context.Context, image, arch string) string {
	if w := s.cannotRun(ctx, config.Instance, nil, "", image, arch); w != nil {
		return w.Message
	}
	return ""
}

// UpdateRuns is what an automatic update of env's only service asks before it takes image.
func (s *Server) UpdateRuns(ctx context.Context, project, env, image, running string) error {
	rev, err := s.st.GetRevision(ctx, env, 0)
	if err != nil {
		return err
	}
	for id := range rev.Document.Resources {
		return updateHost{s}.Runs(ctx, autoupdate.Service{ProjectID: project, EnvironmentID: env, ResourceID: id}, image, running)
	}
	return errors.New("the environment has no service")
}

// SandboxRuns is what a sandbox of image asks on a machine of arch.
func (s *Server) SandboxRuns(ctx context.Context, image, arch string) error {
	return s.sandboxRunsOn(ctx, config.Instance, "", image, arch)
}
