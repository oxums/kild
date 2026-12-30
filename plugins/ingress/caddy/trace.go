package caddy

import (
	"net/http"
	"strings"

	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	"github.com/lu2000luk/kild/core/tracectx"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Spans of requests (D462): on routes with tracing the http.handlers.kild_trace
// module continues the request's trace or starts one, hands the upstream the
// router's own span as its parent, and notes that span for the access log,
// which carries it to the core (parseAccess). It runs before the gate and the
// rules, so what they answer is traced too.

func init() { caddyv2.RegisterModule(traceHandler{}) }

const (
	spanLogKey   = "kild_span"
	parentLogKey = "kild_parent_span"
	clientLogKey = "kild_client"
	schemeLogKey = "kild_scheme"
)

type traceHandler struct {
	Ratio float64 `json:"ratio"`
}

func (traceHandler) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.handlers.kild_trace", New: func() caddyv2.Module { return new(traceHandler) }}
}

func (h *traceHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	if span, ok := tracectx.Begin(r.Header.Get("Traceparent"), h.Ratio); ok {
		span.Pass(r.Header)
		logField(r, spanLogKey, span.SpanID)
		logField(r, parentLogKey, span.Parent)
		logField(r, clientLogKey, clientIP(r))
		logField(r, schemeLogKey, scheme(r))
	}
	return next.ServeHTTP(w, r)
}

// tracings are the routes with tracing, by id.
func tracings(routes []*ingressv1.HttpRoute) *map[string]*ingressv1.Tracing {
	out := map[string]*ingressv1.Tracing{}
	for _, rt := range routes {
		if rt.Tracing != nil {
			out[rt.Id] = rt.Tracing
		}
	}
	return &out
}

var tlsVersions = map[uint16]string{0x0301: "1.0", 0x0302: "1.1", 0x0303: "1.2", 0x0304: "1.3"}

// span fills the entry's span from the line, when its request has one.
func (a *accessLine) span(e *ingressv1.AccessLogEntry, t *ingressv1.Tracing) {
	if a.Span == "" {
		return
	}
	e.SpanId, e.ParentSpanId = a.Span, a.Parent
	e.DurationUs = int64(a.Duration * 1e6)
	e.StartUs = int64(a.TS*1e6) - e.DurationUs // the line is written when the request ends
	e.Attributes = map[string]string{}
	for k, v := range map[string]string{"client.address": a.Client, "url.scheme": a.Scheme, "network.protocol.version": strings.TrimSuffix(strings.TrimPrefix(a.Request.Proto, "HTTP/"), ".0"),
		"tls.protocol.version": tlsVersions[a.Request.TLS.Version]} {
		if v != "" {
			e.Attributes[k] = v
		}
	}
	tracectx.Headers(e.Attributes, tracectx.Request, a.Request.Headers, t.GetRequestHeaders())
	tracectx.Headers(e.Attributes, tracectx.Response, a.RespHeaders, t.GetResponseHeaders())
}
