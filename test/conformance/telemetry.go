package conformance

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
)

func telemetryClient(t *T) telemetryv1connect.TelemetryServiceClient {
	c := t.Conn()
	return telemetryv1connect.NewTelemetryServiceClient(c.HTTPClient, c.BaseURL)
}

func telemetryCaps(t *T) *telemetryv1.Capabilities {
	res, err := telemetryClient(t).GetCapabilities(t.Context(), connect.NewRequest(&telemetryv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

// telemetryLog ingests one log record for a service of its own, so scenarios never see each other's data.
func telemetryLog(t *T, service, body string) *telemetryv1.LogRecord {
	r := &telemetryv1.LogRecord{TimeMs: time.Now().UnixMilli(), Level: "error", Body: body,
		Labels: map[string]string{"service": service}, Attributes: map[string]string{"user_id": "42"}}
	res, err := telemetryClient(t).Ingest(t.Context(), connect.NewRequest(&telemetryv1.IngestRequest{Logs: []*telemetryv1.LogRecord{r}}))
	t.Must(err, "Ingest")
	if res.Msg.Accepted != 1 {
		t.Fatalf("Ingest accepted %d of 1 records (rejected %d)", res.Msg.Accepted, res.Msg.Rejected)
	}
	return r
}

func init() {
	Register("telemetry",
		Scenario{Name: "capabilities", Description: "capabilities name at least one signal", Run: func(t *T) {
			if c := telemetryCaps(t); c == nil || !c.Logs && !c.Metrics && !c.Traces {
				t.Errorf("no signals in capabilities: %v", c)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts the Kild filter syntax and points at a syntax error by offset", Run: func(t *T) {
			c := telemetryClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&telemetryv1.ValidateRequest{Query: `service=api level>=warn @user_id=42 "connection refused"`}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid query rejected at %q: %s", e.Path, e.Message)
			}
			res, err = c.Validate(t.Context(), connect.NewRequest(&telemetryv1.ValidateRequest{Query: `service=api "unterminated`}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 || !strings.HasPrefix(errs[0].Path, "/") {
				t.Errorf("an unterminated quote should fail with a /<offset> path, got %v", errs)
			}
		}},
		Scenario{Name: "ingest-search", Description: "an ingested log is found by label, attribute and body search", Run: func(t *T) {
			if !telemetryCaps(t).GetLogs() {
				t.Skipf("no logs")
			}
			svc := "conf-search-" + randID()
			r := telemetryLog(t, svc, "conformance needle "+svc)
			for _, q := range []string{"service=" + svc, "service=" + svc + " @user_id=42", "service=" + svc + " level>=warn", `"needle ` + svc + `"`} {
				res, err := telemetryClient(t).SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: q, StartMs: r.TimeMs - 60_000, Limit: 10}))
				t.Must(err, "SearchLogs "+q)
				if len(res.Msg.Records) != 1 || res.Msg.Records[0].Body != r.Body {
					t.Errorf("query %q found %d records, want the ingested one", q, len(res.Msg.Records))
				}
			}
			res, err := telemetryClient(t).SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: "service=" + svc + " level>=fatal", StartMs: r.TimeMs - 60_000}))
			t.Must(err, "SearchLogs")
			if len(res.Msg.Records) != 0 {
				t.Errorf("level>=fatal matched an error record")
			}
		}},
		Scenario{Name: "search-pages", Description: "SearchLogs cursors page without repeats or gaps, both directions, and newer records do not shift pages", Run: func(t *T) {
			if !telemetryCaps(t).GetLogs() {
				t.Skipf("no logs")
			}
			c := telemetryClient(t)
			svc := "conf-pages-" + randID()
			base := time.Now().Add(-time.Minute).UnixMilli()
			var recs []*telemetryv1.LogRecord
			for i, ms := range []int64{0, 1000, 2000, 2000, 3000, 4000, 5000} { // a tie at 2000
				recs = append(recs, &telemetryv1.LogRecord{TimeMs: base + ms, Level: "info", Body: fmt.Sprintf("page %d", i), Labels: map[string]string{"service": svc}})
			}
			_, err := c.Ingest(t.Context(), connect.NewRequest(&telemetryv1.IngestRequest{Logs: recs}))
			t.Must(err, "Ingest")
			for _, asc := range []bool{false, true} {
				seen := map[string]bool{}
				var order []int64
				cursor, end := "", int64(0) // newest first: open-ended, so the newer record is in range
				if asc {
					end = base + 6000
				}
				for page := 0; page < 10; page++ {
					res, err := c.SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: "service=" + svc, StartMs: base - 1000, EndMs: end, Limit: 2, Cursor: cursor, Ascending: asc}))
					t.Must(err, "SearchLogs page")
					for _, r := range res.Msg.Records {
						if seen[r.Body] {
							t.Fatalf("ascending=%v: %q returned twice", asc, r.Body)
						}
						seen[r.Body] = true
						order = append(order, r.TimeMs)
					}
					if page == 0 && !asc { // a newer record must not shift the next pages
						telemetryLog(t, svc, "newer")
					}
					if cursor = res.Msg.NextCursor; cursor == "" {
						break
					}
				}
				if len(seen) != len(recs) || seen["newer"] {
					t.Errorf("ascending=%v: paged %d records %v, want the %d ingested first", asc, len(seen), seen, len(recs))
				}
				for i := 1; i < len(order); i++ {
					if (asc && order[i] < order[i-1]) || (!asc && order[i] > order[i-1]) {
						t.Errorf("ascending=%v: out of order: %v", asc, order)
						break
					}
				}
			}
			_, err = c.SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: "service=" + svc, Cursor: "not-a-cursor"}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("a garbled cursor should answer InvalidArgument, got %v", err)
			}
		}},
		Scenario{Name: "metrics", Description: "ingested points come back as a series from QueryMetrics", Run: func(t *T) {
			if !telemetryCaps(t).GetMetrics() {
				t.Skipf("no metrics")
			}
			svc := "conf-metrics-" + randID()
			now := time.Now().UnixMilli()
			var pts []*telemetryv1.MetricPoint
			for i := int64(0); i < 5; i++ {
				pts = append(pts, &telemetryv1.MetricPoint{Name: "conf_requests", Labels: map[string]string{"service": svc}, TimeMs: now - i*1000, Value: float64(i)})
			}
			_, err := telemetryClient(t).Ingest(t.Context(), connect.NewRequest(&telemetryv1.IngestRequest{Metrics: pts}))
			t.Must(err, "Ingest")
			res, err := telemetryClient(t).QueryMetrics(t.Context(), connect.NewRequest(&telemetryv1.QueryMetricsRequest{
				Query: "conf_requests service=" + svc, StartMs: now - 10_000, EndMs: now + 1000, StepMs: 1000}))
			t.Must(err, "QueryMetrics")
			if len(res.Msg.Series) != 1 || len(res.Msg.Series[0].Points) == 0 {
				t.Errorf("want one series with points, got %v", res.Msg.Series)
			}
		}},
		Scenario{Name: "tail", Description: "TailLogs sends matching backfill, then new records live", Run: func(t *T) {
			if !telemetryCaps(t).GetLogs() {
				t.Skipf("no logs")
			}
			svc := "conf-tail-" + randID()
			telemetryLog(t, svc, "before "+svc)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			stream, err := telemetryClient(t).TailLogs(ctx, connect.NewRequest(&telemetryv1.TailLogsRequest{Query: "service=" + svc, Backfill: 10}))
			t.Must(err, "TailLogs")
			defer func() { _ = stream.Close() }()
			sawBefore := false
			for stream.Receive() {
				for _, r := range stream.Msg().Records {
					if r.Labels["service"] != svc {
						t.Fatalf("tail filtered by %s sent %v", svc, r.Labels)
					}
					switch r.Body {
					case "before " + svc:
						sawBefore = true
						telemetryLog(t, svc, "after "+svc)
					case "after " + svc:
						return
					}
				}
			}
			t.Errorf("tail ended early (backfill seen: %v): %v", sawBefore, stream.Err())
		}},
		Scenario{Name: "usage", Description: "Usage reports stored records and retention", Run: func(t *T) {
			telemetryLog(t, "conf-usage-"+randID(), "usage")
			res, err := telemetryClient(t).Usage(t.Context(), connect.NewRequest(&telemetryv1.UsageRequest{}))
			t.Must(err, "Usage")
			if res.Msg.Records == 0 || res.Msg.RetentionMs <= 0 {
				t.Errorf("Usage after an ingest: %v", res.Msg)
			}
		}},
		Scenario{Name: "survive-restart", Description: "the store serves again after a restart (records may be lost; queries must work)", Run: func(t *T) {
			t.Restart()
			svc := "conf-restart-" + randID()
			r := telemetryLog(t, svc, "after restart")
			res, err := telemetryClient(t).SearchLogs(t.Context(), connect.NewRequest(&telemetryv1.SearchLogsRequest{Query: "service=" + svc, StartMs: r.TimeMs - 60_000}))
			t.Must(err, "SearchLogs")
			if len(res.Msg.Records) != 1 {
				t.Errorf("record ingested after the restart not found")
			}
			_, err = telemetryClient(t).Usage(t.Context(), connect.NewRequest(&telemetryv1.UsageRequest{}))
			t.Must(err, "Usage")
		}},
	)
}
