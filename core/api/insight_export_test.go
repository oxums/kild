package api

import "github.com/lu2000luk/kild/core/insight"

// SetInsightMetrics replaces the telemetry store right-sizing and capacity
// read (tests in package api_test); the returned func restores it.
func SetInsightMetrics(m insight.Metrics) func() {
	insightMetricsOverride = m
	return func() { insightMetricsOverride = nil }
}
