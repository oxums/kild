package live

import (
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/domain"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

// KindResourceStatus events carry a JSON StatusChange (camelCase) and are sent typed.
const KindResourceStatus = "resource.status"

var statusJSON = protojson.UnmarshalOptions{DiscardUnknown: true}

// Encode maps a domain event to its wire form. Typed payloads in ev.Data
// (metrics, wires, logs, status, pull) use the typed oneof; resource.status JSON is
// decoded into StatusChange; any other payload goes out as json bytes.
func Encode(ev domain.Event) *livev1.Event {
	out := &livev1.Event{Seq: ev.Seq, Topic: ev.Topic, Kind: ev.Kind, Id: ev.SubjectID}
	if !ev.Time.IsZero() {
		out.TimeMs = ev.Time.UnixMilli()
	}
	switch d := ev.Data.(type) {
	case *livev1.MetricsSample:
		out.Payload = &livev1.Event_Metrics{Metrics: d}
		return out
	case *livev1.WireTraffic:
		out.Payload = &livev1.Event_Wires{Wires: d}
		return out
	case *livev1.LogLines:
		out.Payload = &livev1.Event_Logs{Logs: d}
		return out
	case *livev1.StatusChange:
		out.Payload = &livev1.Event_Status{Status: d}
		return out
	case *livev1.ImagePull:
		out.Payload = &livev1.Event_Pull{Pull: d}
		return out
	}
	if len(ev.Payload) == 0 {
		return out
	}
	if ev.Kind == KindResourceStatus {
		var sc livev1.StatusChange
		if statusJSON.Unmarshal(ev.Payload, &sc) == nil {
			out.Payload = &livev1.Event_Status{Status: &sc}
			return out
		}
	}
	out.Payload = &livev1.Event_Json{Json: ev.Payload}
	return out
}
