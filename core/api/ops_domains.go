package api

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/certs"
	"github.com/lu2000luk/kild/core/config"
)

var setDomainCheckTimeout = config.NewDuration("net.domains.check_timeout", 5*time.Second,
	config.Desc("Domain DNS check timeout", "How long the custom-domain check waits for DNS answers before it reports the lookup as failed."),
	config.UnitOf("ms"), config.Range(500, 60_000), config.IsAdvanced())

// registerDomains serves the custom-domain DNS check (core/certs.CheckDNS), the
// same check the router runs, so the service settings can show "Waiting for
// DNS" with the exact record to create, and flip to ready without a deploy.
func (s *Server) registerDomains() {
	s.registerDomainAvailability()
	type checkIn struct {
		Host   string `query:"host" required:"true" maxLength:"253" pattern:"^[A-Za-z0-9*]([A-Za-z0-9.-]*[A-Za-z0-9])?\\.?$" doc:"The custom domain, e.g. api.example.com."`
		Target string `query:"target" required:"true" maxLength:"253" pattern:"^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?\\.?$" doc:"What it must point at: the service's generated domain."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-domain-dns", Method: http.MethodGet, Path: "/v1/domains/check", Tags: []string{"Networking"},
		Summary: "Check a custom domain's DNS record",
		Description: "Whether host points at target: a CNAME to it, or (at a zone apex) ALIAS/ANAME or A/AAAA records with the same addresses. " +
			"When not, message names the record to create. The router runs the same check and reports it per host in its route status."},
		func(ctx context.Context, in *checkIn) (*struct{ Body certs.DNSStatus }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			ctx, cancel := context.WithTimeout(ctx, setDomainCheckTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			return &struct{ Body certs.DNSStatus }{certs.CheckDNS(ctx, net.DefaultResolver, in.Host, in.Target, s.routers.addresses()...)}, nil
		})
}
