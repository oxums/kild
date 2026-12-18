package isolate

import (
	"encoding/json"
	"net/url"
)

// Signals is what KILD_TELEMETRY asks a function's runtime to send (D130;
// core/functions sets it, the bootstrap's telemetry.ts reads it too).
type Signals struct {
	Traces  bool    `json:"traces"`
	Logs    bool    `json:"logs"`
	Metrics bool    `json:"metrics"`
	Sample  float64 `json:"sample"`
}

// SignalsOf reads env's KILD_TELEMETRY (all off when unset or invalid).
func SignalsOf(env map[string]string) Signals {
	var s Signals
	_ = json.Unmarshal([]byte(env["KILD_TELEMETRY"]), &s) // invalid: all off
	return s
}

// OTLPAddress is the host:port of an http:// OTLP endpoint (OTEL_EXPORTER_OTLP_ENDPOINT); "" otherwise.
func OTLPAddress(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return ""
	}
	return u.Host
}
