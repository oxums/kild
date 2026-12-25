package api

import (
	"time"

	"github.com/lu2000luk/kild/core/functions"
)

// PrintLog puts lines in a service's log: what the app printed, or Kild's own words about it.
func (s *Server) PrintLog(resourceID, deploymentID, stream string, app bool, texts ...string) {
	s.logs.appendAt(resourceID, deploymentID, stream, time.Time{}, logMeta{app: app}, texts...)
}

// PrintFunctionLog is what one run of a function printed.
func (s *Server) PrintFunctionLog(resourceID, deploymentID string, lines ...functions.LogLine) {
	s.functionLogLines(resourceID, deploymentID, "stderr", lines)
}

// RedactLine is a log line as it is kept.
func (s *Server) RedactLine(resourceID, text string) string { return s.redactLine(resourceID, text) }
