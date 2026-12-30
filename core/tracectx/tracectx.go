// Package tracectx is what the routers and the functions share about traces:
// W3C trace context, sampling by trace id and the names of header attributes.
package tracectx

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strings"
)

// Parse reads a W3C traceparent (version 00 and future versions,
// www.w3.org/TR/trace-context/#traceparent-header); ok is false when invalid.
func Parse(v string) (traceID, parent string, ok bool) {
	p := strings.Split(strings.TrimSpace(v), "-")
	if len(p) < 4 || len(p[0]) != 2 || p[0] == "ff" || len(p[1]) != 32 || len(p[2]) != 16 || (p[0] == "00" && len(p) != 4) {
		return "", "", false
	}
	for _, x := range p[:3] {
		if _, err := hex.DecodeString(x); err != nil || strings.ToLower(x) != x {
			return "", "", false
		}
	}
	if strings.Trim(p[1], "0") == "" || strings.Trim(p[2], "0") == "" {
		return "", "", false
	}
	return p[1], p[2], true
}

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

// Span is one span's place in its trace.
type Span struct{ TraceID, SpanID, Parent string }

// Begin makes a span that continues the traceparent v, or starts a trace;
// ok is false when the ratio leaves the trace out.
func Begin(v string, ratio float64) (s Span, ok bool) {
	s.TraceID, s.Parent, ok = Parse(v)
	if !ok {
		s.TraceID, s.Parent = randHex(16), ""
	}
	id, _ := hex.DecodeString(s.TraceID)
	s.SpanID = randHex(8)
	return s, Sampled(id, ratio)
}

// Pass puts the span into h, as the parent of whatever h is sent to.
func (s Span) Pass(h http.Header) {
	h.Set("Traceparent", "00-"+s.TraceID+"-"+s.SpanID+"-01")
	h.Del("Tracestate") // its entries were the parent's; ours carries none
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// private headers carry credentials: they never become attributes, whatever the settings name.
var private = map[string]bool{"cookie": true, "set-cookie": true, "authorization": true, "proxy-authorization": true}

// Names splits a comma-separated setting of header names, without those that carry credentials.
func Names(list string) []string {
	var out []string
	for n := range strings.SplitSeq(list, ",") {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" && !private[n] && !strings.HasPrefix(n, "x-kild-") {
			out = append(out, n)
		}
	}
	return out
}

// The attribute prefixes of OpenTelemetry's HTTP conventions.
const (
	Request  = "http.request.header."
	Response = "http.response.header."
)

// Headers adds the headers of h that names (from Names) lists to attrs.
func Headers(attrs map[string]string, prefix string, h http.Header, names []string) {
	for _, n := range names {
		if v := h.Values(n); len(v) > 0 {
			attrs[prefix+n] = strings.Join(v, ", ")
		}
	}
}
