package api

import (
	"context"

	"github.com/lu2000luk/kild/core/coding"
)

// DevboxBuild builds a dev box's Dockerfile, as its setup does.
func (s *Server) DevboxBuild(ctx context.Context, b coding.DevBuild) (string, error) {
	return s.devboxBuild(ctx, b)
}
