package otlp

import (
	"bytes"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHexIDsToBase64(t *testing.T) {
	in := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b174","parentSpanId":"","name":"x","startTimeUnixNano":1734190000123456789}]}]}]}`)
	b, err := hexIDsToBase64(in)
	if err != nil {
		t.Fatal(err)
	}
	req := &coltracepb.ExportTraceServiceRequest{}
	if err := protojson.Unmarshal(b, req); err != nil {
		t.Fatal(err)
	}
	sp := req.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if len(sp.TraceId) != 16 || len(sp.SpanId) != 8 || sp.TraceId[0] != 0x5b {
		t.Fatalf("ids %x %x", sp.TraceId, sp.SpanId)
	}
	if sp.StartTimeUnixNano != 1734190000123456789 || !bytes.Contains(b, []byte("1734190000123456789")) {
		t.Fatalf("timestamp lost precision: %d", sp.StartTimeUnixNano)
	}
}
