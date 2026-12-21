package parity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// P3b saved queries and log-based metrics (docs/30, queries builder, D213,
// D279-D282): a query saved for the project becomes a metric, log lines sent
// over OTLP after that are counted as they arrive, and the metric reads back
// through the query language as kild_log_<name>, split by environment.

func TestQueriesLogMetric(t *testing.T) {
	c := item(t, "queries.log-metric")
	p := newProject(t, c)
	id := p.service(t, "worker", nil, nil)
	p.deployOne(t, id)
	o := otlpOf(t, c, id)
	opsSet(t, c, "queries.metrics.interval", 10_000) // the shortest interval: a point closes every 10s

	marker := fmt.Sprintf("parity-lm-%d", time.Now().UnixNano())
	var saved struct {
		ID    string `json:"id"`
		Share string `json:"share"`
	}
	c.ok(t, "POST", "/v1/queries", map[string]any{"name": "Parity warnings", "query": `logs{"` + marker + `" level>=warn}`, "share": "project", "projectId": p.ID}, &saved)
	if saved.ID == "" || saved.Share != "project" {
		t.Fatalf("saved query: %+v", saved)
	}
	var m struct {
		Stored string `json:"stored"`
	}
	name := strings.ReplaceAll(marker, "-", "_")
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/log-metrics", map[string]any{"name": name, "query": `logs{"` + marker + `" level>=warn}`, "savedQuery": saved.ID}, &m)
	if m.Stored != "kild_log_"+name {
		t.Fatalf("stored as %q", m.Stored)
	}

	// Three matching lines and one that the filter leaves out.
	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", "worker")}}
	var recs []*logspb.LogRecord
	for i, sev := range []logspb.SeverityNumber{logspb.SeverityNumber_SEVERITY_NUMBER_WARN, logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, logspb.SeverityNumber_SEVERITY_NUMBER_WARN, logspb.SeverityNumber_SEVERITY_NUMBER_INFO} {
		recs = append(recs, &logspb.LogRecord{TimeUnixNano: uint64(time.Now().UnixNano()) + uint64(i), SeverityNumber: sev,
			Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: marker + " line"}}})
	}
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: res, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: recs}}}}}
	if code, body := o.post(t, "/v1/logs", "application/x-protobuf", o.auth(), mustProto(t, logs)); code != 200 {
		t.Fatalf("POST /v1/logs: %d %s", code, body)
	}

	var out struct {
		Series []struct {
			Labels map[string]string `json:"labels"`
			Points [][]float64       `json:"points"`
		} `json:"series"`
	}
	var raw string
	eventually(t, func() string { return "the metric never counted 3 lines: " + raw }, func() bool {
		now := time.Now().UnixMilli()
		code, _, b, _ := c.raw("POST", "/v1/projects/"+p.ID+"/telemetry/query", map[string]any{"query": "metric " + m.Stored + " rollup sum by environment", "start": now - 10*60_000, "end": now + 60_000})
		raw = string(b)
		out.Series = nil
		if code != 200 || json.Unmarshal(b, &out) != nil {
			return false
		}
		sum := 0.0
		for _, s := range out.Series {
			for _, pt := range s.Points {
				if len(pt) == 2 {
					sum += pt[1]
				}
			}
		}
		return sum == 3 && len(out.Series) == 1 && out.Series[0].Labels["environment"] != ""
	})

	// Deleting the saved query asks for its name first (a dangerous action).
	if code, _, _, _ := c.raw("DELETE", "/v1/queries/"+saved.ID, nil); code != 428 {
		t.Errorf("delete without confirm: %d, want 428", code)
	}
}
