package caddy

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/libdns/libdns"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func dns01(wild ...string) *ingressv1.TlsPolicy {
	return &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_DNS01, DnsProvider: "dns_a", DnsComponent: "dns/fake",
		DnsConfigJson: `{"zones":"example.test"}`, DnsWildcards: wild, DnsPropagationTimeoutMs: 600000}
}

func TestDNS01Rendering(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", ACMECA: "https://acme.example/dir", LogLevel: "INFO"}
	snap := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "w", Hosts: []string{"*.app.example.test"}, Tls: dns01("*.app.example.test")},
		{Id: "x", Hosts: []string{"x.app.example.test"}, Tls: dns01("*.app.example.test")},
		{Id: "p", Hosts: []string{"proxied.example.test"}, Tls: dns01()},
		{Id: "h", Hosts: []string{"plain.example.test"}},
	}}
	out, err := c.caddyJSON(snap, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					AutoHTTPS struct {
						Skip []string `json:"skip_certificates"`
					} `json:"automatic_https"`
				} `json:"servers"`
			} `json:"http"`
			TLS struct {
				Automation struct {
					Policies []struct {
						Subjects []string `json:"subjects"`
						Issuers  []struct {
							Challenges *struct {
								HTTP struct{ Disabled bool } `json:"http"`
								DNS  struct {
									Provider struct {
										Name      string          `json:"name"`
										Component string          `json:"component"`
										Config    json.RawMessage `json:"config"`
									} `json:"provider"`
									Propagation string `json:"propagation_timeout"`
								} `json:"dns"`
							} `json:"challenges"`
						} `json:"issuers"`
					} `json:"policies"`
				} `json:"automation"`
				Certificates struct {
					Automate []string `json:"automate"`
				} `json:"certificates"`
			} `json:"tls"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	pol := cfg.Apps.TLS.Automation.Policies
	if len(pol) != 2 {
		t.Fatalf("policies %+v\n%s", pol, out)
	}
	dp := pol[0]
	slices.Sort(dp.Subjects)
	if strings.Join(dp.Subjects, ",") != "*.app.example.test,proxied.example.test" {
		t.Errorf("DNS-01 subjects %v", dp.Subjects)
	}
	ch := dp.Issuers[0].Challenges
	if ch == nil || !ch.HTTP.Disabled || ch.DNS.Provider.Name != "kild" || ch.DNS.Provider.Component != "dns/fake" ||
		string(ch.DNS.Provider.Config) != `{"zones":"example.test"}` || ch.DNS.Propagation != "600000ms" {
		t.Errorf("DNS-01 issuer %+v", ch)
	}
	if strings.Join(pol[1].Subjects, ",") != "plain.example.test" || pol[1].Issuers[0].Challenges != nil {
		t.Errorf("HTTP policy %+v", pol[1])
	}
	if strings.Join(cfg.Apps.TLS.Certificates.Automate, ",") != "*.app.example.test" {
		t.Errorf("automate %v", cfg.Apps.TLS.Certificates.Automate)
	}
	skip := strings.Join(cfg.Apps.HTTP.Servers["kild_https"].AutoHTTPS.Skip, ",")
	if !strings.Contains(skip, "x.app.example.test") || strings.Contains(skip, "plain") {
		t.Errorf("skip_certificates %q", skip)
	}
	// Caddy builds the provider module from what the config says.
	m := new(KildDNS)
	raw, _ := json.Marshal(ch.DNS.Provider)
	if err := json.Unmarshal(raw, m); err != nil || m.Provision(caddy.Context{}) != nil {
		t.Fatalf("provision from %s: %v", raw, err)
	}
}

// Edge 15: the challenge records go once the order is done, each on its own:
// a wildcard and its base share _acme-challenge with two values at once.
func TestChallengeCleanup(t *testing.T) {
	ctx := context.Background()
	k := &KildDNS{Component: "dns/fake", Config: json.RawMessage(`{"zones":"cleanup.test"}`)}
	if err := k.Provision(caddy.Context{}); err != nil {
		t.Fatal(err)
	}
	a := libdns.TXT{Name: "_acme-challenge.app", Text: "token-base", TTL: 60 * time.Second}
	b := libdns.TXT{Name: "_acme-challenge.app", Text: "token-wild", TTL: 60 * time.Second}
	for _, r := range []libdns.TXT{a, b} {
		if _, err := k.AppendRecords(ctx, "cleanup.test.", []libdns.Record{r}); err != nil {
			t.Fatal(err)
		}
	}
	txt := func() []string {
		t.Helper()
		recs, err := k.p.Records(ctx, "cleanup.test")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range recs {
			if r.GetName() == "_acme-challenge.app" && r.GetType() == "TXT" {
				out = append(out, r.GetData())
			}
		}
		return out
	}
	if got := txt(); len(got) != 2 {
		t.Fatalf("after two Presents: %v", got)
	}
	if gone, err := k.DeleteRecords(ctx, "cleanup.test.", []libdns.Record{a}); err != nil || len(gone) != 1 {
		t.Fatalf("clean up base: %v %v", gone, err)
	}
	if got := txt(); len(got) != 1 || got[0] != "token-wild" {
		t.Fatalf("the other challenge went too: %v", got)
	}
	if _, err := k.DeleteRecords(ctx, "cleanup.test.", []libdns.Record{b}); err != nil {
		t.Fatal(err)
	}
	if got := txt(); len(got) != 0 {
		t.Fatalf("challenge records left: %v", got)
	}
	// Cleaning up again (a retried CleanUp) is no error.
	if _, err := k.DeleteRecords(ctx, "cleanup.test.", []libdns.Record{b}); err != nil {
		t.Fatal(err)
	}
}
