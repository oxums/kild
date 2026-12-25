package api

import (
	"context"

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
	if w := s.cannotRun(ctx, config.Instance, image, arch); w != nil {
		return w.Message
	}
	return ""
}
