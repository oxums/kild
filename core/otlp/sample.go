package otlp

import (
	"strconv"

	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// AttrSampleRatio is a resource attribute that asks the receiver to keep
// only that share of the workload's traces (0 to 1), chosen by trace id. Kild
// sets it on functions whose runtime cannot sample by itself (Deno exports
// every span, D130); it can only lower what a workload sends.
const AttrSampleRatio = "kild.sample_ratio"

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
