package otlp

import (
	"encoding/binary"
	"strconv"

	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// AttrSampleRatio is a resource attribute that asks the receiver to keep
// only that share of the workload's traces (0 to 1), chosen by trace id. Kild
// sets it on functions whose runtime cannot sample by itself (Deno exports
// every span, D130); it can only lower what a workload sends.
const AttrSampleRatio = "kild.sample_ratio"

// Sampled is OpenTelemetry's TraceIdRatioBased decision over the trace id's
// last 56 bits (the random part in W3C Trace Context level 2): the same id
// gives the same answer everywhere, so a trace is kept or dropped whole.
// The isolate prelude (plugins/function/internal/isolate/telemetry.ts) samples the same way.
func Sampled(traceID []byte, ratio float64) bool {
	switch {
	case ratio >= 1:
		return true
	case ratio <= 0 || len(traceID) != 16:
		return false
	}
	return binary.BigEndian.Uint64(traceID[8:])&(1<<56-1) < uint64(ratio*(1<<56))
}

// sampleRatio is a resource's kild.sample_ratio (1 when unset or invalid).
func sampleRatio(res *resourcepb.Resource) float64 {
	for _, kv := range res.GetAttributes() {
		if kv.Key == AttrSampleRatio {
			if f, err := strconv.ParseFloat(anyString(kv.Value), 64); err == nil {
				return f
			}
		}
	}
	return 1
}
