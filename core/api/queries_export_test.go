package api

import (
	"context"

	"github.com/lu2000luk/kild/core/telemetry/ql"
)

// SetQueryBackend replaces the telemetry store queries run on (tests in
// package api_test); the returned func restores it.
func SetQueryBackend(b ql.Backend) func() {
	qlBackendOverride = b
	return func() { qlBackendOverride = nil }
}

// SavedQueryText resolves a saved query as a release analysis does: no
// person, only the query's sharing against the project.
func (s *Server) SavedQueryText(ctx context.Context, id, projectID string) (string, error) {
	return s.savedQueryText(ctx, id, projectID, "", true)
}
