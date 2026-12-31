package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/dns"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
)

// DNS providers (dns/*, core/dns, D201): the zones they reach, the records
// Kild keeps for custom domains, repair and drift. Provider credentials stay
// in the component's sealed config: nothing here returns them.

// dnsComps reaches dns/* instances through the component host.
type dnsComps struct{ s *Server }

func (c dnsComps) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return c.s.deploy.Components().Instances(ctx, kind)
}

func (c dnsComps) DNS(id string) (dnsv1connect.DNSServiceClient, error) {
	conn, err := c.s.host.Conn(id)
	if err != nil {
		return nil, err
	}
	return dnsv1connect.NewDNSServiceClient(conn.HTTPClient, conn.BaseURL), nil
}

func (c dnsComps) Config(id string) (string, json.RawMessage, error) {
	return c.s.host.SecretConfig(id)
}

// initDNS builds the reconciler and its route seam. Called from registerDNS.
func (s *Server) initDNS() {
	if s.host == nil {
		return
	}
	var n notify.Sender
	if s.p2.notify != nil {
		n = s.p2.notify
	}
	s.dns = dns.New(&dns.Service{Store: s.st, Config: s.cfg, Components: dnsComps{s}, Notify: n, Resolver: net.DefaultResolver, Log: s.log,
		Resync: s.deploy.ResyncRoutes, Machines: s.routers.Machines, Carriers: s.routers.Carriers, Served: s.servedHosts})
	deploy.DNSRoutes = s.dns.Decorate
}

func (s *Server) startDNS(ctx context.Context) {
	if s.dns == nil {
		return
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.dns.Run(ctx) }()
}

// dnsOn refuses when the feature is off or no component host runs.
func (s *Server) dnsOn() error {
	if s.dns == nil {
		return problem(http.StatusServiceUnavailable, "unavailable", "DNS providers need components",
			"This server runs without a component host, so it cannot reach a DNS provider. Start kild serve with components enabled.")
	}
	if !dns.Flag.On(s.cfg, config.Instance) {
		return problem(http.StatusNotFound, "feature_off", "DNS providers are turned off",
			"An admin turned flags.dns off. Turn it on: kild config set flags.dns true.")
	}
	return nil
}

// dnsAdmin: zones, zone records and drift are the instance's.
func (s *Server) dnsAdmin(ctx context.Context) error {
	if err := s.dnsOn(); err != nil {
		return err
	}
	return s.admin(ctx)
}

// dnsDomain authorizes act on host: as the environment that has it, or,
// for a domain not applied yet, as envID; the automatic domains' wildcard is
// the instance's.
func (s *Server) dnsDomain(ctx context.Context, act authz.Action, host, envID string) (*dns.Want, error) {
	if err := s.dnsOn(); err != nil {
		return nil, err
	}
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	hosts, err := s.dns.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	h := dns.Canon(host)
	if h == "" {
		return nil, problem(http.StatusUnprocessableEntity, "invalid_domain", "Not a domain name",
			host+" is not a domain name: use letters, digits, dashes and dots, e.g. shop.example.com.")
	}
	for _, w := range hosts {
		if w.Host != h {
			continue
		}
		if w.EnvironmentID == "" {
			return w, s.admin(ctx)
		}
		_, _, err := s.Authz.Env(ctx, p, act, w.EnvironmentID)
		return w, err
	}
	if envID == "" {
		return nil, problem(http.StatusNotFound, "not_found", "No service has this domain",
			"No applied environment has "+h+" as a custom domain. Add it to a service and apply, or pass environmentId to plan it first.")
	}
	_, _, err = s.Authz.Env(ctx, p, act, envID)
	return &dns.Want{Host: h, EnvironmentID: envID}, err
}

