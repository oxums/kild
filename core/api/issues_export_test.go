package api

import (
	"context"
	"time"

	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
)

// PrintLog puts lines in a service's log: what the app printed, or Kild's own words about it.
func (s *Server) PrintLog(resourceID, deploymentID, stream string, app bool, texts ...string) {
	s.logs.appendAt(resourceID, deploymentID, stream, time.Time{}, logMeta{app: app}, texts...)
}

// CollectedLine puts a line in the log as the collector does it for a workload with these labels.
func (s *Server) CollectedLine(labels map[string]string, stream string, at time.Time, text string) {
	s.collectedLine(labels, telemetry.Line{Time: at, Stream: stream, Text: text})
}

// CollectedSince is where the collector goes on with a stream after a restart.
func (s *Server) CollectedSince(labels map[string]string, stream string, created time.Time) time.Time {
	return s.collectedSince(context.Background(), labels, stream, created)
}

// PrintFunctionLog is what one run of a function printed.
func (s *Server) PrintFunctionLog(resourceID, deploymentID string, lines ...functions.LogLine) {
	s.functionLogLines(resourceID, deploymentID, "stderr", lines)
}

// Move runs a deployment's version again, as for a machine that is drained.
func (s *Server) Move(ctx context.Context, id string) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		d, err := tx.GetDeployment(ctx, id)
		if err == nil {
			_, err = s.deploy.Redeploy(ctx, tx, d, "Moved")
		}
		return err
	})
}

// RedactLine is a log line as it is kept.
func (s *Server) RedactLine(resourceID, text string) string { return s.redactLine(resourceID, text) }

// IssuesBeingRead says whether a request of an SDK is being read right now.
func (s *Server) IssuesBeingRead() bool {
	g := s.issues().gate
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.open) > 0
}
