package api

import (
	"context"

	"github.com/lu2000luk/kild/core/config"
)

// CannotRun says why image is refused for arch, "" when it is not.
func (s *Server) CannotRun(ctx context.Context, image, arch string) string {
	if w := s.cannotRun(ctx, config.Instance, nil, "", image, arch); w != nil {
		return w.Message
	}
	return ""
}
