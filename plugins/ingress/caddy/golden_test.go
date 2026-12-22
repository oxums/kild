package caddy

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
)

// longText is a page or a pattern of core/router, which may change by itself.
var longText = regexp.MustCompile(`"(body|pattern)":"(?:[^"\\]|\\.){120,}"`)

// TestConfigOfOneMachine: a table with nothing of D356 in it (no failover, no
// pushed certificates, no challenge upstream) renders to the bytes it did
// before those came, so a server with one machine is as it was. The file was
// written by the code before D356. After a change that is meant to reach
// everybody, write it again: KILD_UPDATE_GOLDEN=1 go test -run TestConfigOfOneMachine ./plugins/ingress/caddy
func TestConfigOfOneMachine(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, BindHost: "127.0.0.1", PublicIssuer: "acme", ACMECA: "https://acme.example/dir", ACMEEmail: "a@b.c",
		InternalSuffixes: []string{".localhost"}, PlainHTTPSuffixes: []string{".localhost"}, DialTimeoutMillis: 1000, FallbackMillis: 10_000, GraceMillis: 30_000, LogLevel: "INFO"}
	ep := func(addr string, weight uint32, s ingressv1.EndpointState) *ingressv1.Endpoint {
		return &ingressv1.Endpoint{Address: addr, State: s, Weight: weight, DeploymentId: "dep_1"}
	}
	on, draining := ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_DRAINING
	snap := tmpl.SplitTable(250)
	snap.HttpRoutes = append(snap.HttpRoutes, []*ingressv1.HttpRoute{
		{Id: "sticky", Hosts: []string{"a.localhost"}, PathPrefix: "/api", Sticky: true, Endpoints: []*ingressv1.Endpoint{ep("10.0.0.2:80", 1, draining), ep("10.0.0.3:80", 1, on), ep("10.0.0.4:80", 1, on)}},
		{Id: "weighted", Hosts: []string{"w.example.com"}, TimeoutMs: 5000, Websockets: true, RequestHeaders: map[string]string{"X-A": "1"}, ResponseHeaders: map[string]string{"X-B": "2"},
			Endpoints: []*ingressv1.Endpoint{ep("10.0.0.5:80", 1, on), ep("10.0.0.6:80", 3, on)}},
		{Id: "plain round robin", Hosts: []string{"r.example.com", "www.r.example.com"}, Endpoints: []*ingressv1.Endpoint{ep("10.0.0.7:80", 1, on), ep("10.0.0.8:80", 1, on)}},
		{Id: "targets", Hosts: []string{"t.example.com"}, Endpoints: []*ingressv1.Endpoint{ep("10.0.0.9:80", 1, on)}, RuleTargets: map[string]*ingressv1.RuleTarget{
			"hook": {Endpoints: []*ingressv1.Endpoint{ep("10.0.1.1:80", 1, on), ep("10.0.1.2:80", 1, draining)}}}},
		{Id: "stream", Hosts: []string{"core.example.com"}, CoreStream: true, Endpoints: []*ingressv1.Endpoint{ep("10.0.1.3:80", 1, on)}},
		{Id: "redirect", Hosts: []string{"shop.example.com"}, RedirectTo: "https://www.example.com/"},
		{Id: "off", Hosts: []string{"plain.example.com"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}},
		{Id: "nothing runs", Hosts: []string{"none.example.com"}},
		{Id: "uploaded", Hosts: []string{"up.example.com"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED, CertificatePem: "not a certificate", PrivateKeyPem: "nor a key"}},
		{Id: "dns wildcard", Hosts: []string{"*.app.example.test"}, Tls: dns01("*.app.example.test")},
		{Id: "dns under it", Hosts: []string{"x.app.example.test"}, Tls: dns01("*.app.example.test")},
		{Id: "dns", Hosts: []string{"proxied.example.test"}, Tls: dns01()},
	}...)
	snap.L4Routes = []*ingressv1.L4Route{
		{Id: "tcp", Protocol: "tcp", Port: 5000, Endpoints: []*ingressv1.Endpoint{ep("10.0.2.1:80", 1, on)}},
		{Id: "kv", Protocol: "tcp", ServerName: "kv.example.com", TlsTerminate: true, Endpoints: []*ingressv1.Endpoint{ep("10.0.2.2:80", 1, on)}},
		{Id: "kv local", Protocol: "tcp", ServerName: "kv.localhost", TlsTerminate: true, Endpoints: []*ingressv1.Endpoint{ep("10.0.2.3:80", 1, on)}},
	}
	got, err := c.caddyJSON(snap, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	got = append(longText.ReplaceAll(got, []byte(`"$1":"..."`)), '\n')
	file := filepath.Join("testdata", "config.golden.json")
	if os.Getenv("KILD_UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(got, want) {
		return
	}
	i := 0
	for i < min(len(got), len(want)) && got[i] == want[i] {
		i++
	}
	around := func(b []byte) []byte { return b[max(0, i-150):min(len(b), i+150)] }
	t.Errorf("the configuration of a server with one machine changed at byte %d.\nwas: %s\nis:  %s", i, around(want), around(got))
}
