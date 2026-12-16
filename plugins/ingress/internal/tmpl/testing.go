package tmpl

import (
	"context"
	"encoding/json"
	"strings"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// TestConfig is a config for tests and conformance: Kild writes the files
// but runs no router, and certificates are self-signed.
var TestConfig = json.RawMessage(`{"manage":false,"validate":false,"autoTls":"self-signed","statusMillis":100,"accessLogs":false}`)

// NewForTest makes a configured router with its state in dir.
func NewForTest(f *Flavor, dir string, cfg json.RawMessage) (*Router, error) {
	r, err := New(f, &sdk.Env{InstanceID: "test", StateDir: dir, Logger: sdk.NewLogger(&strings.Builder{}, "error")})
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = TestConfig
	}
	sch, err := schema.Compile(r.Plugin().Info.InstanceSchema)
	if err != nil {
		return nil, err
	}
	merged := sch.Defaults()
	over := map[string]any{}
	_ = json.Unmarshal(cfg, &over)
	for k, v := range over {
		merged[k] = v
	}
	raw, _ := json.Marshal(merged)
	return r, r.configure(context.Background(), raw)
}

// SampleTable is a table exercising every template branch.
func SampleTable() *ingressv1.RouteSnapshot {
	active := func(addr string) *ingressv1.Endpoint {
		return &ingressv1.Endpoint{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}
	}
	return &ingressv1.RouteSnapshot{Generation: 7, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "web:80", Hosts: []string{"app.example.com", "*.apps.example.com"}, PathPrefix: "/",
			Endpoints: []*ingressv1.Endpoint{active("10.0.3.7:8080"), {Address: "10.0.3.8:8080", State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING}},
			Tls:       &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO}, Websockets: true, Sticky: true, TimeoutMs: 30000,
			RequestHeaders: map[string]string{"X-Env": "prod $1 100%"}, ResponseHeaders: map[string]string{"X-Frame-Options": "DENY"},
			RulesJson: `[{"id":"admin","when":{"field":"path","op":"prefix","value":"/admin"},"then":{"type":"block"}},` +
				`{"id":"tenant","then":{"type":"headers","headers":[{"where":"request","name":"X-Tenant","value":"a"},{"name":"X-Served-By","value":"kild"}]}},` +
				`{"id":"api","when":{"field":"path","op":"prefix","value":"/v2"},"then":{"type":"route","service":"svc2"}}]`,
			RuleTargets: map[string]*ingressv1.RuleTarget{"svc2": {Endpoints: []*ingressv1.Endpoint{active("10.0.4.1:9000")}}}},
		{Id: "web:80:api", Hosts: []string{"app.example.com"}, PathPrefix: "/api", Endpoints: []*ingressv1.Endpoint{active("10.0.3.9:8081")},
			Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO}},
		{Id: "old:80", Hosts: []string{"old.example.com"}, RedirectTo: "https://app.example.com/", Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}},
		{Id: "svc:80:x:cf1", Hosts: []string{"tunnel.example.com"}, PathPrefix: "/", Exposure: "cf1", Endpoints: []*ingressv1.Endpoint{active("10.0.3.10:80")},
			Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}, Maintenance: &ingressv1.Maintenance{Active: true, BypassCidrs: []string{"192.0.2.0/24"}}},
		{Id: "empty:80", Hosts: []string{"empty.example.com"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}},
	}}
}