func (s *Server) registerDNS() {
	s.initDNS()
	tags := []string{"Networking"}

	type zonesIn struct {
		Fresh bool `query:"fresh" doc:"Ask the providers now instead of the list cached for dns.zones.cache."`
	}
	type zonesOut struct {
		Body struct {
			Zones  []dns.ZoneInfo      `json:"zones"`
			Errors []dns.InstanceError `json:"errors" doc:"Provider instances whose zones could not be listed, with the fix."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-dns-zones", Method: http.MethodGet, Path: "/v1/dns/zones", Tags: tags,
		Summary: "List the zones of connected DNS providers", Description: "Every zone each enabled dns/* instance reaches. Instance admins only."},
		func(ctx context.Context, in *zonesIn) (*zonesOut, error) {
			if err := s.dnsAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			z, e, err := s.dns.Zones(ctx, in.Fresh)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &zonesOut{}
			out.Body.Zones, out.Body.Errors = nonNil(z), nonNil(e)
			return out, nil
		})

	type useIn struct {
		Zone string `path:"zone" maxLength:"253" doc:"The zone, e.g. example.com."`
		Body struct {
			Instance string `json:"instance" maxLength:"100" doc:"The DNS provider instance that writes the zone's records."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-dns-zone-provider", Method: http.MethodPut, Path: "/v1/dns/zones/{zone}/provider", Tags: tags,
		Summary: "Pick the provider of a zone two hold", Description: "When two DNS provider instances reach the same zone, Kild writes nothing there until one is picked."},
		func(ctx context.Context, in *useIn) (*struct{}, error) {
			if err := s.dnsAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.dns.Use(ctx, in.Zone, in.Body.Instance); err != nil {
				return nil, s.fail(problem(http.StatusUnprocessableEntity, "invalid_instance", "That instance does not hold the zone", err.Error()))
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "dns.zone.provider", TargetKind: "dns.zone", TargetID: in.Zone, TargetName: in.Zone, After: in.Body})
			return &struct{}{}, nil
		})

	type recordsIn struct {
		Domain string `query:"domain" required:"true" maxLength:"253" doc:"A domain in the zone, or the zone itself."`
	}
	type recordsOut struct {
		Body struct {
			Zone    *dns.ZoneInfo    `json:"zone"`
			Records []dns.ZoneRecord `json:"records"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-dns-records", Method: http.MethodGet, Path: "/v1/dns/records", Tags: tags,
		Summary: "List a zone's records", Description: "Every record of the connected zone that holds domain, each saying whether Kild manages it. Instance admins only."},
		func(ctx context.Context, in *recordsIn) (*recordsOut, error) {
			if err := s.dnsAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			z, recs, err := s.dns.Records(ctx, in.Domain)
			if err != nil {
				return nil, s.fail(dnsProblem(err))
			}
			out := &recordsOut{}
			out.Body.Zone, out.Body.Records = z, nonNil(recs)
			return out, nil
		})

	type driftOut struct {
		Body struct {
			Items []*dns.Managed `json:"items" doc:"Conflicts (state conflict), hand changes (drift) and deletions still to do (orphan)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-dns-drift", Method: http.MethodGet, Path: "/v1/dns/drift", Tags: tags,
		Summary: "List DNS records that need a person", Description: "Records in the way of a custom domain, records changed by hand, and deletions waiting for a provider. Instance admins only."},
		func(ctx context.Context, _ *struct{}) (*driftOut, error) {
			if err := s.dnsAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			items, err := s.dns.Drift(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &driftOut{}
			out.Body.Items = nonNil(items)
			return out, nil
		})

	type planIn struct {
		Host string `path:"host" maxLength:"253" doc:"The custom domain, e.g. shop.example.com."`
		Body struct {
			EnvironmentID string `json:"environmentId,omitempty" doc:"For a domain not applied yet: the environment it is being added in."`
			Target        string `json:"target,omitempty" maxLength:"253" doc:"For a domain not applied yet: the service's generated domain it will point at."`
			Probe         bool   `json:"probe,omitempty" doc:"Also check public DNS and the certificate (the visible and certificate steps)."`
		}
	}
	type statusOut struct{ Body *dns.DomainStatus }
	huma.Register(s.api, huma.Operation{OperationID: "plan-domain-dns", Method: http.MethodPost, Path: "/v1/domains/{host}/dns/plan", Tags: tags,
		Summary: "Show a domain's DNS records", Description: "Which connected zone holds the domain, the exact records Kild writes there (or the record to add by hand), their state, and the three steps: created, visible, certificate issued. Writes nothing."},
		func(ctx context.Context, in *planIn) (*statusOut, error) {
			w, err := s.dnsDomain(ctx, authz.Read, in.Host, in.Body.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			st, err := s.dns.Status(ctx, w.Host, in.Body.Target, in.Body.Probe)
			if err != nil {
				return nil, s.fail(dnsProblem(err))
			}
			return &statusOut{st}, nil
		})

	type hostIn struct {
		Host string `path:"host" maxLength:"253" doc:"The custom domain, e.g. shop.example.com."`
	}
	act := func(id, verb, summary, desc string, run func(context.Context, string) (*dns.DomainStatus, error)) {
		huma.Register(s.api, huma.Operation{OperationID: id, Method: http.MethodPost, Path: "/v1/domains/{host}/dns/" + verb, Tags: tags, Summary: summary, Description: desc},
			func(ctx context.Context, in *hostIn) (*statusOut, error) {
				w, err := s.dnsDomain(ctx, authz.Edit, in.Host, "")
				if err != nil {
					return nil, s.fail(err)
				}
				st, err := run(ctx, w.Host)
				if err != nil {
					return nil, s.fail(dnsProblem(err))
				}
				_ = audit.Record(ctx, s.st, audit.Entry{Action: "dns." + verb, TargetKind: "domain", TargetID: w.Host, TargetName: w.Host, ProjectID: w.ProjectID,
					Meta: map[string]string{"zone": zoneOf(st), "state": st.State}})
				return &statusOut{st}, nil
			})
	}
	act("apply-domain-dns", "apply", "Create a domain's DNS records", "Turns \"Create the records for me\" on for the domain and writes its records now.", s.dns.Apply)
	act("repair-domain-dns", "repair", "Repair a domain's DNS records", "Puts the records Kild manages back, over changes made by hand at the provider.", s.dns.Repair)
	act("manual-domain-dns", "manual", "Manage a domain's DNS records by hand", "Turns \"Create the records for me\" off: Kild leaves the domain's records as they are and stops changing them.",
		func(ctx context.Context, host string) (*dns.DomainStatus, error) {
			if err := s.dns.SetManual(ctx, host); err != nil {
				return nil, err
			}
			return s.dns.Status(ctx, host, "", false)
		})
}

func zoneOf(st *dns.DomainStatus) string {
	if st == nil || st.Zone == nil {
		return ""
	}
	return st.Zone.Zone
}

// dnsProblem answers a provider failure as 502 with its what, why and fix.
func dnsProblem(err error) error {
	if p, ok := err.(huma.StatusError); ok {
		return p
	}
	return problem(http.StatusBadGateway, "dns_provider", "The DNS provider did not do it", err.Error())
}
